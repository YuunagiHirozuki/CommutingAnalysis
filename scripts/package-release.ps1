# 构建 Windows 免安装发布包:前端构建产物内嵌进单个 exe + 城市数据 + 配置。
# 用法: powershell -ExecutionPolicy Bypass -File scripts\package-release.ps1 -Version v1.0.0
param(
    [string]$Version = "v1.0.0",
    [string]$OutDir = ""
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
if (-not $OutDir) { $OutDir = Join-Path $root "dist-release" }

$frontendDir = Join-Path $root "frontend"
$backendDir = Join-Path $root "backend"
$dataDir = Join-Path $root "data"
$pkgName = "CommutingAnalysis-$Version-windows-amd64"
$stagingDir = Join-Path $OutDir $pkgName
$zipPath = Join-Path $OutDir "$pkgName.zip"

Write-Host "[1/5] 构建前端 (pnpm)..."
Push-Location $frontendDir
try {
    pnpm install --frozen-lockfile
    if ($LASTEXITCODE -ne 0) { throw "pnpm install 失败" }
    pnpm run build
    if ($LASTEXITCODE -ne 0) { throw "pnpm build 失败" }
} finally { Pop-Location }

Write-Host "[2/5] 同步前端构建产物到 backend/web/dist..."
$webDist = Join-Path $backendDir "web\dist"
if (Test-Path $webDist) { Remove-Item -Recurse -Force $webDist }
New-Item -ItemType Directory -Force $webDist | Out-Null
Copy-Item -Recurse -Force (Join-Path $frontendDir "dist\*") $webDist

Write-Host "[3/5] 运行 Go 测试并构建 exe..."
Push-Location $backendDir
try {
    go test ./internal/...
    if ($LASTEXITCODE -ne 0) { throw "go test 失败" }
    go build -trimpath -ldflags "-s -w" -o (Join-Path $OutDir "CommutingAnalysis.exe") ./cmd/server
    if ($LASTEXITCODE -ne 0) { throw "go build 失败" }
} finally { Pop-Location }

Write-Host "[4/5] 组装发布目录..."
if (Test-Path $stagingDir) { Remove-Item -Recurse -Force $stagingDir }
New-Item -ItemType Directory -Force $stagingDir | Out-Null
New-Item -ItemType Directory -Force (Join-Path $stagingDir "config") | Out-Null
New-Item -ItemType Directory -Force (Join-Path $stagingDir "data") | Out-Null

Move-Item -Force (Join-Path $OutDir "CommutingAnalysis.exe") (Join-Path $stagingDir "CommutingAnalysis.exe")

# 发布配置:去掉开发者本机代理,数据目录相对 exe 所在目录
$cfg = Get-Content (Join-Path $backendDir "config\config.json") -Raw -Encoding UTF8 | ConvertFrom-Json
$cfg.network.proxyURL = ""
$cfg.data.root = "data"
$cfg.data.fallback = "data/test"
$cfgText = $cfg | ConvertTo-Json -Depth 10
[IO.File]::WriteAllText(
    (Join-Path $stagingDir "config\config.json"),
    $cfgText + "`n",
    (New-Object System.Text.UTF8Encoding($false))
)

$cityDirs = Get-ChildItem -Path $dataDir -Directory | Where-Object {
    $_.Name -ne "test" -and (Test-Path (Join-Path $_.FullName "city.json"))
}
if (-not $cityDirs) { throw "data 目录下未发现城市数据(city.json)" }
foreach ($dir in $cityDirs) {
    Copy-Item -Recurse -Force $dir.FullName (Join-Path $stagingDir "data\$($dir.Name)")
}
$crossEdges = Join-Path $dataDir "cross_city_edges.json"
if (Test-Path $crossEdges) {
    Copy-Item -Force $crossEdges (Join-Path $stagingDir "data\cross_city_edges.json")
}

Copy-Item -Force (Join-Path $root "README.md") (Join-Path $stagingDir "README.md")
Copy-Item -Force (Join-Path $root "LICENSE") (Join-Path $stagingDir "LICENSE")

$usage = @"
公共交通可达区域分析系统 $Version（Windows x64 免安装版）
============================================================

使用步骤
1. 将整个压缩包解压到任意目录（请保留 exe、config、data 的相对位置，不要只单独移动 exe）。
2. 双击 CommutingAnalysis.exe。
3. 程序启动后会自动用默认浏览器打开 http://127.0.0.1:8080 ；若未自动打开，请手动访问该地址。
4. 在页面中选择城市 / 地图视角，搜索地名或在地图上点击选点，选择 30/45/60/90 分钟后点击「计算可达区域」。
5. 如需跨城分析，当所选城市存在连通城市时可勾选「自动跨城分析」（默认关闭），结果会按城市拆分显示可达站点与网格。
6. 关闭控制台窗口即停止服务。

说明
- 本版本已内嵌前端页面，无需安装 Go、Node.js、pnpm 或 Python。
- 地图底图（OpenStreetMap / Esri）与地名搜索（Nominatim）需要联网；可达性计算本身完全在本机离线完成。
- 如 8080 端口被占用，可修改 config/config.json 中 server.port 后重启。
- 输出为基于网络拓扑与平均速度模型估算的「理论可达区域」，并非实时导航结果。
- 城市数据来源：CPTOND-2025（China Public Transport Operation Network Dataset 2025）。
"@
[IO.File]::WriteAllText(
    (Join-Path $stagingDir "使用说明.txt"),
    $usage,
    (New-Object System.Text.UTF8Encoding($false))
)

Write-Host "[5/5] 压缩发布包..."
if (Test-Path $zipPath) { Remove-Item -Force $zipPath }
Compress-Archive -Path $stagingDir -DestinationPath $zipPath -CompressionLevel Optimal

$hash = (Get-FileHash $zipPath -Algorithm SHA256).Hash
$sizeMB = [math]::Round((Get-Item $zipPath).Length / 1MB, 2)
Write-Host "发布包: $zipPath"
Write-Host "大小: $sizeMB MB"
Write-Host "SHA256: $hash"
