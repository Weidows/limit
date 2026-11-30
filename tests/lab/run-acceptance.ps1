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
  [string]$ResultRoot = "<结果目录>"
)
$ErrorActionPreference = "Stop"
# (probe: 暂时注释) try { [Console]::OutputEncoding = [Text.Encoding]::UTF8 } catch { }
$sevenZ = "C:\Program Files\7-Zip\7z.exe"
if (-not (Test-Path $sevenZ)) { $sevenZ = (Get-Command 7z).Source }

# -File 方式调用时参数不会被拆成数组(-Only a,b 会变成一个字符串), 这里统一拆开
$Only = @($Only | ForEach-Object { $_ -split ',' } | Where-Object { $_ })

$repo = Split-Path -Parent (Split-Path -Parent $PSScriptRoot)
if (-not $Exe) { $Exe = Join-Path $repo "limit.exe" }
if (-not (Test-Path $Exe)) { throw "找不到被测程序: $Exe" }
$Exe = (Resolve-Path $Exe).Path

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
#   拿它做验收会得出"一直 0MB/s, 全部通过"的假结论。必须用 PhysicalDisk, 实例名形如 "1 E:"。
# 实例号(0/1/2...)会随硬件变化, 所以按盘符后缀动态解析。
$script:pdInstances = $null
function Get-PhysInst([string]$Letter) {
  if (-not $script:pdInstances) {
    $script:pdInstances = @()
    try {
      # 不要用正则去抠实例名: PowerShell 的 -match 会把 '\P' 当 Unicode 类别转义(\p{X}),
      # 直接报"格式不正确"。按括号切更稳。
      foreach ($path in (Get-Counter -ListSet PhysicalDisk -ErrorAction Stop).PathsWithInstances) {
        if ($path -notlike '*Disk Write Bytes/sec') { continue }
        $lp = $path.IndexOf('(')
        $rp = $path.IndexOf(')')
        if ($lp -lt 0 -or $rp -le $lp) { continue }
        $name = $path.Substring($lp + 1, $rp - $lp - 1)
        if ($name -eq '_Total') { continue }
        $script:pdInstances += $name
      }
    } catch { }
  }
  $suffix = ($Letter + ":").ToUpper()
  foreach ($i in $script:pdInstances) {
    if ($i.ToUpper().EndsWith($suffix)) { return $i }
  }
  return $null
}

function Get-DevRate {
  param([string]$Letter = "E", [ValidateSet("Write", "Read", "Transfers")]
    [string]$Kind = "Write")
  $inst = Get-PhysInst $Letter
  if (-not $inst) { return 0 }
  $leaf = switch ($Kind) {
    "Write" { 'Disk Write Bytes/sec' }
    "Read" { 'Disk Read Bytes/sec' }
    "Transfers" { 'Disk Transfers/sec' }
  }
  $counter = '\PhysicalDisk(' + $inst + ')\' + $leaf
  try { return (Get-Counter $counter -MaxSamples 1 -ErrorAction Stop).CounterSamples[0].CookedValue }
  catch { return 0 }
}

# 等目的盘安静下来, 免得上一轮的脏页回写混进这一轮的采样
function Wait-Quiet {
  param([string]$Letter = "E", [double]$BelowMB = 5)
  for ($i = 0; $i -lt 30; $i++) {
    if ((Get-DevRate $Letter) -lt ($BelowMB * 1MB)) { return }
    Start-Sleep -Seconds 2
  }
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
  if (-not $Run.Proc.HasExited) {
    & taskkill /PID $Run.Proc.Id /T /F 2>&1 | Out-Null
  }
  $Run.Proc.WaitForExit(10000) | Out-Null
}

function Get-RunErr {
  param([hashtable]$Run)
  if ($Run -and (Test-Path $Run.Err)) { return (Get-Content $Run.Err -ErrorAction SilentlyContinue) }
  return @()
}

