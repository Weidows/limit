# make-fixtures.ps1 —— 生成/校验 limit 的持久化测试固件(放在机械盘上, 建一次反复用)
#
# 用法: powershell -ExecutionPolicy Bypass -File tests\lab\make-fixtures.ps1 [-Force]
#
# 固件不是每次跑测试都重建 —— 机械盘上重建要几分钟, 而且"每次都重新搞数据"正是
# 之前测试说不清道不明的原因。脚本幂等: 尺寸/类型对得上就跳过。

param(
  [string]$Root = "D:\test\limit",
  [switch]$Force
)
$ErrorActionPreference = "Stop"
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

$fix = Join-Path $Root "fixtures"
New-Item -ItemType Directory -Force -Path $fix | Out-Null
New-Item -ItemType Directory -Force -Path (Join-Path $Root "work") | Out-Null
New-Item -ItemType Directory -Force -Path "E:\test\limit\work" | Out-Null

function Size-MB($p) {
  if (Test-Path $p) { return [math]::Round((Get-Item $p).Length / 1MB, 0) }
  return -1
}

# ---------- 1) 存储型压缩包: 解压 = 纯缓冲写, 几乎不耗 CPU ----------
# 这是"缓存写"的主测具: 老版本的 --io 对它完全无效, --cpu 对它也压不住。
$stored = Join-Path $fix "stored-4g.7z"
if ($Force -or (Size-MB $stored) -lt 4000) {
  Write-Host "[fixtures] 生成 stored-4g.7z (4GB 存储型成员) ..."
  $tmp = Join-Path $env:TEMP "limit-fixture-src.bin"
  if (-not (Test-Path $tmp)) { fsutil file createnew $tmp 4294967296 | Out-Null }
  if (Test-Path $stored) { Remove-Item $stored -Force }
  & $sevenZ a -mx0 -t7z -bd $stored $tmp | Out-Null
  Remove-Item $tmp -Force -ErrorAction SilentlyContinue
}

# ---------- 2) 真压缩包: 大体积 + 真 LZMA 成员, 测 --io 对解压路径的限速 ----------
# 和上面的"存储型"互补: 存储型成员不压 CPU, 真压缩包解压会同时产生 CPU 与缓冲写。
# (注意: 别指望它当 CPU 对照组 —— 实测 2GB 解压只要 2.5 秒, 解码并不慢; 见下面注释。)
#
# 源数据必须用 mkdata 生成, 不能 `fsutil file createnew`:
#   全零文件 LZMA 压出来只有几百 KB, 等于没测。
#
# 实测记录(别把它当"CPU 密集解压"用): mkdata 2GB 源 → 1152MB 包, 解压只要 2.5 秒
# (830MB/s), 说明 7z 的 LZMA2 解码在这类数据上并不慢,"解压吃 CPU"这个假设是错的。
# 这个固件现在的用途是**大体积真压缩包**(测 --io 对解压路径的限速), 不是 CPU 对照组;
# 要比 CPU 负载请直接用 tests\burn.exe。
#
# 压缩级别取 -mx1: 实测 256MB 源 mx1 要 1.6s、mx5 要 131s, 而产物大小几乎一样
# (143/141/134MB) —— 熵已经决定了压缩比, 提高级别只是白烧时间。2GB 源 mx1 约 13 秒。
$mkdata = Join-Path $PSScriptRoot "mkdata\mkdata.exe"
if (-not (Test-Path $mkdata)) {
  Write-Host "[fixtures] 编译 mkdata ..."
  Push-Location (Join-Path $PSScriptRoot "mkdata")
  & go build -trimpath -o mkdata.exe .
  Pop-Location
  if (-not (Test-Path $mkdata)) { throw "编译 mkdata 失败, 需要 Go 工具链" }
}
$lzma = Join-Path $fix "lzma-2g.7z"
if ($Force -or (Size-MB $lzma) -lt 900) {
  Write-Host "[fixtures] 生成 lzma-2g.7z (2GB 源, LZMA -mx1) ..."
  $tmp = Join-Path $env:TEMP "limit-fixture-lzma.bin"
  Remove-Item $tmp -Force -ErrorAction SilentlyContinue
  & $mkdata $tmp 2147483648
  if ($LASTEXITCODE -ne 0 -or -not (Test-Path $tmp)) { throw "mkdata 生成源文件失败" }
  if (Test-Path $lzma) { Remove-Item $lzma -Force }
  & $sevenZ a -t7z -mx1 -bd -bso0 -bsp0 $lzma $tmp
  if ($LASTEXITCODE -ne 0) { throw "7z 压缩 lzma-2g.7z 失败, 退出码 $LASTEXITCODE" }
  Remove-Item $tmp -Force -ErrorAction SilentlyContinue
}

