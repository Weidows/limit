---
name: using-limit-cli
description: >-
  Run a command inside a resource container with hard caps on
  CPU, memory (commit), disk IO (bandwidth, plus device-level transfers/sec as
  a seek-rate cap for HDDs), process count, CPU affinity, priority class, and
  wall-clock timeout, applied to the entire process tree. Backends: Windows Job
  Object, Linux cgroup v2 (both fully measured), macOS rlimit + duty-cycle
  (partial, unmeasured). Use when an
  agent needs to launch a heavy or rowdy command (archive extraction, bulk file
  copying, builds, checksums, runaway tools) without starving the rest of the
  machine — especially on HDDs, where many-small-file workloads collapse
  throughput and need a device-level transfers/sec cap instead of a bandwidth
  cap. Covers option
  semantics, measured caveats (cached-write escape on Windows, job-wide
  aggregate IO, metadata ops counted), recipes, and exit stats.
user-invocable: true
metadata: {"openclaw":{"emoji":"🛡️","os":["win32","linux","darwin"]}}
---

# using-limit-cli — limit 使用技能

`limit [选项] -- <命令> [参数...]` 把命令及其**整棵子进程树**关进一个资源容器,
硬限制 CPU / 内存 / 磁盘 IO / 进程数。零依赖单文件二进制。
agent 要跑重活(解压、批量拷贝、构建、校验)又不想拖垮整机时,一律套 limit。

**平台**:

| 平台 | 后端 | 实测 |
|---|---|---|
| Windows | Job Object(免管理员,Win8+) | ✅ 全部选项 |
| Linux | cgroup v2(`cpu.max`/`memory.max`/`io.max`/`pids.max`) | ✅ 全部选项(Ubuntu 24.04 / 内核 6.8) |
| macOS | rlimit + nice + `taskpolicy` + 占空比 | ⚠️ 部分选项,**未实测** |

Linux 需要 cgroup v2 且父 cgroup 可写(root 直连,或 systemd 委派的桌面会话);拿不到就
明确报错,`--best-effort` 才降级。macOS 做不到 `--mem-total/--io/--iops/--procs/--affinity`。
下面是按全平台一致描述语义;机制细节与「哪个平台真做得到」见 §4 的分平台标注。

## 0. 先确认可用

```bash
# 二进制在仓库根或 Release 附件(缺就现场构建;纯标准库,秒级)
cd <limit 仓库根> && go build -o limit .   # Windows 下产物为 limit.exe
limit --help
```

- 若报「IO 限速 API 不可用」→ 系统低于 Win8,`--io`/`--iops` 不可用,其余选项仍可用。
- 若报「加入 Job 失败」→ 当前 shell 已在别的 Job/容器里(嵌套 Job 是 Windows 限制),
  换普通终端跑,不要静默放弃。
- 若报「无法建立 cgroup」(Linux)→ 没有 root 也没有 systemd 委派。别用 limit 假装限制:
  要么 `sudo`,要么 `systemd-run --user --scope -p CPUQuota=25% -- <命令>`,
  要么 `--best-effort`(会逐条警告哪些限制没生效)。
- 若报「macOS 上这些选项没有对等机制」→ 去掉那些选项,或 `--best-effort`。

## 1. 基本用法

选项在前,`--` 之后是被限制的命令:

```bash
limit --cpu 25% --mem 2G --io 50 -- 7z x big.7z -oD:\out
```

limit 会挂起启动子进程 → 入 Job → 恢复(开头几毫秒也不受限),默认 limit 被杀时
整棵子进程树陪葬(`--no-kill-on-close` 关闭)。退出时打印退出码、CPU 时间、峰值 commit。

## 2. 选项速查

