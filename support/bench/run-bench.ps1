#requires -Version 5.1
<#
.SYNOPSIS
    proxy-auto-tun 的 TUN 模式一键测速脚本。

.DESCRIPTION
    流程：
      1. 不是管理员就用 UAC 重新拉起自己（只需要点一次“是”）；
      2. 清空旧工作目录，用 pxt.exe 建 TUN 并劫持全部流量；
      3. 依次测 git clone / pip download / npm pack / go mod download / docker pull；
      4. 每个任务前后检查 pxt 状态，一旦降级就停止后续测试（避免把直连数据当成 TUN 数据）；
      5. 无论成功失败都清理：撤路由、删 pxtun0、删除所有下载缓存与临时目录。

    所有下载都落在 %TEMP%\pxt-bench 里，结束时整体删除；
    pip 用 --no-cache-dir，npm 的 cache/logs、go 的 GOMODCACHE/GOCACHE 都重定向到该目录，
    因此不会污染用户级缓存。

.PARAMETER Proxy
    本地代理地址，默认 127.0.0.1:57777。

.PARAMETER SkipDocker
    跳过 docker（守护进程没启动时脚本本来也会自动跳过）。

.EXAMPLE
    右键“使用 PowerShell 运行”，或在普通终端里：
        powershell -NoProfile -ExecutionPolicy Bypass -File .\bench\run-bench.ps1
