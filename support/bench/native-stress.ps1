#requires -Version 5.1
<#
.SYNOPSIS
    native TUN 并发 HTTPS 冒烟测试（只读，不改系统代理/上游设置）。

.DESCRIPTION
    只验证 pxt 的 TUN 数据面：
      - example.com 期望 200；
      - opencode.ai/inference/go 期望 404（链路可达，不是白名单判断）；
      - 检查 pxt 日志中是否有 TUN/TCP 失败。

    不启动 UAC，不修改注册表，不写上游配置。
#>
[CmdletBinding()]
param(
    [int]$ExampleCount = 40,
    [int]$OpencodeCount = 20,
    [int]$TimeoutSec = 15
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

function Invoke-Code([string]$Url) {
    curl.exe -4 -s -o NUL --max-time $TimeoutSec -w "%{http_code}" $Url
}

Write-Host "example.com x$ExampleCount ..."
$jobs = 1..$ExampleCount | ForEach-Object {
    Start-Job -ScriptBlock { param($u,$t) curl.exe -4 -s -o NUL --max-time $t -w "%{http_code}" $u } -ArgumentList 'https://example.com/', $TimeoutSec
}
$codes = $jobs | Wait-Job | Receive-Job
$jobs | Remove-Job -Force
$ok = ($codes | Where-Object { $_ -eq '200' }).Count
Write-Host "example: $ok/$ExampleCount 200"
if ($ok -ne $ExampleCount) { exit 1 }

Write-Host "opencode.ai/inference/go x$OpencodeCount ..."
$jobs = 1..$OpencodeCount | ForEach-Object {
    Start-Job -ScriptBlock { param($u,$t) curl.exe -4 -s -o NUL --max-time $t -w "%{http_code}" $u } -ArgumentList 'https://opencode.ai/inference/go', $TimeoutSec
}
$codes = $jobs | Wait-Job | Receive-Job
$jobs | Remove-Job -Force
$ok = ($codes | Where-Object { $_ -eq '404' }).Count
Write-Host "opencode: $ok/$OpencodeCount 404"
if ($ok -ne $OpencodeCount) { exit 1 }

$log = Join-Path $env:LOCALAPPDATA 'proxy-auto-tun\tray.log'
if (Test-Path $log) {
    $bad = Select-String -Path $log -Pattern 'tcp .*失败|panic|Only one usage' | Select-Object -Last 5
    if ($bad) {
        Write-Host '日志异常:'
        $bad | ForEach-Object { $_.Line }
        exit 1
    }
}
Write-Host 'native stress: OK'
