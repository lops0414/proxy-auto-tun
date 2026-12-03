#requires -Version 5.1
<#
.SYNOPSIS
    Read-only check of pxt cleanup: pxtun0, /1 routes, process, system proxy.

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
    Write-Host "FAIL: pxtun0 still exists (ifIndex=$($adapter.InterfaceIndex))"
    $failed = $true
} else {
    Write-Host "OK: pxtun0 absent"
}

$routes = Get-NetRoute -AddressFamily IPv4 -ErrorAction SilentlyContinue |
    Where-Object { $_.DestinationPrefix -in @('0.0.0.0/1', '128.0.0.0/1') -and $_.InterfaceAlias -eq 'pxtun0' }
if ($routes) {
    Write-Host "FAIL: pxtun0 still has $($routes.Count) /1 route(s)"
    $failed = $true
} else {
    Write-Host "OK: no /1 routes on pxtun0"
}

$procs = Get-Process pxt -ErrorAction SilentlyContinue
if ($procs) {
    $ids = @($procs | ForEach-Object { $_.Id }) -join ', '
    Write-Host "INFO: pxt still running: $ids"
    if ($RequireStopped) { $failed = $true }
} else {
    Write-Host "OK: no pxt process"
}

$settings = Get-ItemProperty 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings'
Write-Host "INFO: read-only proxy snapshot ProxyEnable=$($settings.ProxyEnable) ProxyServer=$($settings.ProxyServer)"

if ($failed) {
    Write-Host "cleanup check: FAIL"
    exit 1
}
Write-Host "cleanup check: OK"