function Sample-While {
  param([hashtable]$Run, [int]$Secs, [string]$Letter = "E", [string]$Kind = "Write")
  $series = @()
  for ($i = 0; $i -lt $Secs; $i++) {
    Start-Sleep -Seconds 1
    $series += [math]::Round((Get-DevRate $Letter $Kind) / 1MB, 1)
  }
  Stop-Run $Run
  return $series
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

function Stat($series) {
  if (-not $series -or $series.Count -eq 0) { return @{ Avg = 0; Max = 0 } }
  $m = $series | Measure-Object -Average -Maximum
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
if (Wanted "io-copy") {
  $dst = Join-Path $WorkRoot "io-copy"
  Remove-Item $dst -Recurse -Force -ErrorAction SilentlyContinue
  Wait-Quiet
  $run = Start-Limit -LimitArgs @("--io", "40") -Cmd @("robocopy", $Fixtures, $dst, "copy-6g.bin", "/NJH", "/NJS", "/NDL", "/NFL", "/R:0", "/W:0") -Tag "io-copy"
  $s = Sample-While $run $Seconds
  $st = Stat $s
  Add-Result "io-copy 缓冲写 --io 40" "均值<=56, 峰值<=200" "$($st.Avg) 均值 / 峰值 $($st.Max)" (($st.Avg -le 56) -and ($st.Max -le 200)) ("序列: " + ($s -join " "))
}

# 3) 无缓冲拷贝 + --io: 内核层那条路径(/J 走直写)
if (Wanted "io-copy-j") {
  $dst = Join-Path $WorkRoot "io-copy-j"
  Remove-Item $dst -Recurse -Force -ErrorAction SilentlyContinue
  Wait-Quiet
  $run = Start-Limit -LimitArgs @("--io", "40") -Cmd @("robocopy", $Fixtures, $dst, "copy-6g.bin", "/J", "/NJH", "/NJS", "/NDL", "/NFL", "/R:0", "/W:0") -Tag "io-copy-j"
  $s = Sample-While $run $Seconds
  $st = Stat $s
  Add-Result "io-copy /J --io 40" "均值<=56" "$($st.Avg) 均值 / 峰值 $($st.Max)" ($st.Avg -le 56) ("序列: " + ($s -join " "))
}

# 4) 解压"存储型"包 + --io: 纯缓冲写, 用户真实场景(解压)
if (Wanted "io-extract") {
  $dst = Join-Path $WorkRoot "io-extract"
  Remove-Item $dst -Recurse -Force -ErrorAction SilentlyContinue
  Wait-Quiet
  $run = Start-Limit -LimitArgs @("--io", "40") -Cmd @($sevenZ, "x", "-y", "-bd", "-o$dst", (Join-Path $Fixtures "stored-4g.7z")) -Tag "io-extract"
  $s = Sample-While $run $Seconds
  $st = Stat $s
  # 下界也要卡: 压太死说明控制律在过度限速
  Add-Result "io-extract 存储型 --io 40" "8<=均值<=56" "$($st.Avg) 均值 / 峰值 $($st.Max)" (($st.Avg -le 56) -and ($st.Avg -ge 8)) ("序列: " + ($s -join " "))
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
  $run = Start-Limit -LimitArgs @("--iops", "150", "E:") -Cmd @("robocopy", $Fixtures, $dst, "smallfiles", "/E", "/J", "/NJH", "/NJS", "/NDL", "/NFL", "/R:0", "/W:0") -Tag "iops"
  $s = Sample-While $run $Seconds "E" "Transfers"
  $st = Stat $s
  Add-Result "iops 小文件 --iops 150" "均值<=300 事务/s" "$($st.Avg) 均值 / 峰值 $($st.Max)" ($st.Avg -le 300) ("序列: " + ($s -join " "))
}

# 7) CPU 顶: 用限速器自报的整棵树 CPU 时间与墙钟算核数
if (Wanted "cpu") {
  $burn = Join-Path $repo "tests\burn.exe"
  if (Test-Path $burn) {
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
    Add-Result "cpu 25%" "-" "缺少 tests\burn.exe" $false
  }
}

# 8) --mem: 单进程内存硬顶(撞顶分配失败)
if (Wanted "mem") {
  $alloc = Join-Path $repo "tests\alloc.exe"
  if (Test-Path $alloc) {
    $run = Start-Limit -LimitArgs @("--mem", "256M", "--timeout", "20") -Cmd @($alloc, "512") -Tag "mem"
    $run.Proc.WaitForExit()
    $code = $run.Proc.ExitCode
    Add-Result "mem 256M (申请 512M)" "退出码非 0" $code ($code -ne 0) "撞顶时分配失败"
  } else { Add-Result "mem 256M" "-" "缺少 tests\alloc.exe" $false }
}

# 9) --mem-total: 整棵树内存硬顶
if (Wanted "memtotal") {
  $alloc = Join-Path $repo "tests\alloc.exe"
  if (Test-Path $alloc) {
    $run = Start-Limit -LimitArgs @("--mem-total", "512M", "--timeout", "30") -Cmd @($alloc, "2048") -Tag "memtotal"
    $run.Proc.WaitForExit()
    $code = $run.Proc.ExitCode
    Add-Result "mem-total 512M (申请 2G)" "退出码非 0" $code ($code -ne 0) "整棵树撞顶"
  } else { Add-Result "mem-total 512M" "-" "缺少 tests\alloc.exe" $false }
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
  $burn = Join-Path $repo "tests\burn.exe"
  if (Test-Path $burn) {
    $run = Start-Limit -LimitArgs @("--affinity", "0x3", "--prio", "idle", "--timeout", "8") -Cmd @($burn, "8", "8") -Tag "affinity"
    Start-Sleep -Seconds 2
    $child = Get-Process -Name burn -ErrorAction SilentlyContinue | Select-Object -First 1
    $mask = if ($child) { $child.ProcessorAffinity.ToInt64() } else { -1 }
    $prio = if ($child) { $child.PriorityClass } else { "?" }
    if (-not $run.Proc.HasExited) { $run.Proc.Kill() }
    Add-Result "affinity 0x3 / prio idle" "掩码 3, Idle" "$mask / $prio" (($mask -eq 3) -and ($prio -eq "Idle"))
  } else { Add-Result "affinity" "-" "缺少 tests\burn.exe" $false }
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