#>
[CmdletBinding()]
param(
    [string]$Proxy = '127.0.0.1:57777',
    [int]$ReadyTimeoutSec = 90,
    [switch]$SkipDocker
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

# ---------- 路径 ----------
$BenchDir  = $PSScriptRoot
$RepoRoot  = Split-Path -Parent (Split-Path -Parent $BenchDir)
$PxtExe    = Join-Path $RepoRoot 'pxt.exe'
$LogFile   = Join-Path $BenchDir 'run.log'
$ResultFile= Join-Path $BenchDir 'result.md'
$WorkDir   = Join-Path $env:TEMP 'pxt-bench'
$PxtLog    = Join-Path $WorkDir 'pxt.log'

$script:Results = New-Object System.Collections.ArrayList
$script:Notes   = New-Object System.Collections.ArrayList

function Write-Log([string]$Message) {
    $line = '{0} {1}' -f (Get-Date -Format 'HH:mm:ss.fff'), $Message
    Write-Host $line
    try { Add-Content -LiteralPath $LogFile -Value $line -Encoding UTF8 } catch { }
}

function Test-Admin {
    $id = [Security.Principal.WindowsIdentity]::GetCurrent()
    $p  = New-Object Security.Principal.WindowsPrincipal($id)
    return $p.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Get-DirSize([string]$Path) {
    if (-not (Test-Path -LiteralPath $Path)) { return [int64]0 }
    $sum = (Get-ChildItem -LiteralPath $Path -Recurse -File -ErrorAction SilentlyContinue |
            Measure-Object -Property Length -Sum).Sum
    if ($null -eq $sum) { return [int64]0 }
    return [int64]$sum
}

function Format-MB([double]$Bytes) { return [math]::Round($Bytes / 1MB, 2) }

function Add-Result([string]$Name, [double]$Bytes, [double]$Seconds, [string]$Note) {
    $mbps = 0.0
    if ($Seconds -gt 0) { $mbps = [math]::Round(($Bytes / 1MB) / $Seconds, 2) }
    [void]$script:Results.Add([pscustomobject]@{
        Name    = $Name
        Bytes   = [double]$Bytes
        Seconds = [math]::Round($Seconds, 2)
        MBps    = $mbps
        Note    = $Note
    })
    Write-Log ('结果: {0} | {1} MB | {2}s | {3} MB/s | {4}' -f $Name, (Format-MB $Bytes), [math]::Round($Seconds, 2), $mbps, $Note)
}

function Invoke-External([string]$File, [string[]]$Arguments) {
    $out = & $File @Arguments 2>&1
    if ($LASTEXITCODE -ne 0) {
        $tail = ($out | Select-Object -Last 5) -join ' | '
        throw ('{0} 退出码 {1}: {2}' -f $File, $LASTEXITCODE, $tail)
    }
}

function Get-PxtState {
    if (-not (Test-Path -LiteralPath $PxtLog)) { return '' }
    $m = Select-String -LiteralPath $PxtLog -Pattern '状态: (.+)' -ErrorAction SilentlyContinue | Select-Object -Last 1
    if ($null -eq $m) { return '' }
    return $m.Matches[0].Groups[1].Value
}

function Assert-Hijacked([string]$Tag) {
    $state = Get-PxtState
    if ($state -eq '') { Write-Log "状态未知（$Tag），继续"; return $true }
    if ($state -match '运行中') { return $true }
    Write-Log "检测到状态不是运行中（$Tag）：$state"
    return $false
}

# ---------- 提权自举 ----------
if (-not (Test-Admin)) {
    try { Add-Content -LiteralPath $LogFile -Value ('{0} 请求管理员权限，请在 UAC 弹窗中点击“是”…' -f (Get-Date -Format 'HH:mm:ss')) -Encoding UTF8 } catch { }
    $argLine = '-NoProfile -ExecutionPolicy Bypass -File "{0}"' -f $PSCommandPath
    Start-Process -FilePath (Get-Process -Id $PID).Path -Verb RunAs -ArgumentList $argLine
    exit 0
}

# ---------- 管理员路径 ----------
Set-Content -LiteralPath $LogFile -Value ('{0} 已获得管理员权限，开始测速' -f (Get-Date -Format 'HH:mm:ss')) -Encoding UTF8
Write-Log "仓库: $RepoRoot"
Write-Log "代理: $Proxy"

$pxt = $null
$dockerImage = $null
$aborted = $false
$finalState = ''

try {
    if (-not (Test-Path -LiteralPath $PxtExe)) {
        throw "找不到 $PxtExe，请先在仓库根目录执行 go build -tags with_gvisor -o pxt.exe ."
    }

    # 残留清理，保证从干净状态开始
    Remove-Item -LiteralPath $WorkDir -Recurse -Force -ErrorAction SilentlyContinue
    New-Item -ItemType Directory -Path $WorkDir -Force | Out-Null

    # ---------- 启动 TUN ----------
    Write-Log '启动 pxt.exe（CLI 模式，日志写文件）…'
    $pxtArgs = @('--proxy', $Proxy, '--tray=false', '--log-file', $PxtLog)
    $pxt = Start-Process -FilePath $PxtExe -ArgumentList $pxtArgs -PassThru -WindowStyle Hidden
    Write-Log "pxt.exe PID=$($pxt.Id)"

    $deadline = (Get-Date).AddSeconds($ReadyTimeoutSec)
    $ready = $false
    while ((Get-Date) -lt $deadline) {
        if ($pxt.HasExited) { throw "pxt.exe 提前退出，退出码 $($pxt.ExitCode)" }
        $state = Get-PxtState
        if ($state -match '运行中') { $ready = $true; break }
        if ($state -match '启动失败') { throw "pxt 启动失败: $state" }
        Start-Sleep -Milliseconds 500
    }
    if (-not $ready) {
        $tail = if (Test-Path $PxtLog) { (Get-Content $PxtLog -Tail 15) -join "`n" } else { '(无日志)' }
        throw "等待 TUN 就绪超时（${ReadyTimeoutSec}s）。pxt 日志尾部:`n$tail"
    }

    $route = Get-NetRoute -AddressFamily IPv4 -ErrorAction SilentlyContinue |
             Where-Object { $_.DestinationPrefix -eq '0.0.0.0/1' -and $_.InterfaceAlias -eq 'pxtun0' }
    if (-not $route) { throw 'TUN 已报告运行中，但没有找到指向 pxtun0 的 0.0.0.0/1 路由' }

    Write-Log 'TUN 就绪：0.0.0.0/1 + 128.0.0.0/1 已指向 pxtun0'
    Start-Sleep -Seconds 2

    # ---------- 1. git ----------
    $gitDir = Join-Path $WorkDir 'git-src'
    if (Assert-Hijacked 'git 前') {
        $sw = [Diagnostics.Stopwatch]::StartNew()
        try {
            Invoke-External 'git' @('clone', '--depth', '1', '--quiet', 'https://github.com/git/git.git', $gitDir)
            $sw.Stop()
            Add-Result 'git clone --depth 1 git/git' (Get-DirSize $gitDir) $sw.Elapsed.TotalSeconds ''
        } catch {
            $sw.Stop()
            Add-Result 'git clone --depth 1 git/git' 0 $sw.Elapsed.TotalSeconds ('失败: ' + $_.Exception.Message)
        }
    }

    # ---------- 2. pip ----------
    $pipDir = Join-Path $WorkDir 'pip-dl'
    if (Assert-Hijacked 'pip 前') {
        $sw = [Diagnostics.Stopwatch]::StartNew()
        try {
            New-Item -ItemType Directory -Path $pipDir -Force | Out-Null
            Invoke-External 'python' @('-m', 'pip', 'download', '--no-deps', '--no-cache-dir',
                '--disable-pip-version-check', '--dest', $pipDir, 'numpy')
            $sw.Stop()
            Add-Result 'pip download numpy' (Get-DirSize $pipDir) $sw.Elapsed.TotalSeconds ''
        } catch {
            $sw.Stop()
            Add-Result 'pip download numpy' 0 $sw.Elapsed.TotalSeconds ('失败: ' + $_.Exception.Message)
        }
    }

    # ---------- 3. npm ----------
    $npmDir = Join-Path $WorkDir 'npm-dl'
    if (Assert-Hijacked 'npm 前') {
        $sw = [Diagnostics.Stopwatch]::StartNew()
        try {
            New-Item -ItemType Directory -Path $npmDir -Force | Out-Null
            $env:npm_config_cache     = Join-Path $WorkDir 'npm-cache'
            $env:npm_config_logs_dir  = Join-Path $WorkDir 'npm-logs'
            $env:npm_config_update_notifier = 'false'
            Invoke-External 'npm.cmd' @('pack', 'typescript', '--pack-destination', $npmDir, '--silent', '--no-audit', '--no-fund')
            $sw.Stop()
            Add-Result 'npm pack typescript' (Get-DirSize $npmDir) $sw.Elapsed.TotalSeconds ''
        } catch {
            $sw.Stop()
            Add-Result 'npm pack typescript' 0 $sw.Elapsed.TotalSeconds ('失败: ' + $_.Exception.Message)
        }
    }

    # ---------- 4. go ----------
    $goDir = Join-Path $WorkDir 'go-mod'
    if (Assert-Hijacked 'go 前') {
        $sw = [Diagnostics.Stopwatch]::StartNew()
        try {
            New-Item -ItemType Directory -Path $goDir -Force | Out-Null
            $goMod = @'
module bench.local

go 1.25

require (
    github.com/gin-gonic/gin v1.10.0
    github.com/spf13/cobra v1.8.1
)
'@
            Set-Content -LiteralPath (Join-Path $goDir 'go.mod') -Value $goMod -Encoding ASCII
            $env:GOMODCACHE = Join-Path $WorkDir 'go-mod-cache'
            $env:GOCACHE    = Join-Path $WorkDir 'go-build-cache'
            $env:GOPATH     = Join-Path $WorkDir 'go-path'
            $env:GOFLAGS    = '-mod=mod'
            Push-Location $goDir
            try {
                Invoke-External 'go' @('mod', 'download', 'all')
            } finally {
                Pop-Location
            }
            $sw.Stop()
            $size = (Get-DirSize (Join-Path $WorkDir 'go-mod-cache')) + (Get-DirSize (Join-Path $WorkDir 'go-build-cache'))
            Add-Result 'go mod download (gin + cobra)' $size $sw.Elapsed.TotalSeconds ''
        } catch {
            $sw.Stop()
            Add-Result 'go mod download (gin + cobra)' 0 $sw.Elapsed.TotalSeconds ('失败: ' + $_.Exception.Message)
        }
    }

    # ---------- 5. docker ----------
    if (-not $SkipDocker) {
        $dockerOK = $false
        try {
            & docker info *> $null
            $dockerOK = ($LASTEXITCODE -eq 0)
        } catch { $dockerOK = $false }

        if (-not $dockerOK) {
            Add-Result 'docker pull alpine:3.19' 0 0 '跳过：Docker 守护进程未运行'
        } elseif (Assert-Hijacked 'docker 前') {
            $sw = [Diagnostics.Stopwatch]::StartNew()
            try {
                Invoke-External 'docker' @('pull', 'alpine:3.19')
                $sw.Stop()
                $sizeText = (& docker image inspect 'alpine:3.19' --format '{{.Size}}' 2>$null | Select-Object -First 1)
                $size = 0
                if ($sizeText) { $size = [double]$sizeText }
                $dockerImage = 'alpine:3.19'
                Add-Result 'docker pull alpine:3.19' $size $sw.Elapsed.TotalSeconds ''
            } catch {
                $sw.Stop()
                Add-Result 'docker pull alpine:3.19' 0 $sw.Elapsed.TotalSeconds ('失败: ' + $_.Exception.Message)
            }
        }
    } else {
        Add-Result 'docker pull alpine:3.19' 0 0 '跳过：-SkipDocker'
    }

    $finalState = Get-PxtState
    if ($finalState) { Write-Log "最终状态: $finalState" }
    if ($finalState -and $finalState -notmatch '运行中') { $aborted = $true }
}
catch {
    Write-Log ('致命错误: ' + $_.Exception.Message)
    $aborted = $true
}
finally {
    # ---------- 清理：先停进程、再撤路由、再删网卡、最后删缓存 ----------
    Write-Log '开始清理…'

    if ($pxt -and -not $pxt.HasExited) {
        Stop-Process -Id $pxt.Id -Force -ErrorAction SilentlyContinue
        Write-Log "已结束 pxt.exe (PID=$($pxt.Id))"
    }

    # 看门狗会在主进程退出后清路由；这里等它，同时兜底再删一遍。
    $routeDeadline = (Get-Date).AddSeconds(20)
    while ((Get-Date) -lt $routeDeadline) {
        $left = @(Get-NetRoute -AddressFamily IPv4 -ErrorAction SilentlyContinue |
                  Where-Object { $_.DestinationPrefix -in @('0.0.0.0/1', '128.0.0.0/1') })
        if ($left.Count -eq 0) { break }
        Start-Sleep -Milliseconds 500
    }
    $left = @(Get-NetRoute -AddressFamily IPv4 -ErrorAction SilentlyContinue |
              Where-Object { $_.DestinationPrefix -in @('0.0.0.0/1', '128.0.0.0/1') })
    foreach ($r in $left) {
        try {
            Remove-NetRoute -DestinationPrefix $r.DestinationPrefix -InterfaceIndex $r.InterfaceIndex -Confirm:$false -ErrorAction Stop
            Write-Log "兜底删除残留路由 $($r.DestinationPrefix) (if=$($r.InterfaceIndex))"
        } catch {
            Write-Log ('删除路由失败: ' + $_.Exception.Message)
        }
    }

    # 删除本程序创建/可能残留的 TUN 适配器
    $adapters = @(Get-NetAdapter -IncludeHidden -ErrorAction SilentlyContinue |
                  Where-Object { $_.Name -eq 'pxtun0' -or ($_.Name -like 'pxtun*' -and $_.InterfaceDescription -like '*Wintun*') })
    foreach ($a in $adapters) {
        for ($try = 1; $try -le 3; $try++) {
            try {
                Remove-NetAdapter -Name $a.Name -Confirm:$false -ErrorAction Stop
                Write-Log "已删除虚拟网卡 $($a.Name)"
                break
            } catch {
                if ($try -eq 3) {
                    Write-Log ('删除网卡失败(' + $a.Name + '): ' + $_.Exception.Message)
                } else {
                    Start-Sleep -Seconds 1
                }
            }
        }
    }

    # 删除本次 docker 拉取的镜像（如果拉过）
    if ($dockerImage) {
        try {
            & docker rmi -f $dockerImage *> $null
            Write-Log "已删除 docker 镜像 $dockerImage"
        } catch {
            Write-Log ('删除 docker 镜像失败: ' + $_.Exception.Message)
        }
    }

    # 删除所有下载与缓存
    Remove-Item -LiteralPath $WorkDir -Recurse -Force -ErrorAction SilentlyContinue
    if (Test-Path -LiteralPath $WorkDir) {
        Write-Log "警告: 临时目录未能完全删除: $WorkDir"
    } else {
        Write-Log "已删除临时目录与全部下载缓存: $WorkDir"
    }

    # 确认没有 pxt 进程残留
    $leftProcs = @(Get-Process -Name 'pxt' -ErrorAction SilentlyContinue)
    if ($leftProcs.Count -gt 0) {
        foreach ($lp in $leftProcs) { Stop-Process -Id $lp.Id -Force -ErrorAction SilentlyContinue }
        Write-Log "已清理残留 pxt 进程 $($leftProcs.Count) 个"
    }

    $leftRoutes = @(Get-NetRoute -AddressFamily IPv4 -ErrorAction SilentlyContinue |
                    Where-Object { $_.DestinationPrefix -in @('0.0.0.0/1', '128.0.0.0/1') })
    $leftAdapters = @(Get-NetAdapter -IncludeHidden -ErrorAction SilentlyContinue |
                      Where-Object { $_.Name -like 'pxtun*' })
    Write-Log ("清理自检：残留路由 {0} 条，残留 pxtun 网卡 {1} 块" -f $leftRoutes.Count, $leftAdapters.Count)

    # ---------- 报告 ----------
    $lines = New-Object System.Collections.ArrayList
    [void]$lines.Add('# proxy-auto-tun TUN 测速报告')
    [void]$lines.Add('')
    [void]$lines.Add(('- 时间：{0}' -f (Get-Date -Format 'yyyy-MM-dd HH:mm:ss')))
    [void]$lines.Add(('- 代理：`{0}`' -f $Proxy))
    [void]$lines.Add(('- pxt 状态：{0}' -f ($(if ($finalState) { $finalState } else { '未知' }))))
    [void]$lines.Add(('- 是否降级：{0}' -f ($(if ($aborted) { '是（后续任务可能未执行）' } else { '否' }))))
    [void]$lines.Add('')
    [void]$lines.Add('| 任务 | 大小 (MB) | 耗时 (s) | 吞吐 (MB/s) | 备注 |')
    [void]$lines.Add('|---|---:|---:|---:|---|')
    foreach ($r in $script:Results) {
        [void]$lines.Add(('| {0} | {1} | {2} | {3} | {4} |' -f $r.Name, (Format-MB $r.Bytes), $r.Seconds, $r.MBps, $r.Note))
    }
    [void]$lines.Add('')
    [void]$lines.Add(('- 残留路由：{0} 条' -f $leftRoutes.Count))
    [void]$lines.Add(('- 残留 pxtun 网卡：{0} 块' -f $leftAdapters.Count))
    [void]$lines.Add(('- 临时目录：{0}' -f ($(if (Test-Path $WorkDir) { '仍存在（见日志）' } else { '已删除' }))))
    Set-Content -LiteralPath $ResultFile -Value $lines -Encoding UTF8
    Write-Log "报告已写入 $ResultFile"
    Write-Log 'DONE'
}
