param()
$ErrorActionPreference = 'Continue'
$last = ''
$log = Join-Path $env:LOCALAPPDATA 'proxy-auto-tun\host-proxy.log'
$cfg = Join-Path $PSScriptRoot 'configure-host-proxy.ps1'
while ($true) {
    $p = Get-ItemProperty 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings' -ErrorAction SilentlyContinue
    $raw = $p.ProxyServer
    if ($p.ProxyEnable -eq 1 -and $raw) {
        $ep = $null
        foreach ($part in ($raw -split ';')) {
            $part = $part.Trim()
            if (-not $part) { continue }
            if ($part -match '=') { $part = ($part -split '=', 2)[1] }
            if ($part -match '^(.+):(\d+)$') { $ep = "$($Matches[1]):$($Matches[2])"; break }
        }
        if ($ep -and $ep -ne $last) {
            & powershell.exe -NoProfile -ExecutionPolicy Bypass -File $cfg -Proxy $ep -Quiet
            "$(Get-Date -Format o) provider=$ep" | Out-File $log -Append -Encoding UTF8
            $last = $ep
        }
    }
    Start-Sleep -Seconds 10
}
