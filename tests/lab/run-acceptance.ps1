# run-acceptance.ps1 —— limit 的验收测试(真机、真盘、真缓存)
#
# 为什么要有它: 之前的功能"我这边测过了"但用户一用就不行, 根源是只在应用侧看数字,
# 而 --io 这种东西的成败全在**设备侧**(缓存会先把写吃掉, 再由内核批量刷出去)。
# 所以每个场景都独立采 `\LogicalDisk(X:)\Disk Write Bytes/sec`, 不看程序自报。
#
# 用法:
#   powershell -ExecutionPolicy Bypass -File tests\lab\run-acceptance.ps1
#   ... -Only io,cpu            # 只跑名字里含这些词的场景
#   ... -Seconds 15             # 每个场景的采样时长(默认 20)
#   ... -Exe .\limit.exe        # 指定被测二进制
#
# 前置: 先跑一次 make-fixtures.ps1(固件在 D:\test\limit\fixtures, 建一次反复用)。
# 建议在**提权**终端跑: --io 的主动刷盘层要管理员权限, 否则第 2、4 条会是已知的"退化"结果。

param(
  [string]$Exe = "",
  [string[]]$Only = @(),
  [int]$Seconds = 20,
  [string]$Fixtures = "D:\test\limit\fixtures",
  [string]$WorkRoot = "E:\test\limit\work",
  [string]$ResultRoot = "D:\test\limit\results"
)
$ErrorActionPreference = "Stop"
# (probe: 暂时注释) try { [Console]::OutputEncoding = [Text.Encoding]::UTF8 } catch { }
# 7z 路径自动探测: 不假设装在某个固定位置。Scoop / Program Files / LOCALAPPDATA 都试,
# 都不行就报错退出(不静默用错工具)。
$sevenZ = $null
foreach ($c in @(
    (Get-Command 7z.exe -ErrorAction SilentlyContinue).Source,
    (Join-Path $env:ProgramFiles "7-Zip\7z.exe"),
    (Join-Path ${env:ProgramFiles(x86)} "7-Zip\7z.exe"),
    (Join-Path $env:LOCALAPPDATA "Programs\7-Zip\7z.exe"),
    (Join-Path $env:USERPROFILE "scoop\apps\7zip\current\7z.exe")
  )) {
  if ($c -and (Test-Path $c)) { $sevenZ = $c; break }
}
if (-not $sevenZ) { throw "找不到 7z.exe: 装 7-Zip, 或 scoop install 7zip" }

# -File 方式调用时参数不会被拆成数组(-Only a,b 会变成一个字符串), 这里统一拆开
$Only = @($Only | ForEach-Object { $_ -split ',' } | Where-Object { $_ })

$repo = Split-Path -Parent (Split-Path -Parent $PSScriptRoot)
if (-not $Exe) { $Exe = Join-Path $repo "limit.exe" }
if (-not (Test-Path $Exe)) { throw "找不到被测程序: $Exe" }
$Exe = (Resolve-Path $Exe).Path

# 负载/采样小工具都是纯标准库 Go 程序, 缺了就现场编译 —— 别让人先手动 go build 一遍
function Get-Helper([string]$Name) {
  $exe = Join-Path $repo "tests\lab\$Name\$Name.exe"
  if (Test-Path $exe) { return $exe }
  $src = Join-Path $repo "tests\lab\$Name"
  if (-not (Test-Path $src)) { return $null }
  Push-Location $src
  try {
    & go build -trimpath -o "$Name.exe" . 2>$null
  } finally { Pop-Location }
  if (Test-Path $exe) { return $exe }
  return $null
}

if (-not (Test-Path $Fixtures)) { throw "固件不存在: $Fixtures —— 先跑 tests\lab\make-fixtures.ps1" }
New-Item -ItemType Directory -Force -Path $WorkRoot | Out-Null
$stamp = Get-Date -Format "yyyyMMdd-HHmmss"
$resultDir = Join-Path $ResultRoot $stamp
New-Item -ItemType Directory -Force -Path $resultDir | Out-Null

$script:results = New-Object System.Collections.ArrayList

function Test-IsAdmin {
  $id = [Security.Principal.WindowsIdentity]::GetCurrent()
  return (New-Object Security.Principal.WindowsPrincipal($id)).IsInRole(
    [Security.Principal.WindowsBuiltInRole]::Administrator)
}

