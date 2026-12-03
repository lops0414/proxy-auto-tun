#requires -Version 5.1
<#
.SYNOPSIS
    只读检查 pxt 清理结果：pxtun0、/1 路由、进程与系统代理。

.DESCRIPTION
    不停止 pxt、不改任何设置。先手动执行：
        .\support\scripts\pxt-ctl.ps1 stop
    再运行本脚本，-RequireStopped 时发现残留会返回非零。

.EXAMPLE
    powershell -NoProfile -ExecutionPolicy Bypass -File .\support\scripts\pxt-cleanup-check.ps1 -RequireStopped
#>
[CmdletBinding()]
param(
    [switch]$RequireStopped
)

$ErrorActionPreference = 'Stop'
$failed = $false

$adapter = Get-NetAdapter -IncludeHidden -Name pxtun0 -ErrorAction SilentlyContinue
if ($adapter) {
    Write-Host "FAIL: pxtun0 仍存在 (ifIndex=$($adapter.InterfaceIndex))"
    $failed = $true
} else {
    Write-Host 'OK: pxtun0 不存在'
}

$routes = Get-NetRoute -AddressFamily IPv4 -ErrorAction SilentlyContinue |
    Where-Object { $_.DestinationPrefix -in @('0.0.0.0/1', '128.0.0.0/1') -and $_.InterfaceAlias -eq 'pxtun0' }
if ($routes) {
    Write-Host "FAIL: pxtun0 上仍有 $($routes.Count) 条 /1 路由"
    $failed = $true
} else {
    Write-Host 'OK: 没有 pxtun0 的 /1 路由'
}

$procs = Get-Process pxt -ErrorAction SilentlyContinue
if ($procs) {
    Write-Host "INFO: pxt 仍在运行: $($procs.Id -join ',')"
    if ($RequireStopped) { $failed = $true }
} else {
    Write-Host 'OK: 没有 pxt 进程'
}

$settings = Get-ItemProperty 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings'
Write-Host "INFO: 系统代理只读快照 ProxyEnable=$($settings.ProxyEnable) ProxyServer=$($settings.ProxyServer)"

if ($failed) {
    Write-Host 'cleanup check: FAIL'
    exit 1
}
Write-Host 'cleanup check: OK'
