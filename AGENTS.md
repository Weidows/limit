# AGENTS.md

给在这个仓库里干活的智能体看的：约定、坑、验收标准。**改动前先读，改完照着自检。**

## 这是什么

`limit` —— 进程树资源限制器。Windows 走 Job Object（含 IO rate control、Job 级 CPU/内存硬顶、
寻道限速），Linux 走 cgroup v2，macOS 走 rlimit + 占空比。

硬约束，别破坏：

- **纯 Go 标准库、零依赖、单文件二进制**（`CGO_ENABLED=0`，不引入第三方包）。
- **注释与文档全部中文**；`agent / token / cron / prompt / MCP` 这类词保留英文原词。
- **不静默放行**：限不住的就说限不住（报错或逐条警告），绝不假装生效。降级必须打日志。

## 验收标准（改完必跑）

```bash
go vet . && go test ./...                          # 单测 + 布局断言
GOOS=linux go vet . && GOOS=darwin GOARCH=arm64 go vet .   # 跨平台编译检查
go build -trimpath -o limit.exe .
powershell -ExecutionPolicy Bypass -File tests\lab\run-acceptance.ps1   # 真机验收(提权跑)
```

验收全绿才算"做完了"。**只跑单测不算。**

## 测试数据放哪

机械盘上，不进仓库、不进 git：

| 路径 | 用途 |
|---|---|
| `D:\test\limit\fixtures` | 持久化固件（构建一次反复用）：存储型 4GB 7z、6GB 原始大文件、3000 个 64KB 小文件 |
| `D:\test\limit\work` | 源侧临时数据 |
| `E:\test\limit\work` | 目的盘（测"写"的地方，HDD） |
| `<结果目录>\<时间戳>` | 每次验收的 report.json 与各场景 stderr |

`tests\lab\make-fixtures.ps1` 幂等：尺寸/类型对得上就跳过。**不要每次重建**——机械盘上重建要几分钟，
"每次都重新搞数据"正是之前测试说不清道不明的原因。

## 六条铁律（都是踩坑踩出来的）

### 1. 限速只看设备侧，不看程序自报

程序自报的「应用产出速率」是缓存**之前**的数字：`WriteFile` 只进页缓存就返回，真正落盘由内核
回写器在 Job 之外发出。所以：

- 验证必须独立采设备侧速率，不采信程序自己的账。
- 日志里同时打「写提交」与「设备侧」两行，**判断限没限住看设备侧那行**。

**采设备侧的三个坑（每一个都会让你得到全绿假结论）：**

1. `\LogicalDisk(X:)\Disk Write Bytes/sec` 在这台机上**恒为 0**。必须用 `\PhysicalDisk`，
   实例名形如 `1 E:`（数字随插槽变）。
2. `Get-Counter -MaxSamples 1` 采速率型计数器**永远返回 0**：每次新建 query 没有前一次基线，
   `CookedValue` 就没得算。验收脚本曾经因此得出"磁盘一直 0MB/s，全部通过"。
3. `PdhAddCounterW(\PhysicalDisk(0 E:)\...)` 对**不存在的实例照样返回成功**，然后一路读 0。
   必须用 `*` 通配符枚举真实实例名再匹配。

结论：用 `tests/lab/devsampler`（自己维护常驻 query、读 `Raw.FirstValue` 累积值差分）。
它已用 `dd conv=fsync` 标定过：900MB/196MB/s 时序列为 `65 191 202 201 202 39`，对得上。

### 2. 应用侧与设备侧必须是同一个口径

`--io` 的目标是「读写合计」。两边都要按读写合计采：应用侧
`ReadTransferCount + WriteTransferCount`，设备侧 `Disk Read Bytes/sec` + `Disk Write Bytes/sec`。

只采写的那一版，报告里并排出现「应用侧 41.7、设备侧 21.9」，看着像限速失效，其实是两个口径。
跨盘拷贝时盘符要把两边都写上（`--io 40 d: e:`），验收也采 `D,E both`。

**但应用侧的「读写合计」含命中缓存的读**，那些字节没上盘。所以点了盘符就以设备侧为准，
没点名才退回应用侧（没点名时设备侧是整盘口径，会把别人的 IO 算进来）。

### 3. 涉及缓存必须做对照组

同一固件跑「有限速 / 无限速」两组，还要跑「`--no-io-app` 只剩内核层」一组——
否则根本分不清"限住了"和"这负载本来就慢"。

实测对照（`copy-6g.bin`，D→E，机械盘，`--io 40`，设备侧口径）：

