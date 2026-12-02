param(
    [Parameter(Position = 0)]
    [ValidateSet('start', 'stop', 'status')]
    [string]$Action = 'status'
)

$task = 'proxy-auto-tun'
$epPath = Join-Path $env:LOCALAPPDATA 'proxy-auto-tun\control.json'

function Get-Endpoint {
    if (-not (Test-Path -LiteralPath $epPath)) { return $null }
    try { return Get-Content -LiteralPath $epPath -Raw | ConvertFrom-Json } catch { return $null }
}

function Send-Control([string]$cmd) {
    $ep = Get-Endpoint
    if (-not $ep) { return $null }
    try {
        $client = New-Object Net.Sockets.TcpClient('127.0.0.1', [int]$ep.port)
        $stream = $client.GetStream()
        $writer = New-Object IO.StreamWriter($stream)
        $writer.AutoFlush = $true
        $writer.WriteLine((@{ token = $ep.token; cmd = $cmd } | ConvertTo-Json -Compress))
        $reader = New-Object IO.StreamReader($stream)
        $reply = $reader.ReadLine()
        $client.Close()
        return $reply
    } catch {
        return $null
    }
}

switch ($Action) {
    'start' {
        $null = schtasks /Run /TN $task
        Start-Sleep -Seconds 3
        $reply = Send-Control 'ping'
        if ($reply) { Write-Output "pxt started: $reply" } else { Write-Output 'task triggered, control endpoint not ready yet' }
    }
    'stop' {
        $reply = Send-Control 'quit'
        if ($reply) { Write-Output "pxt stopping: $reply" } else { Write-Output 'pxt not running or control endpoint unavailable' }
    }
    'status' {
        $reply = Send-Control 'ping'
        if ($reply) { Write-Output "pxt running: $reply" } else { Write-Output 'pxt not running' }
    }
}