| 选项 | 说明 |
|---|---|
| `--cpu 25%` | CPU 硬顶,**相对整机算力**(20 线程机上 5% = 1 核) |
| `--mem 512M` | 单进程 commit 内存硬顶,撞顶时分配直接失败(≈cgroup memory.max) |
| `--mem-total 4G` | 整棵树 commit 硬顶 |
| `--io 50` | 磁盘速率上限 MB/s。**Windows 三层**:内核层(无缓冲/直写精确)+ 应用层(缓冲写, 占空比挂起)+ 主动刷盘(需管理员, 把缓存脏页摊平);Linux 内核 `io.max` 一层就够。是天花板,负载自然速度低于它时无感 |
| `--io-prio verylow` | IO 优先级,让路给其他程序。**不挂起进程,零卡死风险**,是"别拖卡机器"的首选 |
| `--iops 200 [盘...]` | **限 HDD 寻道频率**=物理盘设备层事务/秒(免管理员)。不给盘符=所有固定卷,也可 `--iops 200 D: E:` 只盯这两盘,**任一盘超目标就压**;同盘多盘符只算一次。大文件几乎无感,大量小文件被削得最狠 |
| `--procs 4` | 进程数上限(含整棵树) |
| `--affinity 0x0F` | CPU 亲和性,掩码或 `0,2-5` |
| `--prio idle` | `idle\|below\|normal\|above\|high` |
| `--timeout 2h` | 墙钟超时:`TerminateJobObject` 整棵树,退出码 **124**(`90s`/`10m`/`1h`,纯数字=秒) |
| `--no-kill-on-close` | limit 被杀时不杀子进程 |
| `--no-io-app` | Windows: `--io` 只留内核层, 不要应用级占空比那层(目标进程是常驻服务/交互程序时用) |

## 3. 常用配方

```bash
# 解压大压缩包:用 --io,不要用 --cpu
# 为什么:压缩包里"视频/图片"这类成员本来就是压过的,7z 解它们几乎不耗 CPU,
# --cpu 1% 实测仍有 210MB/s;换一份真压缩过的包又掉到 10MB/s 级 —— 同一参数差 20 倍。
# --io 直接按字节压(实测:无限制 419MB/s → 设备侧稳定在目标附近)。
# 注意 --io 限的是读写合计, 解压是一边读一边写, 盘上写入约只有目标的一半。
limit --io 20 -- python unzip.py '<源目录>' -o '<目标目录>' -p <密码>

# 顺带限 CPU/内存也可以叠上(各管一维, 互不冲突)
limit --io 20 --mem 2G --cpu 50% -- python unzip.py '<源目录>' -o '<目标目录>'

# HDD 上批量小文件(拷贝/解压/建目录):带宽顶永远撞不上,伤盘的是随机寻道
# → 用 --iops <事务/s> [盘...] 限「设备层事务率」: 大文件几乎不受影响, 小文件被削最狠
# src / dst 都列上(不给盘符 = 所有固定卷),任一盘超目标就压(同物理盘只算一次)
limit --iops 200 D: E: -- robocopy S:\ D:\backup /E
# 目标怎么定: 先 --iops 1000000 D: 跑一遍,看日志里的「均值 N/s」= 该负载自然事务率,
# 取它的 1/2 ~ 1/3。实测:100/s 下小文件慢 6.9x、2GB 大文件只慢 1.7x(200/s 时大文件零影响)

# 长时间跑怕忘记:加墙钟超时,到期整棵树被终止、退出码 124(coreutils timeout 同款)
limit --timeout 2h --iops 200 D: E: -- robocopy S:\ D:\backup /E

# 顺序大块拷贝限带宽:直接用默认缓冲写, 不要加 /J
# 为什么: /J 走无缓冲, 进程被挂起时已交给内核的写仍在完成, 精度只有目标的一半;
# 缓冲写有应用层占空比兜着, 精度约 95%(实测目标 40 → 37.8 vs /J 的 21.5)
limit --io 50 -- robocopy S:\ D:\ /E

# 顺序大块 + 小文件混合:带宽顶管总量,寻道顶防小文件抖动,双保险
limit --io 80 --iops 200 D: E: -- robocopy S:\ D:\backup /E

# 后台任务让路 + 限制核数
limit --prio idle --cpu 10% -- ffmpeg -i in.mp4 out.mkv

# 别再用 --cpu 给解压/拷贝当 IO 节流阀: 成员本来压过时它几乎无效(实测 --cpu 1% 仍有 210MB/s),
# 同一参数换份真压缩包又掉到 10MB/s 级。要限 IO 就用 --io;--cpu 只在压 CPU 密集负载时叠加
limit --io 20 --cpu 50% -- 7z x big.7z -oD:\out

# 防失控工具吃爆内存(单进程 1G,整棵树 4G)
limit --mem 1G --mem-total 4G -- some_tool.exe
```

### Linux / macOS 配方(设备名换成块设备名)