| 配置 | 均值 | 峰值 | 说明 |
|---|---|---|---|
| 无限速 | 96.6 | 204.9 | D 读 + E 写抢同一条链路 |
| `--no-io-app`（只剩内核层） | **167.6** | 205 | 内核 Job IO rate control 对缓冲写**完全无效** |
| 三层齐活 | 40.6 | 197.9 | 均值达标，起跑冲刺仍在 |

`--no-io-app` 那行是最有价值的一组：它证明"只靠内核层"等于没限速。

### 4. 起跑冲刺来自存量脏页，不是程序产出

`--io 40` 的典型序列：`75 195.9 197.9 197.9 5.3 0 0 0 99.9 10 0 ...`，均值 40.6。
前 4 秒打满是因为**开跑时系统里已经攒着 640MB 脏页**（`flush-poll` 实测
`dirty=640MB`），这批脏页属于内核回写器，在 Job 之外发出，冻结程序拦不住。

**所以验收判据要分开看：均值看限速是否生效，前 4 秒的峰值单独标注为已知限制。**

### 5. 主动刷盘有个机制天花板（调参解决不了）

`FlushFileBuffers(卷句柄)` 刷的是**整卷所有进程的脏页**，而 `\Memory\Modified Page List Bytes`
读的是**系统全局**脏页。两个口径不一致，于是：

- 阈值调小（4MB）→ 每 100ms 刷一次，磁盘光忙着刷，稳定段只到 12.5MB/s（目标 40），**过度限速**
- 阈值调大（16MB）→ 一次 flush 吐出 16MB，设备侧尖峰到 485MB/s，**突发更狠**
- 中间值（8MB）→ 脏页稳在 26MB 下不去（那 26MB 是别的盘上别人的脏页）

现在的做法不再赌单一阈值，而是两件事叠加：

- `flushDirtyHigh(target)` 随目标缩放（16MB 下限 ~ 64MB 上限，400ms 窗口）
- **设备侧门控**：磁盘已经到目标就先不刷，避免自己制造尖峰

**结论：刷盘层只能保证"长期平均受控"，不能保证"任何一秒都不超目标"。** 别在这上面继续调参——
要压单秒峰值只能换机制（比如按进程定位脏页、或用 `--iops` 在设备层直接限事务率）。

### 6. 缓存会把你的控制律废掉

- **Job 的 `JOBOBJECT_EXTENDED_LIMIT_INFORMATION.IoInfo` 查询恒为 0**（实测）。要字节数只能对
  Job 内每个进程 `GetProcessIoCounters` 求和；进程退出时把最后读数并入 `retired`，否则总量回退、
  欠账被抹掉。
- **PDH 频率计数器的 `Raw.CStatus` 不能拿来过滤**：数据没刷新时返回 `PDH_CSTATUS_INVALID_DATA`，
  但 `FirstValue` 的累积值仍然有效。过滤掉 = 采样点全空 = 整层反馈静默失效（曾因此白查两天）。
- **PDH 的 PhysicalDisk/LogicalDisk 一秒才刷新**，20ms 采样没有意义。
- **脏页上限随内存放大**（32GB 机器能攒 GB 级），lazy writer 一次性吐出时磁盘照样打满 —— 所以
  除了压产出，还要主动刷盘（卷句柄 `FlushFileBuffers`，需管理员），把脏页摊平到时间线上。

## 控制律参数（`rate_control.go`，改前先看单测）

| 常数 | 值 | 调小会怎样 |
|---|---|---|
| `ioAppDebtCap` | 8.0（目标×秒） | 单次冻结被压到几百毫秒，占空比压不下去：目标 20 实测只到 70MB/s |
| `ioAppChunkMax` | = `ioAppBudget`（8s） | 块越短，"恢复→采样→再挂起"的间隙越多；每个间隙缓冲写能吐 natural×gap |
| `ioAppChunkMin` | 50ms | **不是冻结下限**，是"值得冻的最小量"：不足就先攒着。当成下限抬升会让每轮白冻，占空比被吃光 |
| `ioAppBudget` | 8s | 一轮能连续冻多久；太小会在"预算用尽→让出"之间来回 |
| `devSampleEvery` | 1s | 短于计数器刷新周期没意义 |
| `underRatio` / `catchUpDecay` | 0.60 / 0.55 | `debtCatchUp`：实测低于目标 60% 时退欠账（纠正冻结期间在途 IO 被重复计入）。调大 `underRatio` 会在正常抖动时也退，限速变松 |

物理下限：`能做到的最低平均速率 ≈ natural × gap / (块长 + gap)`。自然 2GB/s、gap 15ms、块 8s
时约 4MB/s —— **目标比这个更低就只能"尽量慢"，不是 bug**。

