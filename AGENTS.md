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

## 三条铁律（都是踩坑踩出来的）

### 1. 限速只看设备侧，不看程序自报

程序自报的「应用产出速率」是缓存**之前**的数字：`WriteFile` 只进页缓存就返回，真正落盘由内核
回写器在 Job 之外发出。所以：

- 验证必须独立采 `\LogicalDisk(X:)\Disk Write Bytes/sec`（或 `PhysicalDisk`），不采信程序自己的账。
- 日志里同时打「写提交」与「设备侧」两行，**判断限没限住看设备侧那行**。

### 2. 涉及缓存必须做对照组

同一固件跑「有限速 / 无限速」两组，还要跑「`--no-io-app` 只剩内核层」一组——
否则根本分不清"限住了"和"这负载本来就慢"。

### 3. 缓存会把你的控制律废掉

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
| `ioAppBudget` | 8s | 一轮能连续冻多久；太小会在"预算用尽→让出"之间来回 |
| `devSampleEvery` | 1s | 短于计数器刷新周期没意义 |

物理下限：`能做到的最低平均速率 ≈ natural × gap / (块长 + gap)`。自然 2GB/s、gap 15ms、块 8s
时约 4MB/s —— **目标比这个更低就只能"尽量慢"，不是 bug**。

## 结构对照

| 文件 | 职责 |
|---|---|
| `main.go` | 选项解析、跨平台统一入口 |
| `jobs_windows.go` | Job Object、`freezer`（NtSuspend/Resume，多限速器按持有者计数共用）、`--iops` 设备层占空比 |
| `io_app_windows.go` | `--io` 应用层（整棵树字节数 + 占空比挂起）、主动刷盘层、设备侧 PDH 探针 |
| `rate_control.go` | 控制律纯函数（与平台无关，有单测） |
| `cgroup_linux.go` / `run_linux.go` | cgroup v2（`cpu.max`/`memory.max`/`io.max`/`pids.max`），建 cgroup 前先 `probe()` |
| `run_darwin.go` | rlimit + nice + taskpolicy + 占空比；做不到的选项明确拒绝 |
| `tests/lab/*.ps1` | 固件生成 + 验收harness |

## 已知限制（写进文档，别当 bug 修）

- **起跑第 1 秒仍会冲一下**（~180MB/s）：第一批写已经进缓存，拦不住；第 2 秒起稳住。
- **非管理员**只能压产出，没有主动刷盘层 → 磁盘会隔几秒冲一次缓存突发，平均值仍受限。
- 应用层靠挂起实现：常驻服务/交互程序用 `--no-io-app` 或 `--io-prio verylow`。
- macOS 只做了 CPU/内存子集，且**未实测**；文档里必须保留这个标注。
- `--iops` 与 `--io` 共用同一个 `freezer`；两个独立实例会互相 `NtResumeProcess` 解掉对方的冻结。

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
