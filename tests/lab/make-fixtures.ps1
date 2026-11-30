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
$sevenZ = "C:\Program Files\7-Zip\7z.exe"
if (-not (Test-Path $sevenZ)) {
  $cand = (Get-Command 7z -ErrorAction SilentlyContinue).Source
  if ($cand) { $sevenZ = $cand } else { throw "找不到 7z.exe" }
}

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

Write-Host "[fixtures] 就绪:"
Get-ChildItem $fix | ForEach-Object {
  if ($_.PSIsContainer) {
    $n = (Get-ChildItem $_.FullName -Recurse -File).Count
    "  {0,-16} {1,6} 个文件" -f $_.Name, $n
  } else {
    "  {0,-16} {1,8:N0} MB" -f $_.Name, ($_.Length / 1MB)
  }
}