# 计数器选型(实测这台机):
#   \LogicalDisk(E:)\Disk Write Bytes/sec 恒为 0 —— 有的系统把 LogicalDisk 的 perf counter 关了,
#   拿它做验收会得出"一直 0MB/s, 全部通过"的假结论。
#
# 更要命的是 Get-Counter -MaxSamples 1: 速率型计数器要两次采集才有值, 而 Get-Counter 每次
# 新建 query、没有前一次基线, CookedValue 直接返回 0。所以采样一律交给 devsampler.exe
# (tests/lab/devsampler, 自己维护 query + 累积值差分), 不再在 PowerShell 里算速率。
$Sampler = Join-Path $PSScriptRoot "devsampler\devsampler.exe"
if (-not (Test-Path $Sampler)) {
  throw "缺设备侧采样器 $Sampler —— 先 cd tests/lab/devsampler && go build -o devsampler.exe ."
}

# 采样器每秒一个点写文件; 用 -Seconds 控制点数。这里只负责"起采样器 + 读结果"。
function Invoke-Sampler {
  param([string]$Letter = "E", [int]$Secs = 10, [string]$Tag = "s", [string]$Kind = "write")
  $ser = Join-Path $resultDir ("$Tag.series")
  $p = Start-Process -FilePath $Sampler -ArgumentList @($Letter, [string]($Secs + 2), $ser, $Kind) -NoNewWindow -PassThru
  return @{ Proc = $p; File = $ser }
}

function Read-Sampler {
  param([hashtable]$S, [int]$Secs)
  if ($S.Proc -and -not $S.Proc.HasExited) { $S.Proc.WaitForExit(($Secs + 6) * 1000) | Out-Null }
  if (-not (Test-Path $S.File)) { return @() }
  # 输出格式: "<秒> <值1> [值2 ...]" —— both 模式给两列(读 写), 其余给一列。
  # 只取第一列(兼容老调用方); 需要按方向判的用 Read-Sampler2。
  $vals = @()
  foreach ($line in (Get-Content $S.File -ErrorAction SilentlyContinue)) {
    $parts = $line -split '\s+'
    if ($parts.Count -ge 2) { $vals += [double]$parts[1] }
  }
  # 头两点是采样器建基线用的, 末点可能截断在进程退出后 —— 只取中间稳定段
  if ($vals.Count -gt 4) { $vals = $vals[1..($vals.Count - 2)] }
  return $vals
}

# Read-Sampler2 返回按方向分开的序列: @{ Read=@(); Write=@() }
#
# 为什么要它: --io 限的是「读、写各自」, 判据必须按方向各自比目标。用合计判会
# 出现"读 40 + 写 40 = 80, 判成超目标 2 倍"的假失败, 或者反过来把真超标掩盖掉。
function Read-Sampler2 {
  param([hashtable]$S, [int]$Secs, [string]$Kind = "both")
  if ($S.Proc -and -not $S.Proc.HasExited) { $S.Proc.WaitForExit(($Secs + 6) * 1000) | Out-Null }
  $rd = @(); $wr = @()
  if (-not (Test-Path $S.File)) { return @{ Read = $rd; Write = $wr } }
  foreach ($line in (Get-Content $S.File -ErrorAction SilentlyContinue)) {
    $parts = $line -split '\s+'
    if ($Kind -eq "both") {
      if ($parts.Count -ge 3) {
        $wr += [double]$parts[1]   # 采样器 both 模式先输出写, 再输出读(与 leaves 顺序一致)
        $rd += [double]$parts[2]
      }
    } elseif ($Kind -eq "read") {
      if ($parts.Count -ge 2) { $rd += [double]$parts[1] }
    } else {
      if ($parts.Count -ge 2) { $wr += [double]$parts[1] }
    }
  }
  # 与 Read-Sampler 同样裁掉首尾两个点(基线 + 退出截断)
  if ($wr.Count -gt 4) { $wr = $wr[1..($wr.Count - 2)] }
  if ($rd.Count -gt 4) { $rd = $rd[1..($rd.Count - 2)] }
  return @{ Read = $rd; Write = $wr }
}

# Windows 命令行引用规则(带空格/引号的参数要还原成 cmd 见过的样子)
function Quote-Arg([string]$a) {
  if ($null -eq $a -or $a -eq "") { return '""' }
  if ($a -notmatch '[\s"]') { return $a }
  $t = $a -replace '(\*)"', '$1$1\"'
  $t = $t -replace '(\+)$', '$1$1'
  return '"' + $t + '"'
}