`clampFreeze` 只夹上限与剩余预算，**不做下限抬升**。这条被踩过：欠账只够冻 3ms 时抬到 250ms，
一秒四轮把时间吃干净，实测 `/J` 出现 `debt=0 但 frozen=97%`。

## 结构对照

| 文件 | 职责 |
|---|---|
| `main.go` | 选项解析、跨平台统一入口 |
| `jobs_windows.go` | Job Object、`freezer`（NtSuspend/Resume，多限速器按持有者计数共用）、`--iops` 设备层占空比 |
| `io_app_windows.go` | `--io` 应用层（整棵树字节数 + 占空比挂起）、主动刷盘层、设备侧 PDH 探针 |
| `rate_control.go` | 控制律纯函数（与平台无关，有单测） |
| `cgroup_linux.go` / `run_linux.go` | cgroup v2（`cpu.max`/`memory.max`/`io.max`/`pids.max`），建 cgroup 前先 `probe()` |
| `run_darwin.go` | rlimit + nice + taskpolicy + 占空比；做不到的选项明确拒绝 |
| `tests/lab/*.ps1` | 固件生成 + 验收 harness |
| `tests/lab/devsampler` | 设备侧采样器（自维护 PDH query，验收唯一的可信口径） |
| `tests/lab/burn`、`alloc` | CPU / 内存负载（纯 Go，脚本缺了会自动 `go build`） |
| `tests/lab/mkdata` | 可压缩/不可压缩源数据生成 |
| `docs/MEASURED.md` | 逐场景实测数据；`README.md` 只留结论文档 |

## 已知限制（写进文档，别当 bug 修）

- **起跑第 1 秒仍会冲一下**（~180MB/s）：第一批写已经进缓存，拦不住；第 2 秒起稳住。
  现在启动时会读一次脏页，超过 256MB 就明说一句，免得被当成"没限住"。
- **非管理员**只能压产出，没有主动刷盘层 → 磁盘会隔几秒冲一次缓存突发，平均值仍受限。
- **无缓冲/大块写路径只能到目标的一半左右**：`robocopy /J`、7z 解压这类，进程被挂起时
  已经交给内核的那批写不会停，冻结占空比已经 97% 也没用。实测 `--io 40` → 21 / 17.6。
  验收判据按这个能力设（下界 16/14），别再往上抬。
- **`--iops` 实测约为目标的 60%~65%**（目标 150 → 94~102），是冻结粒度开销，不是没限住。
- 应用层靠挂起实现：常驻服务/交互程序用 `--no-io-app` 或 `--io-prio verylow`。
- macOS 只做了 CPU/内存子集，且**未实测**；文档里必须保留这个标注。
- `--iops` 与 `--io` 共用同一个 `freezer`；两个独立实例会互相 `NtResumeProcess` 解掉对方的冻结。
- **`--io` 的"写入"必然是合计的一半**：跨盘拷贝产生 6GB 读 + 6GB 写 = 12GB IO，
  目标 40 就是 300 秒。拿 E 盘写入量除以墙钟去比目标，永远只得到一半。

## 提交规范

- **分批提交**：`feat` / `fix` / `docs` / `build` 分开，一个提交一件事。
- **提交与文档里不许出现用户测试数据**：真实文件名、目录、盘符路径、密码一律换占位符
  （`S:\src`、`<源目录>`）。提 PR 前 `grep -rniE '关键词'` 复查一遍。
- 实测数据进 `docs/MEASURED.md`（按"程序/场景"归档：负载、档位、耗时、曲线结论），
  README 只留结论与用法。
- 新建仓库/分支默认 `main`；给上游提 PR 先核对目标分支。

## Windows 脚本注意

- **`.ps1` 必须存成 UTF-8 带 BOM**。PowerShell 5.1 按 ANSI 读无 BOM 文件，中文会变乱码并引发
  "字符串缺少终止符"这类解析错误。
- `Start-Process -PassThru` 只有加 `-Wait` 时才有 `ExitCode`；要边跑边采样就拿不到退出码。
- `.NET Process` + `RedirectStandardOutput/Error` + 异步事件处理器会把宿主掀掉（事件处理器在
  另一个作用域，局部变量是 `$null`），表现为"脚本毫无输出地退出，退出码 2"。
  **结论：用 `cmd /c "程序 参数 > out 2> err"`** —— 不占管道、不卡缓冲、退出码原样传回。
- 外层 `cmd` 是壳：只 `Kill()` 它的话，limit 和它的子进程会在后台接着跑，污染下一轮；要 `taskkill /T`。
- 路径：`git`/`node`/`python` 这类原生程序不认 MSYS 的 `/c/...`，要传 `C:/...`。