```bash
# 限带宽:Linux 上缓冲写回也限得住(与 Windows 相反),不需要程序走无缓冲
limit --io 20 -- dd if=/dev/zero of=/data/f bs=1M count=300 oflag=direct
limit --io 20 nvme0n1 sda -- rsync -a /srv/src/ /mnt/backup/   # 只限这两块盘

# 保护机械盘:内核级 riops/wiops 节流,不挂起进程(没有 Windows 那套卡死风险)
limit --iops 100 sda -- rsync -a /srv/src/ /mnt/backup/
# 设备名必须是 /sys/block 里真实存在的(sda / nvme0n1 / sda1 归到整盘),否则那串不当设备,给错会报「不是块设备」

# 后台转码让路(负 nice 需 root/CAP_SYS_NICE,普通用户去正数侧)
limit --cpu 10% --prio below -- ffmpeg -i in.mp4 out.mkv

# 超时收工 + 对付装了 TERM handler 的顽固进程(SIGKILL 整棵树)
limit --timeout 2h -- tar xf huge.tar -C /data

# 没有 cgroup 权限:只跑能生效的部分(逐条警告),或干脆走 systemd
limit --best-effort --cpu 25% -- tar xf huge.tar
systemd-run --user --scope -p CPUQuota=25% -- tar xf huge.tar
```

macOS 只有 `--cpu`(占空比,精度 ±1 采样周期)/`--mem`(rlimit 近似)/`--prio`/
`--io-prio`(仅 verylow/low)/`--timeout` 可用,其它选项直接拒。

## 4. 语义与坑(必读,全部实测结论)

1. **缓冲写的坑(Windows 内核层)与另两层补齐**:Job 的 IO rate control 只在 `WriteFile` 侧结算,
   缓冲写只进系统缓存就返回, 真正落盘的内核回写在 Job 之外发出 —— `--io 30` 下 robocopy 默认模式
   814MB/s、7z 解压 419MB/s, 内核层完全无感。现在 `--io` 另有**应用层**(按整棵树累计读写字节算
   产出速率、超目标就占空比挂起)和**主动刷盘层**(对卷句柄 `FlushFileBuffers`, 让缓存脏页攒不住)。
   所以:
   - **要拿到平滑效果就用提权终端/`sudo` 跑** —— 主动刷盘要打开卷句柄, 非管理员会打一行提示并退化,
     磁盘仍会隔几秒冲一次 190MB/s 级缓存突发(平均值仍受限)。
   - **不要为了限速给 robocopy 加 `/J`**:`/J` 走无缓冲, 进程挂起时那批已交给内核的写仍在跑,
     精度只有目标的一半(实测目标 40:缓冲写 37.8、`/J` 21.5、解压 17.6)。
   - 日志里**"写提交"可能高于目标**("缓存先吃掉突发"), 判断有没有限住看 **"设备侧"** 那行。
   - 额度是**读写合计**:解压/拷贝这类"一边读源一边写目标"的负载, 实际写速率约为目标的一半。
     想让盘上跑到 20MB/s 写, 给 `--io 40`。判据也要按合计看, 只采写入会读到一半而误判为"没限住"。
   - 目标是常驻服务/交互程序时加 `--no-io-app`, 只留内核层, 避免被冻结数秒。
   - 起跑第 1 秒仍会有一次 ~180MB/s:第一批写已进缓存, 拦不住;从第 2 秒起稳住。
   - Linux 没有这个问题:内核 `io.max` 连缓冲写回一起限(实测 `dd conv=fsync` 2.3GB/s → 21MB/s)。
2. **`--io` 是整 Job 聚合口径,不是按盘独立**:Job 内多盘并行 IO 共享同一个配额
   (实测与文档不符,以实测为准)。