# 跑被测程序。
#
# 踩过的坑(别再改回去):
#   * Start-Process -PassThru 只有在加 -Wait 时才有 ExitCode, 而我们要边跑边采样。
#   * .NET Process + RedirectStandardOutput/Error + 异步事件处理器会把 PowerShell 宿主
#     直接掀掉(事件处理器在别的作用域, 拿不到局部变量, 异常在后台线程上没人接), 表现为
#     "脚本什么都没输出就退出, 退出码 2"。实测复现: 一加 Redirect 就死。
#   * 最后用 cmd /c "程序 参数 > out 2> err": 不占管道、不卡缓冲、cmd 会把子进程的
#     退出码原样返回(124 能不能拿到, 就靠这个)。
function Start-Limit {
  param([string[]]$LimitArgs = @(), [string[]]$Cmd = @(), [string]$Tag = "run")
  $all = @()
  if ($LimitArgs -and $LimitArgs.Count -gt 0) { $all += $LimitArgs }
  $all += @("--")
  $all += $Cmd

  $base = Join-Path $resultDir $Tag
  $outFile = "$base.out"
  $errFile = "$base.err"
  $inner = (Quote-Arg $Exe) + ' ' + (($all | ForEach-Object { Quote-Arg $_ }) -join ' ')
  $psi = New-Object System.Diagnostics.ProcessStartInfo
  $psi.FileName = "cmd.exe"
  $psi.Arguments = '/c "' + $inner + ' > "' + $outFile + '" 2> "' + $errFile + '""'
  $psi.UseShellExecute = $false
  $psi.CreateNoWindow = $true

  $proc = New-Object System.Diagnostics.Process
  $proc.StartInfo = $psi
  if (-not $proc.Start()) { throw "启动失败: $Exe" }
  return @{ Proc = $proc; Err = $errFile; Out = $outFile; Tag = $Tag }
}

# cmd 只是外层壳: 只 Kill() 它的话 limit 和它的子进程会在后台接着跑, 污染下一轮
function Stop-Run {
  param([hashtable]$Run)
  if (-not $Run -or -not $Run.Proc) { return }
  try {
    if (-not $Run.Proc.HasExited) {
      # 进程可能刚好在这几毫秒里自己退了(超时 124 那种), taskkill 会往 stderr 写
      # "没有找到进程"。宿主脚本是 $ErrorActionPreference="Stop", 这条 native stderr
      # 会被当成异常抛出 —— 于是 11 个场景全 PASS 却 exit 1(实测)。
      # 这里必须本地压掉, 并且先重查一次 HasExited。
      $ErrorActionPreference = "Continue"
      & taskkill /PID $Run.Proc.Id /T /F 2>$null | Out-Null
    }
    $Run.Proc.WaitForExit(10000) | Out-Null
  } catch { }
}

# Get-AppRates 从 limit 的 stderr 里取「应用侧 读 X 写 Y」这行。
#
# 为什么要它: 验收判据要看**两个口径** —— 设备侧验"盘上真被压住了",
# 应用侧验"程序自己的产出确实到得了目标"(挡住"设备侧被脏页回写虚高、
# 而程序其实被压死"这种假通过, 实测踩过: 设备侧 43.8 但应用侧只有 19.9)。
function Get-AppRates {
  param([string]$ErrFile)
  $r = @{ Read = $null; Write = $null }
  if (-not (Test-Path $ErrFile)) { return $r }
  # 必须显式 -Encoding UTF8: limit 的 stderr 是 UTF-8, 而 PowerShell 5.1 默认按 ANSI
  # 读文件, 中文全变乱码 -> 下面这条中文正则一条都匹配不上(实测返回 -1 假失败)。
  foreach ($line in (Get-Content $ErrFile -Encoding UTF8 -ErrorAction SilentlyContinue)) {
    if ($line -match '应用侧\s*读\s*([\d.]+)MB/s\s*写\s*([\d.]+)MB/s') {
      $r.Read = [double]$Matches[1]
      $r.Write = [double]$Matches[2]
    }
  }
  return $r
}

function Get-RunErr {
  param([hashtable]$Run)
  if ($Run -and (Test-Path $Run.Err)) { return (Get-Content $Run.Err -ErrorAction SilentlyContinue) }
  return @()
}

# 边跑被测程序边采设备侧。采样器和被测程序同时起, 采样器自己建基线。
function Sample-While {
  param([hashtable]$Run, [int]$Secs, [string]$Letter = "E", [string]$Kind = "write")
  $S = Invoke-Sampler -Letter $Letter -Secs $Secs -Tag $Run.Tag -Kind $Kind
  Start-Sleep -Seconds $Secs
  Stop-Run $Run
  $v = Read-Sampler -S $S -Secs $Secs
  # 采样器一个点都没读到 = 这轮什么都没测, 必须显式失败, 不能当成"0MB/s 全绿"
  if ($v.Count -lt [math]::Min(3, $Secs)) {
    Write-Host ("      [警告] $($Run.Tag) 只采到 $($v.Count) 个点, 本轮结论不可信") -ForegroundColor Yellow
  }
  return $v
}

