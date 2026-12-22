param(
  [ValidateSet('start','stop','status')]
  [string]$Action = 'start'
)

# 在这台 Windows 电脑上运行 lansend（局域网投递）。
# 数据目录在 pc-drop\data，日志在 pc-drop\logs。
#
# 两个进程：
#   lansend.exe   只监听 127.0.0.1:18088（真正的服务）
#   node.exe      pc-drop-proxy.js，监听 0.0.0.0:8088，把字节原样转给 lansend
# 多一层转发是因为这台电脑当前 Wi-Fi 属于“公用网络”，Windows 防火墙只放行
# 了 node.exe，没放行 lansend.exe（标准用户改不了防火墙规则）。

$ErrorActionPreference = 'Stop'
$here = $PSScriptRoot
if (-not $here) { $here = Split-Path -Parent $MyInvocation.MyCommand.Path }

$exe = Join-Path $here 'dist\lansend.exe'
$proxyScript = Join-Path $here 'pc-drop-proxy.js'
$ledScript = Join-Path $here 'led\led-daemon.js'
$root = Join-Path $here 'pc-drop'
$dataDir = Join-Path $root 'data'
$logDir = Join-Path $root 'logs'
$errLog = Join-Path $logDir 'drop.log'
$outLog = Join-Path $logDir 'drop.out.log'
$proxyOutLog = Join-Path $logDir 'proxy.out.log'
$proxyErrLog = Join-Path $logDir 'proxy.err.log'
$ledOutLog = Join-Path $logDir 'led.out.log'
$ledErrLog = Join-Path $logDir 'led.err.log'
$pidFile = Join-Path $root 'drop.pid'
$proxyPidFile = Join-Path $root 'drop-proxy.pid'
$ledPidFile = Join-Path $root 'led.pid'
$port = 8088
$upPort = 18088
$ledPort = 18089
$listen = '127.0.0.1:18088'

$nodeExe = ''
$nodeCmd = Get-Command node.exe -ErrorAction SilentlyContinue
if ($nodeCmd) { $nodeExe = $nodeCmd.Source }
if (-not $nodeExe) { $nodeExe = Join-Path $env:ProgramFiles 'nodejs\node.exe' }

# 按 PID 文件找进程；PID 文件丢了或过期，就按命令行里的路径兜底
function Find-DropProc {
  param([string]$PidFile, [string]$ProcName, [string]$Needle)
  if (Test-Path -LiteralPath $PidFile) {
    $idText = Get-Content -LiteralPath $PidFile -ErrorAction SilentlyContinue | Select-Object -First 1
    $procId = 0
    if ([int]::TryParse($idText, [ref]$procId)) {
      $p = Get-CimInstance Win32_Process -Filter "ProcessId = $procId" -ErrorAction SilentlyContinue
      if ($p -and $p.Name -eq $ProcName -and $p.CommandLine -and
          $p.CommandLine.IndexOf($Needle, [StringComparison]::OrdinalIgnoreCase) -ge 0) { return $p }
    }
  }
  Get-CimInstance Win32_Process -Filter "Name = '$ProcName'" -ErrorAction SilentlyContinue |
    Where-Object { $_.CommandLine -and $_.CommandLine.IndexOf($Needle, [StringComparison]::OrdinalIgnoreCase) -ge 0 } |
    Select-Object -First 1
}

function Get-LansendProcess { Find-DropProc $pidFile 'lansend.exe' $exe }
function Get-ProxyProcess { Find-DropProc $proxyPidFile 'node.exe' $proxyScript }
function Get-LedProcess { Find-DropProc $ledPidFile 'node.exe' $ledScript }

function Test-DropHttp {
  param([int]$Port, [int]$TimeoutSec = 2)
  try {
    $r = Invoke-WebRequest -Uri ("http://127.0.0.1:{0}/api/items" -f $Port) -UseBasicParsing -TimeoutSec $TimeoutSec
    return $r.StatusCode -eq 200
  } catch { return $false }
}

function Test-LedHttp {
  param([int]$TimeoutSec = 2)
  try {
    $r = Invoke-WebRequest -Uri ("http://127.0.0.1:{0}/api/led/state" -f $ledPort) -UseBasicParsing -TimeoutSec $TimeoutSec
    return $r.StatusCode -eq 200
  } catch { return $false }
}

