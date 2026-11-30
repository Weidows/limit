![limit — 通用程序资源限制器](docs/banner.png)

**通用程序资源限制器 — 进程树级 CPU / 内存 / 磁盘 IO / 进程数硬限制**

[![Platform](https://img.shields.io/badge/platform-Windows%20%C2%B7%20Linux%20%C2%B7%20macOS-0078D6)](#)
[![Go](https://img.shields.io/badge/Go-stdlib%20only-00ADD8?logo=go&logoColor=white)](#)
[![Deps](https://img.shields.io/badge/deps-0-brightgreen)](#)

`limit [选项] -- <命令> [参数...]` 把命令及其**所有子进程**整体关进一个资源容器,
像 Docker 一样限制 CPU / 内存 / 磁盘 IO / 进程数。Go 实现,零依赖单文件二进制。

## 平台支持

| 平台 | 状态 | 后端 |
|---|---|---|
| Windows | ✅ 全部选项可用,全部实测 | Job Object(Windows 原生进程组容器,Windows 容器本身就用它实现) |
| Linux | ✅ 全部选项可用,全部实测(Ubuntu 24.04 / 内核 6.8 / cgroup v2) | cgroup v2:`cpu.max` `memory.max` `io.max` `pids.max` |
| macOS | ⚠️ 部分选项(见下),**未在真机上实测** | rlimit + nice + 占空比挂起(系统没有 cgroup) |

Linux 需要 cgroup v2 且「本进程所在 cgroup 可写」或 `/sys/fs/cgroup` 可写:root 直连可以,
systemd 委派的用户会话也可以(桌面登录)。都拿不到时程序**明确报错退出,不会静默放行**,
可以用 `systemd-run --user --scope -p CPUQuota=25% -- <命令>` 或加 `--best-effort`
只跑当前权限下能生效的那部分。

### 各平台的实际语义差异(重要)

| 选项 | Windows | Linux(cgroup v2) | macOS |
|---|---|---|---|
| `--cpu` | Job CPU rate,相对整机 | `cpu.max`,同样相对整机 | 占空比 SIGSTOP/SIGCONT,精度 ±1 个采样周期 |
| `--mem` | commit 口径硬顶,撞顶分配失败 | 子进程 `RLIMIT_DATA`(私有匿名内存,近似 commit) | `RLIMIT_DATA`,只是近似,不保证 |
| `--mem-total` | 整棵树 commit 硬顶 | `memory.max`,撞顶由内核 **OOM 杀**(不是分配失败) | ❌ 无对等机制 |
| `--io` | 只对无缓冲 IO 精确;**缓冲写会穿透** | `io.max`,**缓冲写回也限得住**(实测见下) | ❌ 无对等机制 |
| `--iops` | 整盘计数器 + 占空比挂起(有卡死风险) | `io.max riops/wiops`,内核节流,**不挂起进程** | ❌ 无对等机制 |
| `--procs` | 进程数 | `pids.max` —— **按任务计,线程也算** | ❌ 无对等机制 |
| `--affinity` | Job 亲和性掩码 | `sched_setaffinity`,子孙全继承 | ❌ macOS 不支持绑核 |
| `--prio` | 优先级类 | `nice`(负值需 root/CAP_SYS_NICE) | `nice` |
| `--io-prio` | Job IO 优先级 | `io.weight`(需 BFQ/iocost,否则提示无效) | `taskpolicy -b`(仅 verylow/low) |

## 快速上手

```console
:: 限速解压大压缩包,全程不卡机
limit --cpu 25% --mem 2G --io 50 -- 7z x big.7z -oD:\out

:: HDD 保护磁头: --iops 限「寻道频率」(设备层事务/s),src / dst 任一盘超了就压
:: 大文件顺序拷贝几乎不受影响,大量小文件被削得最狠
limit --iops 200 D: E: -- robocopy S:\ D:\backup /E /J

:: 超时收工(墙钟计时;到期整棵树被终止,退出码 124 同 coreutils timeout)
limit --timeout 2h -- robocopy S:\ D:\backup /E /J

:: 解压限速:用 --io,别用 --cpu(成员是本来的视频/图片时 CPU 顶几乎无效)
:: 实测 11.6GB 素材:无限制 419MB/s → --io 20 设备侧 18MB/s,稳
limit --io 20 -- 7z x big.7z -oHDD:\out

:: 后台转码给前台让路
limit --prio idle --cpu 10% -- ffmpeg -i in.mp4 out.mkv

:: 防失控程序吃爆内存
limit --mem 1G --mem-total 4G -- some_tool
```

Linux / macOS 上是同一套命令行(设备名换成块设备名,不支持的地方会直接报错):

```console
# 限带宽:Linux 上缓冲写回也限得住(Windows 需要程序自己走无缓冲)
limit --io 20 -- dd if=/dev/zero of=/data/f bs=1M count=300 oflag=direct

# 保护机械盘:内核级 riops 节流,不挂起进程
limit --iops 100 sda -- rsync -a /srv/src/ /mnt/backup/

# 后台转码让路
limit --cpu 10% --prio below -- ffmpeg -i in.mp4 out.mkv

# 超时收工
limit --timeout 2h -- tar xf huge.tar -C /data

# 没有 cgroup 权限时的降级(会逐条警告哪些限制没生效)
limit --best-effort --cpu 25% -- tar xf huge.tar
```

## 按场景选参数

| 场景 | 用哪个 | 为什么 |
|---|---|---|
| 解压(压缩包里既有压缩过又有原样存储的) | `--io <MB/s>` | `--cpu` 顶只在真吃 CPU 时才管用:7z 解"视频/图片"这类本来就压过的成员几乎不耗 CPU,`--cpu 1%` 实测仍有 210MB/s;`--io` 是直接按字节压 |
| 批量拷贝(robocopy 默认、xcopy、拖拽) | `--io <MB/s>` | 缓冲写一样被应用层限住,不用再加 `/J`(加了更快更准) |
| HDD 上大量小文件(怕磁头乱跳、保住交互) | `--iops <次数/s> [盘...]` | 限的是寻道频率,大文件几乎无感、小文件削得最狠 |
| 只是"别抢前台", 不想有任何卡死风险 | `--io-prio verylow` / `--prio below` | 不挂起进程 |
| 常驻服务/交互式程序 + 限速 | `--io ... --no-io-app` | 应用层靠挂起实现, 会冻结进程数秒 |

## 选项

| 选项 | 说明 | Win | Linux | macOS |
|---|---|---|---|---|
| `--cpu <百分比>` | CPU 硬顶(调度器级强制执行) | ✅ | ✅ | ⚠ 占空比 |
| `--mem <大小>` | 单进程内存硬顶(`512M`/`4G`) | ✅ commit | ✅ rlimit | ⚠ 近似 |
| `--mem-total <大小>` | 整棵树内存硬顶 | ✅ | ✅ | ❌ |
| `--io <MB/s> [盘...]` | 磁盘速率上限(读写合计)。Windows 三层:内核层(直写精确)+ 应用层(缓冲写占空比)+ 主动刷盘(需管理员);可跟盘符(`--io 66 e:`)指定刷哪个卷,不给=所有固定卷。Linux 内核 `io.max` 一层就够,缓冲写回也限得住 | ✅ 三层 | ✅ 含缓冲写 | ❌ |
| `--iops <次数/s> [盘...]` | **限寻道频率**=设备层事务数/秒。不给盘符=所有盘,也可 `--iops 200 D: E:` / `--iops 100 sda sdb` 只盯这几台。大文件几乎无感,大量小文件压得最狠——见要点 5 | ✅ | ✅ | ❌ |
| `--procs <个数>` | 进程数上限(含子进程树) | ✅ | ⚠ 按任务计 | ❌ |
| `--affinity <掩码>` | CPU 亲和性(`0x0F` 或 `0,2-5`) | ✅ | ✅ | ❌ |
| `--prio <级别>` | `idle\|below\|normal\|above\|high` | ✅ | ✅ | ✅ |
| `--io-prio <级别>` | `verylow\|low\|normal\|high` —— IO 优先级,让路给其他程序。**不挂起进程,零卡死风险**,是"别拖卡机器"的首选 | ✅ | ⚠ 需 BFQ | ⚠ 仅低档 |
| `--timeout <时长>` | 墙钟超时,到期终止整棵树并返回 **124**(`90s`/`10m`/`1h`,纯数字=秒) | ✅ | ✅ | ✅ |
| `--no-kill-on-close` | limit 被杀时不拉子进程陪葬(默认陪葬) | ✅ | ✅ | ✅ |
| `--no-io-app` | Windows: `--io` 只留内核层(直写精确), 不要应用级占空比那层 | ✅ | — | — |
| `--best-effort` | 某项限制施加不上时只警告不退出(默认硬报错)。非 Windows 平台才需要 | — | ✅ | ✅ |

退出时打印:退出码、CPU 时间(Windows/Linux 是整棵树口径,macOS 只采样到进程组)、峰值内存、以及
`--io`/`--iops` 的实测速率(由 cgroup `io.stat` 反算,可以直接核对限速有没有生效)。

## 安装

```console
go install github.com/Weidows/limit@latest
go build -o limit .
```

交叉编译(纯标准库, `CGO_ENABLED=0`, 单文件二进制):

```console
GOOS=linux   GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o limit-linux-amd64 .
GOOS=linux   GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o limit-linux-arm64 .
GOOS=darwin  GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o limit-darwin-arm64 .
GOOS=darwin  GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o limit-darwin-amd64 .
```

## 实测验证(Windows 后端)

| 限制 | 测试 | 结果 |
|---|---|---|
| `--cpu` | burn 4 线程,5%/10%/25% 三档 | 5%≈1 核、10%≈2 核精确;上限高于线程需求时不触顶 ✅ |
| `--mem` | alloc 分配 1024MB | 254MB 处分配失败,错误码 1455 `ERROR_COMMITMENT_LIMIT` ✅ |
| `--io` | diotest 直写拷贝 | 读写合计精确压在档位上 ✅ |
| `--iops`(设备层) | 4000×64KB 小文件,D:→E:,robocopy `/J` | `--iops 200` 14s→44.6s、实测 200/s;`--iops 100` 14s→78.5s、实测 112/s ✅ |
| `--iops`(大文件) | 124 文件/51GB(平均 432MB),D:→F: 单文件 5.21GB 对拷 | 自然事务率仅 84/s;`--iops 100` 75.7s→82.4s(**仅慢 8.8%**)——大文件本来就不该被 `--iops` 罚 ✅ |
| `--io 精度` | 同语料(自然 62MB/s),`--io 20` | 实测 **16.9MB/s**,精确生效(直写)✅ |
| `--io 66`(三层, 管理员) | 7z 解压 9GB 单个"存储"型成员(合成测试包), 目的盘每秒采样 | 优化前 190~212MB/s 反复打满 → **稳定 27~42MB/s**(应用产出 66.9MB/s = 目标)✅ |
| `--io 66 --no-io-app` | 同上 | 设备侧 196~212MB/s,把盘打满 —— 证明应用层是必需的(内核层对缓冲写无效)✅ |
| `--cpu 1%`(解压旧办法) | 同上 | **210MB/s**,根本没压住;换一份"真压缩过"的包又会掉到 10MB/s 级 —— 内容不同差 20 倍, 所以解压别靠 CPU 顶 ✅ |
| `--iops` 自动停用 | 大块顺序 IO 负载(平均 1.4MB/次) | 自动关掉挂起限速并提示,62→56MB/s(**仅慢 10%**),不再卡死 ✅ |
| ⚠ `--iops` 风险 | 旧控制律(5ms 切换)跑大文件 | 曾把 robocopy 卡成 `WrResource` 僵尸(taskkill 杀不掉,需重启)并锁住目标目录 ❌ |
| `--timeout 3s` | `cmd /c ping -n 30` | 3s 后整棵树被终止,无残留进程,退出码 124 ✅ |
| `--affinity 0x1` | burn 2 线程 | CPU 5.55s(绑 1 核)✅ |
| `--procs 1` | cmd 里再起 cmd | 孙进程创建被拒 ✅ |
| × **7z** | 2GB 包解压 7.5GB 到 HDD | `--cpu` 当节流阀:小包线性减速;大包把 61MB/s 回写爆发削到 13MB/s ✅ |
| × **robocopy** | 17000 文件/660MB 拷贝 | 缓冲写数据侧穿透 `--io`(814 MB/s 无感);加 `/J` 走无缓冲后 `--io` 精确生效 ✅ |

实际压制IO后的效果图:

![1792912155368](image/README/1792912155368.png)

按程序归档的完整数据(负载、档位、耗时、曲线结论)在
[docs/MEASURED.md](docs/MEASURED.md);每实测一个新程序就往那里追加一节。

## 实测验证(Linux 后端)

环境: Ubuntu 24.04 / 内核 6.8 / cgroup v2 / 16 核 / NVMe(`nvme0n1`)+ 两块 SATA SSD。

| 限制 | 测试 | 结果 |
|---|---|---|
| `--cpu 25%` | 8 线程死循环跑 4s(= 目标 4/16 核) | 整棵树 CPU 16.35s / 4.04s 墙钟 = **4.09 核**,`cpu.stat` 显示 100% 周期被限流 ✅ |
| `--cpu 10%` | 同上(= 目标 1.6 核) | 6.56s / 4.10s = **1.60 核** ✅ |
| `--mem 256M` | python 分配 1GB | `MemoryError`(RLIMIT_DATA 生效)✅ |
| `--mem-total 512M` | python 分配 2GB | 峰值 537MB 撞顶, **OOM kill 整棵树**,退出 137 ✅ |
| `--io 20`(全部物理盘) | 300MB `dd oflag=direct` | 基线 0.12s(2.5GB/s)→ **14.96s,`io.stat` 实测 21.0MB/s** ✅ |
| `--io 20 nvme0n1` | 300MB `dd conv=fsync`(缓冲写) | 基线 2.3GB/s → **21.0MB/s** —— **缓冲写回也限得住**,Windows 上这一档会完全穿透 ✅ |
| `--iops 100` | 2000 次 4KB `oflag=direct,dsync` | 基线 1.35s → 19.9s,`io.stat` 实测 **100 事务/s** ✅ |
| `--procs 8` | shell 里连续 `fork` | 第 9 个进程 `Cannot fork` ✅ |
| `--affinity 0x3` / `0,2-3` | 子进程 `/proc/self/status` | `Cpus_allowed_list: 0-1` / `0,2-3`,子孙继承 ✅ |
| `--prio idle` | 子进程 `nice` | 19 ✅ |
| `--timeout 2s` | 目标 `trap "" TERM` + `sleep 30` | 2s 后整棵树被杀(含进程组),退出 **124**,无残留 ✅ |
| Ctrl+C 到 limit | `kill -INT`,目标在跑 | 整棵树被 `cgroup.kill` 带走,退出 **130**,无残留 ✅ |
| `--no-kill-on-close` + Ctrl+C | 同上 | 目标继续跑,符合语义 ✅ |
| 非 root 且无 cgroup 委派 | `setpriv --reuid=65534` | 明确报错并给出三种解法,不执行命令 ✅;加 `--best-effort` 则逐条警告后照跑 ✅ |
| 只请求 rlimit 类限制(`--mem`) | 非 root | 不需要 cgroup,正常工作 ✅ |

macOS 后端的代码(占空比 CPU 限速 + rlimit + taskpolicy)已通过 `GOOS=darwin` 编译与 vet,
但**没有在真机上跑过**——手头没有 Mac。第一次在 Mac 上用请先 `limit --cpu 30% -- burn`
看退出统计里的「冻结 %」是否落在目标附近。

## 语义要点(必读)

1. **`--cpu` 相对整机算力**:100% = 全部逻辑 CPU(20 线程机上 5% = 1 核)。
   上限高于线程需求时不触顶。Linux 上换算成 `cpu.max` 的 quota(比例 × 核数 × period),
   macOS 上换算成占空比目标。
2. **`--mem` 是 commit 口径硬顶**:撞顶时分配直接失败(错误码 1455),类似 cgroup 的
   `memory.max`;RSS(工作集)只有软限,这是 Windows 语义。
3. **`--io` 在 Windows 上是三层**:内核层(Job IO rate control)+ 应用层(占空比挂起)+ 主动刷盘。
   - **内核层**只对无缓冲/直写/写穿透 IO 精确生效(`WriteFile` 只进缓存就返回, 真正落盘的内核回写
     在 Job 之外发出), 实测 `--io 30` 下 robocopy `/J` 精确生效, 但缓冲写完全穿透。
   - **应用层**补这个漏:按整棵树的累计读写字节算产出速率, 超目标就挂起一小会还债
     (与 `--iops` 同一套机制)。
   - **主动刷盘**:只压产出还不够 —— Windows 的脏页上限随内存放大(32GB 机器能攒 GB 级),
     lazy writer 一次性刷出去时磁盘照样冲 200MB/s。所以对卷句柄每几十毫秒调一次
     `FlushFileBuffers`(MSDN: 传卷句柄即刷该卷所有打开文件), 让脏页攒不住。
     **这层需要管理员**(打开卷句柄写权限), 非管理员会打一行提示并退化为前两层。
   - 实测(同一份 11.6GB 素材, `--io 66`, 设备侧每秒采样):优化前 190~212MB/s 反复打满;
     三层齐活后**稳定 27~42MB/s**, 应用产出 66.9MB/s(等于目标), 全程无 100MB/s+ 持续突发
     (起跑第 1 秒仍会有一下 ~180MB/s:第一批写已经进缓存, 拦不住了)。
   - 两层/三层都可以关:目标是常驻服务(怕被挂起数秒)加 `--no-io-app`, 只留内核层。
   - 注意:`--io` 是**上限**——负载自然速度低于它时不产生效果, 别误判为"没生效"。
   - 应用层报的是「写提交速率」, 缓存会先吃掉突发, 所以日志里可能出现「写提交 67MB/s, 设备侧 42MB/s」;
     判断有没有限住看**设备侧**那一行。
   - 额度是**读写合计**:解压/拷贝这类"一边读源一边写目标"的负载, 实际写速率大约只有目标的一半。
     想让盘上跑到 20MB/s 的写, 给 `--io 40`。
4. **`--cpu` 不是 IO 节流阀**:它只压 CPU, 对"不耗 CPU 的 IO"几乎无效 —— 实测 7z 解压
   (成员本来就是压过的视频/图片)`--cpu 1%` 仍有 210MB/s, 而换一份真压缩过的包同一参数又掉到
   10MB/s 级, 同一参数差 20 倍, 这就是"解压忽快忽慢"的根因。要限 IO 用 `--io`;
   `--cpu` 只在压住压缩/转码这类 CPU 密集负载时作为辅助维度叠加。
5. **`--iops` 限的是「设备层事务数/秒」= HDD 寻道频率(这是 HDD 的唯一正解)**:顺序 1MB
   只算 1 次事务(≈100MB/s 也只有 100 事务/s,几乎无寻道),随机 4KB 每 4KB 就 1 次寻道
   (同样字节量事务数高 256 倍)。所以同一档位下**大文件几乎无感、大量小文件被削得最狠**,
   吞吐天花板 ≈ 目标 × 平均 IO 大小(200/s ⇒ 4KB 随机 0.8MB/s、1MB 顺序 200MB/s)。
   不给盘符就盯**所有固定卷**,也可 `--iops 200 D: E:` 只盯这两盘;**任一盘超目标就冻结整棵树**
   (同物理盘多盘符只算一次)。控制精度:小文件负载目标 200 → 200、目标 100 → 112(略超,因为冻结
   期间的在途 IO 不计入欠账);大文件负载基本不受影响(自然事务率本来就低,见下)。
   实测:4000 小文件 200 档 ×3.6、100 档 ×6.9;2GB 大文件 200 档**零影响**、100 档 ×1.7(见 MEASURED.md)。
   目标值这么选:先 `--iops 1000000 D:` 跑一遍,日志里的「均值」就是该负载的自然事务率,
   取 1/2~1/3 即可。注意计数器是**整盘**口径(同盘其他程序也计入),这正对应"保交互"语义;
   背景负载本身高于目标时会被饿住(占空比拉满 + 提示一次)。
   **大块顺序 IO 会自动停用**:每秒探测平均传输块,≥256KB(大文件)就判定"不需要限寻道"并关掉
   挂起限速(实测大文件负载仅慢 10%)——这是为了避免挂起撞上同步大块写把进程卡在内核等待
   (旧版实测卡死过)。要限带宽用 `--io`,要让路用 `--io-prio verylow`。
6. **整棵进程树生效**:
   - Windows:挂起创建 → 入 Job → 恢复,开头几毫秒也不漏;limit 自身不能再进别的 Job/容器,会明确报错。
   - Linux:`clone3(CLONE_INTO_CGROUP)` 让子进程落地第一刻就在 cgroup 里(老内核退回启动后写
     `cgroup.procs`);超时/退出用 `cgroup.kill` 一次性带走整棵树,再补一刀进程组 `SIGKILL`。
   - Linux 建 cgroup 的坑:给「自己还带着进程」的 cgroup 开控制器会让它变成 domain invalid,
     之后它的子 cgroup 再也放不进进程(能复现,连会话 IO 都会写坏)。所以程序只在父级没有进程
     时才开控制器,建完先把自己搬进去再搬回来验证一遍,不行就退到 `/sys/fs/cgroup`(需 root)。
   - Linux 的 `--procs` 落到 `pids.max`,而 **pids 按任务计(线程也算)**:`--procs 1` 会让 Go/Java
     这类多线程程序直接崩;要防 fork 炸弹给 8/16 这种值就够。
7. **macOS 只有近似**:系统没有 cgroup,也没有 per-process 的 commit 限额。能做的是
   `RLIMIT_DATA`(近似内存上限)、`nice`、`taskpolicy -b`(后台 IO)、墙钟超时,
   以及用 `ps` 采样进程组 CPU 后 SIGSTOP/SIGCONT 的占空比限速(精度 ±1 个采样周期)。
   `--mem-total` / `--io` / `--iops` / `--procs` / `--affinity` 一律明确拒绝,不假装支持。

---

## 相关

- `skills/using-limit-cli/SKILL.md` — agent 可直接引用的使用技能(选项语义 + 常用配方)