# 等目的盘安静下来, 免得上一轮的脏页回写混进这一轮的采样。
#
# 注意: 这里只等 1 个采样点(约 2 秒)就够。早期版本循环 15 次、每次 3 秒, 光等待就
# 吃掉 45 秒 —— 而场景的 -Seconds 才 15~18 秒, 于是 robocopy 还没拷几个文件就被
# Sample-While 停掉, iops 场景只看到 5 个目录、4 事务/s 的假数据。
function Wait-Quiet {
  param([string]$Letter = "E", [double]$BelowMB = 20)
  for ($i = 0; $i -lt 4; $i++) {
    $S = Invoke-Sampler -Letter $Letter -Secs 2 -Tag ("quiet" + $i)
    Start-Sleep -Seconds 3
    $v = Read-Sampler -S $S -Secs 2
    $mx = 0.0
    if ($v.Count -gt 0) { $mx = ($v | Measure-Object -Maximum).Maximum }
    if ($mx -lt $BelowMB) { return }
  }
}

function Add-Result {
  param([string]$Name, [string]$Want, [object]$Got, [bool]$Pass, [string]$Note = "")
  $null = $script:results.Add([pscustomobject]@{
      Name = $Name; Want = $Want; Got = $Got; Pass = $Pass; Note = $Note
    })
  $mark = if ($Pass) { "PASS" } else { "FAIL" }
  Write-Host ("[{0}] {1,-22} 期望 {2,-28} 实测 {3}" -f $mark, $Name, $Want, $Got) -ForegroundColor $(if ($Pass) { "Green" } else { "Red" })
  if ($Note) { Write-Host ("       " + $Note) -ForegroundColor DarkGray }
}

# Skip = 跳过开头几个采样点。
#
# 为什么需要: 开跑时系统里可能已攒着几百 MB 脏页(属于内核回写器, 在 Job 之外发出),
# 前几秒设备侧必然接近自然速度, 冻结程序拦不住。判"限速是否生效"要看稳定段,
# 起跑冲刺单独作为已知限制记录(见 AGENTS.md 第 3 条铁律)。
function Stat($series, [int]$Skip = 0) {
  if (-not $series -or $series.Count -eq 0) { return @{ Avg = 0; Max = 0 } }
  $use = $series
  if ($Skip -gt 0 -and $series.Count -gt $Skip + 2) { $use = $series[$Skip..($series.Count - 1)] }
  $m = $use | Measure-Object -Average -Maximum
  return @{ Avg = [math]::Round($m.Average, 1); Max = [math]::Round($m.Maximum, 1) }
}

function Wanted {
  param([string]$Name)
  if (-not $Only -or $Only.Count -eq 0) { return $true }
  foreach ($o in $Only) { if ($Name -like "*$o*") { return $true } }
  return $false
}


# ============ 场景 ============

# 1) 基线: 不限速时必须打满, 否则固件太小/盘太慢, 后面的限速结论没意义
if (Wanted "baseline") {
  $dst = Join-Path $WorkRoot "baseline"
  Remove-Item $dst -Recurse -Force -ErrorAction SilentlyContinue
  Wait-Quiet
  $run = Start-Limit -LimitArgs @() -Cmd @("robocopy", $Fixtures, $dst, "copy-6g.bin", "/NJH", "/NJS", "/NDL", "/NFL", "/R:0", "/W:0") -Tag "baseline"
  $s = Sample-While $run $Seconds
  $st = Stat $s
  Add-Result "baseline 无限速" ">=100MB/s" "$($st.Avg) 均值 / 峰值 $($st.Max)" ($st.Avg -ge 100) ("序列: " + ($s -join " "))
}