3. **`--mem` 是 commit 口径**:RSS/工作集只有软限,Windows 语义如此,别承诺 RSS 硬顶。
4. **`--cpu` 按整机算力算**:不是单核百分比;20 线程机上 5% = 1 核。
5. **`--iops` 限的是「设备层事务数/秒」= HDD 寻道频率**:顺序 1MB 只算 1 次设备事务
   (≈100MB/s 也只有 100 事务/s),随机 4KB 每 4KB 就 1 次寻道。所以同一档位下大文件几乎无感、
   大量小文件被削最狠。不给盘符就盯**所有固定卷**,也可 `--iops 200 D: E:` 只盯这两盘,
   **任一盘超目标就冻结整棵树**(同物理盘只算一次)。
   实测(robocopy `/J`,D:→E: HDD):4000×64KB 小文件 `--iops 200` ×3.6、`--iops 100` ×6.9;
   2GB 单文件 `--iops 200` **零影响**、`--iops 100` ×1.7;实测速率 189/s、97/s(目标 200、100)。
   注意:① 计数器是**整盘**口径(同盘其他程序也计入),无法区分是谁造成的;
   ② **验证必须用 `/J` 无缓冲写**,否则 64GB 内存缓存会让设备事务归零、测不出东西;
   ③ 旧的内核 IOPS 顶(按 8KB 归一化)已移除,`--iops` 不再有"N×8KB/s 带宽顶"的失真;
   ④ **别拿 `du` 量进度**:robocopy 会预分配目标文件到源大小,目录表观大小 1 秒就"满"了,
   要测速度就跑完整拷贝计时;也别在刚写完语料时测(脏页回写会抢盘)。
   ⑤ 大文件负载(几百 MB/个)自然事务率只有几十~一两百/s,**通常不需要 `--iops`**;
   给小文件负载限速才有意义。
   ⑥ **`--iops` 只在「大量小文件」负载用**:它靠反复挂起/恢复进程实现,挂起撞上同步大块写会让
   目标永久卡在内核等待(taskkill 都杀不掉,需重启;2026-10-27 实测踩到过)。现版本每秒探测
   平均传输块,≥256KB 自动停用并在日志提示,所以大文件负载会被自动放行(仅慢 10%)。
   想让路优先用 `--io-prio verylow` / `--prio below`;要限带宽用 `--io`。
   ⑦ **测速只能用进程级 `GetProcessIoCounters`**:robocopy 预分配目标文件,`du`/`.Length` 会
   一开始就显示全量,曾据此得出"`--io` 不生效"的错误结论。
6. **`--timeout` 到期会杀整棵树**:`TerminateJobObject` 连子进程一起终止,返回 124;
   限速冻结的时间也计入墙钟(合理:用户等的是它结束)。
7. **`--cpu` 当 IO 节流阀只在"真吃 CPU"时成立, 别用在解压上**:压缩包里成员若是本来就压过的
   视频/图片, 7z 解它们几乎不耗 CPU, `--cpu 1%` 实测仍有 210MB/s(而不限速 419MB/s);
   换一份真压缩过的包同一参数又掉到 10MB/s 级 —— 同一参数差 20 倍, 用户会形容"不稳"。
   要限 IO 就用 `--io`(Windows 有应用层, 缓冲写也管);`--cpu` 只作为"压住压缩/转码这类
   CPU 密集负载"的辅助维度叠加。
8. **限速生效的判断**:撞顶时任务变慢是预期行为;若完全没慢,先确认负载是直写 IO
   (坑 #1),再看摘要行是否带上了对应限制。
9. **分平台差异(别把 Windows 的坑照搬到 Linux)**:
   - `--io`:**Linux 上缓冲写回也限得住**(实测 `dd conv=fsync` 从 2.3GB/s 压到 21MB/s,
     `io.max` 21MB/s 目标 20)。坑 #1/#7 那套「缓冲写穿透 / 用 CPU 当节流阀」是 Windows 特有。
   - `--iops`:Linux 是 `io.max riops/wiops`,内核节流,不挂起进程;Windows 才是占空比挂起。
     设备名用 `sda`/`nvme0n1`/`all`,不给 = 所有物理盘。
   - `--mem-total`:Linux 是 `memory.max`,撞顶是**内核 OOM 杀整棵树**(退出 137 + 日志
     「OOM kill N 次」),不是 Windows 那种「分配失败」。
   - `--mem`:Linux 是 `RLIMIT_DATA`(私有匿名内存),撞顶 `MemoryError`/分配失败。
   - `--procs`:Linux 的 `pids.max` **按任务计,线程也算** —— `--procs 1` 会让 Go/Java 直接崩,
     防 fork 炸弹给 8/16 这种量级。
   - `--io-prio`:Linux 走 `io.weight`,需要 BFQ/iocost,否则程序会提示「实际不限速」;
     要限速请用 `--io`/`--iops`。
   - 没有权限时要显式降级(`--best-effort` 或 `systemd-run`),不要以为限制生效了。

## 5. 退出统计怎么用

正常退出打印三行:退出码 + CPU 时间(user/kernel)、峰值 commit(单进程/整棵树)。
- 退出码 1455 相关错误 → 内存顶被撞(坑 #3)。
- 进程数顶被撞 → 子进程创建失败,退出码来自被拒的子进程。
- IO 没被限住 → 对照坑 #1/#2 排查,不要盲目调大数值。
- `--iops` 会额外打印每块盘「均值/峰值/事务总数」+ 冻结占空比;占空比长期 >90% 说明目标低于该盘背景负载。
- `--timeout` 命中时退出码是 **124**(不是子进程的原退出码),日志会明确写「超时 Xs: 已终止整棵进程树」。
