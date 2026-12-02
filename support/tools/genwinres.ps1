#requires -Version 5.1
<#
.SYNOPSIS
    重新生成 pxt.exe 的资源：UAC 清单 + 应用图标。

.DESCRIPTION
    1. support/tools/genicon 重新绘制 ui/iconbase.go 与 app/cmd/app.ico；
    2. rsrc 把 app/cmd/app.manifest（requireAdministrator + PerMonitorV2）和 app/cmd/app.ico
       编成 rsrc_windows_amd64.syso / rsrc_windows_arm64.syso；
    3. Go 链接器会自动把同目录的 .syso 链接进 exe。

    只需要在修改 manifest 或图标后执行；日常编译不用跑。
    该脚本不修改系统设置，也不需要管理员权限。
#>
$ErrorActionPreference = 'Stop'

$repo = Split-Path -Parent (Split-Path -Parent $PSScriptRoot)
Push-Location $repo
try {
    Write-Host '生成 ui/iconbase.go 与 app/cmd/app.ico …'
    & go run support/tools/genicon/main.go -ico app/cmd/app.ico
    if ($LASTEXITCODE -ne 0) { throw 'genicon 失败' }

    $rsrc = Join-Path (go env GOPATH) 'bin\rsrc.exe'
    if (-not (Test-Path $rsrc)) {
        Write-Host '安装 rsrc …'
        & go install github.com/akavel/rsrc@v0.10.2
        if ($LASTEXITCODE -ne 0) { throw 'rsrc 安装失败' }
    }

    foreach ($arch in @('amd64', 'arm64')) {
        $out = "app/cmd/rsrc_windows_$arch.syso"
        Write-Host "生成 $out …"
        & $rsrc -manifest app/cmd/app.manifest -ico app/cmd/app.ico -o $out -arch $arch
        if ($LASTEXITCODE -ne 0) { throw "rsrc $arch 失败" }
    }
    Write-Host '完成。重新 go build 即可让 exe 带上盾牌清单与新图标。'
}
finally {
    Pop-Location
}