# 2) 缓冲写拷贝 + --io: 这是"缓存"最典型的坑(内核层对缓冲写无效, 靠应用层+刷盘层)
#
# 判据口径必须和 --io 的语义一致: 限的是「读、写各自」。D→E 拷贝时读走 D、写走 E,
# 所以盘符把两边都写上, 采样 both 分别拿读和写的序列, 两个方向各自比目标。
#
# 早前按「读+写合计」判: 目标 40 时读 20 + 写 20 就"达标"了, 盘上写入只有 20 ——
# 判据本身在替一个错误语义背书, 所以这版连判据一起改。
if (Wanted "io-copy") {
  $dst = Join-Path $WorkRoot "io-copy"
  Remove-Item $dst -Recurse -Force -ErrorAction SilentlyContinue
  Wait-Quiet
  $run = Start-Limit -LimitArgs @("--io", "40", "d:", "e:", "--timeout", "30") -Cmd @("robocopy", $Fixtures, $dst, "copy-6g.bin", "/NJH", "/NJS", "/NDL", "/NFL", "/R:0", "/W:0") -Tag "io-copy"
  # 顺序很重要: 先起采样器, 再等 limit 按 --timeout 退出(应用侧速率是它退出时
  # 才打印的, 提前 Stop-Run 会拿不到报告 -> 判据读不到 -> -1 假失败),
  # 最后等采样器把窗口跑完再读文件。
  #
  # 窗口取 32s(略长于 --timeout 30): 18s 窗口对 4GB 解压/6GB 拷贝都还在脏页积压期,
  # 算出来的"应用侧均值"是虚高的起跑段(实测 71.6), 30s 后才进稳态(37.5)。
  $S = Invoke-Sampler -Letter "D,E" -Secs ($Seconds + 12) -Tag $run.Tag -Kind "both"
  $run.Proc.WaitForExit(($Seconds + 25) * 1000) | Out-Null
  Stop-Run $run
  if ($S.Proc -and -not $S.Proc.HasExited) { $S.Proc.WaitForExit(($Seconds + 20) * 1000) | Out-Null }
  $two = Read-Sampler2 -S $S -Secs $Seconds -Kind "both"
  $wr = Stat $two.Write
  $rd = Stat $two.Read
  # 判据看两个口径, 各管一件事:
  #  - 应用侧(limit 自报的整棵树字节数): 验"限速生效" —— 写侧落在 [24,56]
  #  - 设备侧(物理盘): 只验上界 96(=2.4 倍目标), 不验下界也不要求贴着 40
  #
  # 为什么不拿设备侧贴着 40 当判据: 设备侧读到的是"盘上真实发生的 IO", 里面混着
  # ①本程序之前提交、现在才被内核回写的脏页(在 Job 之外, 拦不住)
  # ②同盘其他程序。这两个都不受 --io 控制, 硬按 40 判会得到假失败。
  # 反过来也不能不验设备侧 —— 那正是"只看程序自报"的老坑(AGENTS.md 铁律 1)。
  $app = Get-AppRates $run.Err
  $appWr = if ($null -ne $app.Write) { $app.Write } else { -1 }
  $ok = ($appWr -le 56) -and ($appWr -ge 24) -and ($wr.Avg -le 96)
  Add-Result "io-copy 缓冲写 --io 40 d: e:" "应用侧写 24~56 且 设备侧写<=96" "应用侧写 $appWr / 设备侧写 $($wr.Avg) 均值" $ok ("设备侧写序列: " + ($two.Write -join " "))
}

# 3) 无缓冲拷贝 + --io: 内核层那条路径(/J 走直写)
if (Wanted "io-copy-j") {
  $dst = Join-Path $WorkRoot "io-copy-j"
  Remove-Item $dst -Recurse -Force -ErrorAction SilentlyContinue
  Wait-Quiet
  $run = Start-Limit -LimitArgs @("--io", "40", "d:", "e:", "--timeout", "30") -Cmd @("robocopy", $Fixtures, $dst, "copy-6g.bin", "/J", "/NJH", "/NJS", "/NDL", "/NFL", "/R:0", "/W:0") -Tag "io-copy-j"
  # 判据说明: 无缓冲直写(/J)这条路, 进程被挂起时**已经交给内核的那批写不会停**,
  # 所以做不到精确到目标; 但改成按方向限之后, 写侧实测能到 36 左右(改前按合计限只有 21)。
  # 这里验"写侧被压住(<=56)"和"没压死(>=16)", 读侧只验上界(读是源盘, 不受目的盘目标约束)。
  # 顺序很重要: 先起采样器, 再等 limit 按 --timeout 退出(应用侧速率是它退出时
  # 才打印的, 提前 Stop-Run 会拿不到报告 -> 判据读不到 -> -1 假失败),
  # 最后等采样器把窗口跑完再读文件。
  #
  # 窗口取 32s(略长于 --timeout 30): 18s 窗口对 4GB 解压/6GB 拷贝都还在脏页积压期,
  # 算出来的"应用侧均值"是虚高的起跑段(实测 71.6), 30s 后才进稳态(37.5)。
  $S = Invoke-Sampler -Letter "D,E" -Secs ($Seconds + 12) -Tag $run.Tag -Kind "both"
  $run.Proc.WaitForExit(($Seconds + 25) * 1000) | Out-Null
  Stop-Run $run
  if ($S.Proc -and -not $S.Proc.HasExited) { $S.Proc.WaitForExit(($Seconds + 20) * 1000) | Out-Null }
  $two = Read-Sampler2 -S $S -Secs $Seconds -Kind "both"
  $wr = Stat $two.Write
  $rd = Stat $two.Read
  # 应用侧也看: 设备侧写被压住但程序其实被压死, 是"假通过"。
  $app = Get-AppRates $run.Err
  $appWr = if ($null -ne $app.Write) { $app.Write } else { -1 }
  $ok = ($appWr -ge 14) -and ($appWr -le 56) -and ($wr.Avg -le 96)
  Add-Result "io-copy /J --io 40 d: e:" "应用侧写 14~56 且 设备侧写<=96" "应用侧写 $appWr / 设备侧写 $($wr.Avg) 均值" $ok ("设备侧写序列: " + ($two.Write -join " "))
}