# ---------- 3) 大文件: 拷贝类测试(robocopy 缓冲 / /J 无缓冲) ----------
$big = Join-Path $fix "copy-6g.bin"
if ($Force -or (Size-MB $big) -lt 6000) {
  Write-Host "[fixtures] 生成 copy-6g.bin (6GB 原始文件) ..."
  if (Test-Path $big) { Remove-Item $big -Force }
  fsutil file createnew $big 6442450944 | Out-Null
}

# ---------- 4) 小文件树: --iops / --procs 用 ----------
$small = Join-Path $fix "smallfiles"
if ($Force -or -not (Test-Path $small) -or (Get-ChildItem $small -File -ErrorAction SilentlyContinue).Count -lt 3000) {
  Write-Host "[fixtures] 生成 smallfiles (3000 × 64KB) ..."
  Remove-Item $small -Recurse -Force -ErrorAction SilentlyContinue
  New-Item -ItemType Directory -Force -Path $small | Out-Null
  $buf = New-Object byte[] 65536
  (New-Object System.Random 42).NextBytes($buf)
  for ($i = 0; $i -lt 3000; $i++) {
    $d = Join-Path $small ("d{0:d2}" -f ($i % 20))
    if (-not (Test-Path $d)) { New-Item -ItemType Directory -Force -Path $d | Out-Null }
    [System.IO.File]::WriteAllBytes((Join-Path $d ("f{0:d5}.bin" -f $i)), $buf)
  }
}

# ---------- 收尾校验: 一个 0 字节的固件等于"什么都没测" ----------
# 踩过的坑: 7z 失败时脚本照样 exit 0, lzma-2g.7z 留下 0 字节, 后面的场景拿空文件跑,
# 结论全是假的。所以这里逐个查, 不对就非零退出。
$expect = @{
  "stored-4g.7z" = 4000
  "lzma-2g.7z"   = 900
  "copy-6g.bin"  = 6000
}
$bad = @()
foreach ($k in $expect.Keys) {
  $mb = Size-MB (Join-Path $fix $k)
  if ($mb -lt $expect[$k]) { $bad += "$k 只有 $mb MB (应 >= $($expect[$k]) MB)" }
}
$smallCount = (Get-ChildItem $small -Recurse -File -ErrorAction SilentlyContinue).Count
if ($smallCount -lt 3000) { $bad += "smallfiles 只有 $smallCount 个文件 (应 3000)" }

Write-Host "[fixtures] 就绪:"
Get-ChildItem $fix | ForEach-Object {
  if ($_.PSIsContainer) {
    $n = (Get-ChildItem $_.FullName -Recurse -File).Count
    "  {0,-16} {1,6} 个文件" -f $_.Name, $n
  } else {
    "  {0,-16} {1,8:N0} MB" -f $_.Name, ($_.Length / 1MB)
  }
}
if ($bad.Count -gt 0) {
  Write-Host "[fixtures] 固件不完整:" -ForegroundColor Red
  $bad | ForEach-Object { Write-Host "  - $_" -ForegroundColor Red }
  exit 1
}
Write-Host "[fixtures] 校验通过"