# 启动灯带服务；起不来只返回 $null，不影响消息投递
function Start-LedDaemon {
  $existing = Get-LedProcess
  if ($existing -and (Test-LedHttp)) { return $existing }
  if ($existing) {
    Stop-Process -Id $existing.ProcessId -Force -ErrorAction SilentlyContinue
    Start-Sleep -Milliseconds 300
  }
  if (-not (Test-Path -LiteralPath $ledScript)) { return $null }
  foreach ($f in @($ledOutLog, $ledErrLog)) {
    if (Test-Path -LiteralPath $f) { Move-Item -LiteralPath $f -Destination ($f + '.prev') -Force }
  }
  $ledArg = '"' + $ledScript + '"'
  $lp = Start-Process -FilePath $nodeExe -ArgumentList $ledArg -WindowStyle Hidden `
    -RedirectStandardOutput $ledOutLog -RedirectStandardError $ledErrLog -PassThru
  [IO.File]::WriteAllText($ledPidFile, ([string]$lp.Id), (New-Object Text.UTF8Encoding($false)))
  $deadline = (Get-Date).AddSeconds(10)
  while ((Get-Date) -lt $deadline) {
    Start-Sleep -Milliseconds 300
    if ($lp.HasExited) { break }
    if (Test-LedHttp) { return $lp }
  }
  if (-not $lp.HasExited) { Stop-Process -Id $lp.Id -Force -ErrorAction SilentlyContinue }
  Remove-Item -LiteralPath $ledPidFile -ErrorAction SilentlyContinue
  return $null
}

# 等端口能应答；进程提前退出就立刻放弃，别干等到超时
function Wait-DropHttp {
  param([int]$Port, [int]$Seconds, $Proc)
  $deadline = (Get-Date).AddSeconds($Seconds)
  while ((Get-Date) -lt $deadline) {
    Start-Sleep -Milliseconds 300
    if ($Proc -and $Proc.HasExited) { return $false }
    if (Test-DropHttp -Port $Port) { return $true }
  }
  return $false
}

function Get-LanIPs {
  try {
    $all = @(Get-NetIPAddress -AddressFamily IPv4 -ErrorAction Stop |
      Where-Object { $_.IPAddress -notlike '127.*' -and $_.IPAddress -notlike '169.254.*' })
    # 优先列有默认网关的网卡（真正上网的那张），虚拟网卡/WSL 的地址排后面
    $gw = @(Get-NetRoute -DestinationPrefix '0.0.0.0/0' -ErrorAction SilentlyContinue |
      Where-Object { $_.NextHop -and $_.NextHop -ne '0.0.0.0' } |
      Select-Object -ExpandProperty InterfaceIndex -Unique)
    $preferred = @($all | Where-Object { $gw -contains $_.InterfaceIndex } |
      Select-Object -ExpandProperty IPAddress -Unique)
    $rest = @($all | Where-Object { $gw -notcontains $_.InterfaceIndex } |
      Select-Object -ExpandProperty IPAddress -Unique)
    if ($preferred.Count -gt 0) { return @($preferred + $rest) }
    return $rest
  } catch {
    @()
  }
}

function Show-Urls {
  param([int]$procId = 0)
  $ips = @(Get-LanIPs)
  Write-Host ''
  if ($procId -gt 0) {
    Write-Host ("本机投递已启动（lansend PID {0}）" -f $procId) -ForegroundColor Green
  }
  Write-Host ("  手机/电脑打开: http://127.0.0.1:{0}/" -f $port)
  foreach ($ip in $ips) {
    Write-Host ("  同一 Wi-Fi:    http://{0}:{1}/" -f $ip, $port)
  }
  Write-Host ("  数据目录:      {0}" -f $root)
  Write-Host ("  日志:          {0}" -f $errLog)
  Write-Host ("  灯带控制:      http://127.0.0.1:{0}/led" -f $port)
  Write-Host ("  转发:          {0} -> 127.0.0.1:{1}" -f $port, $upPort)
}

function Stop-DropAll {
  $lp = Get-LansendProcess
  $pp = Get-ProxyProcess
  $ledp = Get-LedProcess
  if ($pp) { Stop-Process -Id $pp.ProcessId -Force -ErrorAction SilentlyContinue }
  if ($ledp) { Stop-Process -Id $ledp.ProcessId -Force -ErrorAction SilentlyContinue }
  if ($lp) { Stop-Process -Id $lp.ProcessId -Force -ErrorAction SilentlyContinue }
  for ($i = 0; $i -lt 30; $i++) {
    $still = $false
    if ($pp -and (Get-Process -Id $pp.ProcessId -ErrorAction SilentlyContinue)) { $still = $true }
    if ($ledp -and (Get-Process -Id $ledp.ProcessId -ErrorAction SilentlyContinue)) { $still = $true }
    if ($lp -and (Get-Process -Id $lp.ProcessId -ErrorAction SilentlyContinue)) { $still = $true }
    if (-not $still) { break }
    Start-Sleep -Milliseconds 150
  }
  Remove-Item -LiteralPath $pidFile, $proxyPidFile, $ledPidFile -ErrorAction SilentlyContinue
  return @{ Lansend = $lp; Proxy = $pp; Led = $ledp }
}

if ($Action -eq 'status') {
  $lp = Get-LansendProcess
  $pp = Get-ProxyProcess
  $ledp = Get-LedProcess
  if ($ledp -and (Test-LedHttp)) {
    $ledLine = "灯带服务：运行中  PID={0}" -f $ledp.ProcessId
  } elseif ($ledp) {
    $ledLine = "灯带服务：进程在（PID={0}），但 HTTP 没有响应" -f $ledp.ProcessId
  } else {
    $ledLine = '灯带服务：未运行'
  }
  if (-not $lp -and -not $pp) {
    Write-Host '投递服务：未运行'
    Write-Host $ledLine
    exit 1
  }
  if (-not $lp -or -not $pp) {
    Write-Host ("投递服务：进程不完整（lansend={0} proxy={1}）；先运行停止投递.bat再启动。" -f [bool]$lp, [bool]$pp) -ForegroundColor Yellow
    Write-Host $ledLine
    exit 2
  }
  if (Test-DropHttp -Port $port -TimeoutSec 4) {
    Write-Host ("投递服务：运行中  lansend PID={0}  proxy PID={1}" -f $lp.ProcessId, $pp.ProcessId) -ForegroundColor Green
    Write-Host $ledLine
    Show-Urls
    exit 0
  }
  Write-Host ("投递服务：进程在（lansend={0}, proxy={1}），但 HTTP 没有响应" -f $lp.ProcessId, $pp.ProcessId) -ForegroundColor Yellow
  Write-Host $ledLine
  exit 2
}

if ($Action -eq 'stop') {
  $lp = Get-LansendProcess
  $pp = Get-ProxyProcess
  $ledp = Get-LedProcess
  if (-not $lp -and -not $pp -and -not $ledp) {
    Write-Host '投递服务本来就没在运行'
    Remove-Item -LiteralPath $pidFile, $proxyPidFile, $ledPidFile -ErrorAction SilentlyContinue
    exit 0
  }
  $r = Stop-DropAll
  Write-Host ("投递服务已停止（lansend PID {0}，proxy PID {1}，灯带 PID {2}）" -f $r.Lansend.ProcessId, $r.Proxy.ProcessId, $r.Led.ProcessId) -ForegroundColor Green
  exit 0
}

# ---- start ----

if (-not (Test-Path -LiteralPath $exe)) {
  Write-Host ("找不到程序：{0}" -f $exe) -ForegroundColor Red
  exit 1
}
if (-not (Test-Path -LiteralPath $proxyScript)) {
  Write-Host ("找不到转发脚本：{0}" -f $proxyScript) -ForegroundColor Red
  exit 1
}
if (-not (Test-Path -LiteralPath $nodeExe)) {
  Write-Host ("找不到 Node：{0}" -f $nodeExe) -ForegroundColor Red
  exit 1
}

$existingLp = Get-LansendProcess
$existingPp = Get-ProxyProcess
$existingLed = Get-LedProcess
if ($existingLp -and $existingPp) {
  if (Test-DropHttp -Port $port -TimeoutSec 3) {
    $ledp = $existingLed
    if (-not ($ledp -and (Test-LedHttp))) { $ledp = Start-LedDaemon }
    if ($ledp) {
      Write-Host ("灯带服务：运行中  PID={0}" -f $ledp.Id) -ForegroundColor Green
    } else {
      Write-Host '灯带服务未启动（不影响消息投递）' -ForegroundColor Yellow
    }
    Show-Urls -procId $existingLp.ProcessId
    exit 0
  }
  Write-Host '投递服务进程还在，但 HTTP 不响应。先运行停止投递.bat，再重新启动。' -ForegroundColor Yellow
  exit 1
} elseif ($existingLp -or $existingPp -or $existingLed) {
  Write-Host '发现上次没停干净的残留进程，先清理再启动。' -ForegroundColor Yellow
  Stop-DropAll | Out-Null
  Start-Sleep -Milliseconds 400
}

foreach ($p in @($port, $upPort, $ledPort)) {
  $owner = Get-NetTCPConnection -LocalPort $p -State Listen -ErrorAction SilentlyContinue | Select-Object -First 1
  if ($owner) {
    $op = Get-Process -Id $owner.OwningProcess -ErrorAction SilentlyContinue
    $oname = if ($op) { $op.ProcessName } else { '?' }
    Write-Host ("端口 {0} 被 {1}（PID {2}）占用了，无法启动。" -f $p, $oname, $owner.OwningProcess) -ForegroundColor Red
    exit 1
  }
}

New-Item -ItemType Directory -Force -Path $dataDir, $logDir | Out-Null

foreach ($f in @($errLog, $outLog, $proxyOutLog, $proxyErrLog)) {
  if (Test-Path -LiteralPath $f) { Move-Item -LiteralPath $f -Destination ($f + '.prev') -Force }
}

# 1) 真正的服务只监听回环，不直接面对局域网。
$argsList = @(
  '-addr', $listen,
  '-dir', $dataDir,
  '-days', '0'
)
$argString = ($argsList | ForEach-Object {
  if ($_ -match '\s') { '"' + $_ + '"' } else { $_ }
}) -join ' '

$sp = Start-Process -FilePath $exe -ArgumentList $argString -WindowStyle Hidden `
  -RedirectStandardOutput $outLog -RedirectStandardError $errLog -PassThru
[IO.File]::WriteAllText($pidFile, ([string]$sp.Id), (New-Object Text.UTF8Encoding($false)))

if (-not (Wait-DropHttp -Port $upPort -Seconds 20 -Proc $sp)) {
  Write-Host 'lansend 启动失败，最近的日志：' -ForegroundColor Red
  if (Test-Path -LiteralPath $errLog) { Get-Content -LiteralPath $errLog -Tail 20 -Encoding UTF8 }
  if (-not $sp.HasExited) { Stop-Process -Id $sp.Id -Force -ErrorAction SilentlyContinue }
  Remove-Item -LiteralPath $pidFile -ErrorAction SilentlyContinue
  exit 1
}

# 2) Node 做局域网入口：防火墙允许 node.exe 入站。
$nodeArg = '"' + $proxyScript + '"'
$np = Start-Process -FilePath $nodeExe -ArgumentList $nodeArg -WindowStyle Hidden `
  -RedirectStandardOutput $proxyOutLog -RedirectStandardError $proxyErrLog -PassThru
[IO.File]::WriteAllText($proxyPidFile, ([string]$np.Id), (New-Object Text.UTF8Encoding($false)))

if (-not (Wait-DropHttp -Port $port -Seconds 15 -Proc $np)) {
  Write-Host '转发进程启动失败，最近的日志：' -ForegroundColor Red
  if (Test-Path -LiteralPath $proxyErrLog) { Get-Content -LiteralPath $proxyErrLog -Tail 20 -Encoding UTF8 }
  if (-not $np.HasExited) { Stop-Process -Id $np.Id -Force -ErrorAction SilentlyContinue }
  Stop-Process -Id $sp.Id -Force -ErrorAction SilentlyContinue
  Remove-Item -LiteralPath $pidFile, $proxyPidFile -ErrorAction SilentlyContinue
  exit 1
}

Write-Host ("已启动，lansend PID={0}，proxy PID={1}" -f $sp.Id, $np.Id)

# 3) 灯带服务（可选）：起不来不影响消息投递
$ledp = Start-LedDaemon
if ($ledp) {
  Write-Host ("灯带服务已启动，PID={0}" -f $ledp.Id) -ForegroundColor Green
} else {
  Write-Host ("灯带服务启动失败（不影响消息投递，日志：{0}）" -f $ledErrLog) -ForegroundColor Yellow
}
Show-Urls -procId $sp.Id
Write-Host ''
Write-Host '停止请运行 停止投递.bat；重启电脑后需再次运行 启动投递.bat。'