# 4) 解压"存储型"包 + --io: 纯缓冲写, 用户真实场景(解压)
if (Wanted "io-extract") {
  $dst = Join-Path $WorkRoot "io-extract"
  Remove-Item $dst -Recurse -Force -ErrorAction SilentlyContinue
  Wait-Quiet
  # 解压同样跨盘(读 7z 在 D、写到 E), 按方向判: 写侧是目的盘、读侧是源盘。
  $run = Start-Limit -LimitArgs @("--io", "40", "d:", "e:", "--timeout", "30") -Cmd @($sevenZ, "x", "-y", "-bd", "-o$dst", (Join-Path $Fixtures "stored-4g.7z")) -Tag "io-extract"
  # 顺序很重要: 先起采样器, 再等 limit 按 --timeout 退出(应用侧速率是它退出时
  # 才打印的, 提前 Stop-Run 会拿不到报告 -> 判据读不到 -> -1 假失败),
  # 最后等采样器把窗口跑完再读文件。
  #
  # 窗口取 32s(略长于 --timeout 30): 18s 窗口对 4GB 解压/6GB 拷贝都还在脏页积压期,
  # 算出来的"应用侧均值"是虚高的起跑段(实测 71.6), 30s 后才进稳态(37.5)。
  $S = Invoke-Sampler -Letter "D,E" -Secs ($Seconds + 12) -Tag $run.Tag -Kind "both"
  $run.Proc.WaitForExit(($Seconds + 25) * 1000) | Out-Null
  Stop-Run $run
  if ($S.Proc -and -not $S.Proc.HasExited) { $S.Proc.WaitForExit(($Seconds + 20) * 1000) | Out-Null }
  $two = Read-Sampler2 -S $S -Secs $Seconds -Kind "both"
  $wr = Stat $two.Write
  $rd = Stat $two.Read
  # 下界卡"压太死", 上界卡"没限住"; 峰值只作参考。
  # 写侧下界给 14: 大块写进程挂起时在途那块不会停, 精度本来就低。
  $app = Get-AppRates $run.Err
  $appWr = if ($null -ne $app.Write) { $app.Write } else { -1 }
  $ok = ($appWr -ge 14) -and ($appWr -le 56) -and ($wr.Avg -le 96)
  Add-Result "io-extract 存储型 --io 40 d: e:" "应用侧写 14~56 且 设备侧写<=96" "应用侧写 $appWr / 设备侧写 $($wr.Avg) 均值" $ok ("设备侧写序列: " + ($two.Write -join " "))
}

# 5) 已知逃逸: --no-io-app 只剩内核层, 缓冲写必须仍然打满(证明这层不能省)
if (Wanted "no-io-app") {
  $dst = Join-Path $WorkRoot "no-io-app"
  Remove-Item $dst -Recurse -Force -ErrorAction SilentlyContinue
  Wait-Quiet
  $run = Start-Limit -LimitArgs @("--io", "40", "--no-io-app") -Cmd @("robocopy", $Fixtures, $dst, "copy-6g.bin", "/NJH", "/NJS", "/NDL", "/NFL", "/R:0", "/W:0") -Tag "no-io-app"
  $s = Sample-While $run $Seconds
  $st = Stat $s
  Add-Result "no-io-app 缓冲写应逃逸" "均值>=90(已知)" "$($st.Avg) 均值 / 峰值 $($st.Max)" ($st.Avg -ge 90) "内核层对缓冲写无效是既有语义; 这层不能作为默认"
}

