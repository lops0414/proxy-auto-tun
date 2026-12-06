param(
    [string]$Proxy,
    [switch]$Quiet
)

$ErrorActionPreference = 'Continue'

function Get-ProviderEndpoint {
    if ($Proxy) { return $Proxy }
    $p = Get-ItemProperty 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings' -ErrorAction SilentlyContinue
    if ($p.ProxyEnable -ne 1 -or -not $p.ProxyServer) { return $null }
    foreach ($part in ($p.ProxyServer -split ';')) {
        $part = $part.Trim()
        if (-not $part) { continue }
        if ($part -match '=') { $part = ($part -split '=', 2)[1] }
        if ($part -match '^(.+):(\d+)$') { return "$($Matches[1]):$($Matches[2])" }
    }
    return $null
}

function Apply([string]$endpoint) {
    $http = "http://$endpoint"
    $socks = "socks5h://$endpoint"
    git config --global http.proxy $http
    git config --global https.proxy $http
    python -m pip config set global.proxy $http 2>$null | Out-Null
    & npm.cmd config set proxy $http 2>$null | Out-Null
    & npm.cmd config set https-proxy $http 2>$null | Out-Null
    [Environment]::SetEnvironmentVariable('HTTP_PROXY', $http, 'User')
    [Environment]::SetEnvironmentVariable('HTTPS_PROXY', $http, 'User')
    [Environment]::SetEnvironmentVariable('ALL_PROXY', $socks, 'User')
    if (-not $Quiet) { Write-Host "host proxy -> $http" }
}

$endpoint = Get-ProviderEndpoint
if (-not $endpoint) { Write-Host 'provider endpoint not found (ProxyEnable/ProxyServer or -Proxy)'; exit 1 }
if (-not (Get-NetTCPConnection -LocalPort ([int]($endpoint -split ':')[-1]) -State Listen -ErrorAction SilentlyContinue)) {
    Write-Host "WARN: $endpoint not listening; configuring anyway"
}
Apply $endpoint