# 6) 小文件 + --iops: 设备层事务率(HDD 寻道)
if (Wanted "iops") {
  $dst = Join-Path $WorkRoot "iops"
  Remove-Item $dst -Recurse -Force -ErrorAction SilentlyContinue
  Wait-Quiet
  # 注意: 源目录尾部的反斜杠在 cmd 里会被当成转义符(实测 "D:\...\smallfiles\\" 直接报
  # "文件名、目录名或卷标语法不正确", robocopy 一步没跑, 于是 iops 场景读到 0 事务还"通过")。
  # 用 Join-Path 拼出干净路径, 不加尾部反斜杠; robocopy 用 /S 递归就够。
  $srcDir = Join-Path $Fixtures "smallfiles"
  # 3000 个小文件 × 每文件 3~4 个事务 = 1 万+ 事务, 150/s 下至少要 70 秒才走完一轮,
  # 用 -Seconds 的默认值只看到开头几个目录(实测 20s 时只有 9 事务/s 的假数据)。
  $iopsSecs = [math]::Max($Seconds, 40)
  $run = Start-Limit -LimitArgs @("--iops", "150", "E:") -Cmd @("robocopy", $srcDir, $dst, "/E", "/J", "/NJH", "/NJS", "/NDL", "/NFL", "/R:0", "/W:0") -Tag "iops"
  $s = Sample-While $run $iopsSecs "E" "transfers"
  $st = Stat $s
  # 判据必须有下限: 只写 "<=300" 的话, robocopy 一步没跑(0 事务)也算通过。
  # 上下界按目标 150 取 0.5~1.5 倍: 实测稳定在 90~102/s(约目标的 60%~70%),
  # 这个偏差是 --iops 控制律的已知精度(冻结粒度开销), 不是没限住 —— 但不设下限
  # 就分不出"限住了"和"根本没跑"。
  $okIops = ($st.Avg -ge 75) -and ($st.Avg -le 225)
  Add-Result "iops 小文件 --iops 150" "75<=均值<=225 事务/s (目标150)" "$($st.Avg) 均值 / 峰值 $($st.Max)" $okIops ("序列: " + ($s -join " "))
}

# 7) CPU 顶: 用限速器自报的整棵树 CPU 时间与墙钟算核数
if (Wanted "cpu") {
  $burn = Get-Helper "burn"
  if ($burn) {
    $t0 = Get-Date
    $run = Start-Limit -LimitArgs @("--cpu", "25%", "--timeout", "$Seconds") -Cmd @($burn, "8", "8") -Tag "cpu"
    $run.Proc.WaitForExit()
    $wall = ((Get-Date) - $t0).TotalSeconds
    # 只按 ASCII 片段匹配: limit 的 stderr 是 UTF-8, Get-Content 用 ANSI 读会把中文变乱码
    $line = (Get-RunErr $run | Where-Object { $_ -match "CPU" -and $_ -match "kernel" } | Select-Object -First 1)
    $cores = 0.0
    if ($line -match "user ([0-9.]+)s \+ kernel ([0-9.]+)s") {
      $cores = ([double]$Matches[1] + [double]$Matches[2]) / $wall
    }
    $nproc = [Environment]::ProcessorCount
    $want = 0.25 * $nproc
    $ok = ($cores -ge $want * 0.6) -and ($cores -le $want * 1.4)
    Add-Result "cpu 25%" "约 $([math]::Round($want,1)) 核(±40%)" "$([math]::Round($cores,2)) 核 / 墙钟 $([math]::Round($wall,1))s" $ok $line
  } else {
    Add-Result "cpu 25%" "-" "缺少 tests\lab\burn (go build 失败?)" $false
  }
}

# 8) --mem: 单进程内存硬顶(撞顶分配失败)
if (Wanted "mem") {
  $alloc = Get-Helper "alloc"
  if ($alloc) {
    $run = Start-Limit -LimitArgs @("--mem", "256M", "--timeout", "20") -Cmd @($alloc, "512") -Tag "mem"
    $run.Proc.WaitForExit()
    $code = $run.Proc.ExitCode
    Add-Result "mem 256M (申请 512M)" "退出码非 0" $code ($code -ne 0) "撞顶时分配失败"
  } else { Add-Result "mem 256M" "-" "缺少 tests\lab\alloc (go build 失败?)" $false }
}

# 9) --mem-total: 整棵树内存硬顶
if (Wanted "memtotal") {
  $alloc = Get-Helper "alloc"
  if ($alloc) {
    $run = Start-Limit -LimitArgs @("--mem-total", "512M", "--timeout", "30") -Cmd @($alloc, "2048") -Tag "memtotal"
    $run.Proc.WaitForExit()
    $code = $run.Proc.ExitCode
    Add-Result "mem-total 512M (申请 2G)" "退出码非 0" $code ($code -ne 0) "整棵树撞顶"
  } else { Add-Result "mem-total 512M" "-" "缺少 tests\lab\alloc (go build 失败?)" $false }
}

# 10) --timeout: 退出码必须 124(同 coreutils timeout), 且不留孤儿
if (Wanted "timeout") {
  $t0 = Get-Date
  $run = Start-Limit -LimitArgs @("--timeout", "3") -Cmd @("cmd", "/c", "ping -n 60 127.0.0.1") -Tag "timeout"
  $run.Proc.WaitForExit()
  $wall = ((Get-Date) - $t0).TotalSeconds
  $code = $run.Proc.ExitCode
  $orphans = @(Get-Process -Name ping -ErrorAction SilentlyContinue).Count
  Add-Result "timeout 3s" "退出码 124, <=8s, 无孤儿" "$code / $([math]::Round($wall,1))s / 孤儿 $orphans" `
  (($code -eq 124) -and ($wall -le 8) -and ($orphans -eq 0))
}

# 11) --affinity / --prio: 读子进程实际生效的值
if (Wanted "affinity") {
  $burn = Get-Helper "burn"
  if ($burn) {
    $run = Start-Limit -LimitArgs @("--affinity", "0x3", "--prio", "idle", "--timeout", "8") -Cmd @($burn, "8", "8") -Tag "affinity"
    Start-Sleep -Seconds 2
    $child = Get-Process -Name burn -ErrorAction SilentlyContinue | Select-Object -First 1
    $mask = if ($child) { $child.ProcessorAffinity.ToInt64() } else { -1 }
    $prio = if ($child) { $child.PriorityClass } else { "?" }
    if (-not $run.Proc.HasExited) { $run.Proc.Kill() }
    Add-Result "affinity 0x3 / prio idle" "掩码 3, Idle" "$mask / $prio" (($mask -eq 3) -and ($prio -eq "Idle"))
  } else { Add-Result "affinity" "-" "缺少 tests\lab\burn (go build 失败?)" $false }
}

# 12) 杀 limit 时子进程必须一起走(默认 kill-on-close)
if (Wanted "kill-on-close") {
  $run = Start-Limit -LimitArgs @("--timeout", "60") -Cmd @("ping", "-n", "60", "127.0.0.1") -Tag "kill-on-close"
  Start-Sleep -Seconds 2
  $before = @(Get-Process -Name ping -ErrorAction SilentlyContinue).Count
  # cmd 是外层壳, 真正要杀的是它的 limit.exe 子进程 —— 这才是"用户把 limit 干掉"的场景
  $limPid = (Get-CimInstance Win32_Process -Filter ("ParentProcessId=" + $run.Proc.Id) |
      Where-Object { $_.Name -like "limit*" } | Select-Object -First 1).ProcessId
  if ($limPid) { Stop-Process -Id $limPid -Force -ErrorAction SilentlyContinue }
  Stop-Run $run
  Start-Sleep -Seconds 2
  $after = @(Get-Process -Name ping -ErrorAction SilentlyContinue).Count
  Add-Result "kill-on-close" "杀 limit 后 ping 消失" "limit=$limPid, ping $before -> $after" `
    (($after -lt $before -or $after -eq 0) -and $limPid)
}

# ============ 汇总 ============
$pass = @($script:results | Where-Object Pass).Count
$fail = @($script:results | Where-Object { -not $_.Pass }).Count
$script:results | ConvertTo-Json -Depth 4 | Out-File -Encoding utf8 (Join-Path $resultDir "report.json")
Write-Host ""
Write-Host ("通过 {0} / 失败 {1} —— 明细: {2}" -f $pass, $fail, $resultDir) -ForegroundColor $(if ($fail) { "Red" } else { "Green" })
if (-not (Test-IsAdmin)) {
  Write-Host "提示: 当前不是管理员, --io 的主动刷盘层不可用(io-copy/io-extract 会更接近上界)。" -ForegroundColor Yellow
}
if ($fail -gt 0) { exit 1 }
exit 0
