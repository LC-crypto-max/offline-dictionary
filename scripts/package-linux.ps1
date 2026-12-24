<#
.SYNOPSIS
    在 Windows 开发机上交叉编译 Linux 静态二进制并打包离线发布目录。

.EXAMPLE
    .\scripts\package-linux.ps1
    .\scripts\package-linux.ps1 -Arch arm64 -DictFile ..\offline-dictionary\data\cedict_1_0_ts_utf-8_mdbg.zip
#>
param(
    [ValidateSet("amd64", "arm64")]
    [string]$Arch = "amd64",

    [string]$DictFile = "",

    [string]$OutDir = "dist"
)

$ErrorActionPreference = "Stop"

$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot

try {
    $pkgName = "offline-dictionary-linux-$Arch"
    $stageDir = Join-Path $repoRoot (Join-Path $OutDir $pkgName)
    $binPath = Join-Path $stageDir "offline-dictionary"

    if (Test-Path $stageDir) {
        Remove-Item -Recurse -Force $stageDir
    }
    New-Item -ItemType Directory -Path $stageDir | Out-Null
    New-Item -ItemType Directory -Path (Join-Path $stageDir "deploy") | Out-Null
    New-Item -ItemType Directory -Path (Join-Path $stageDir "data") | Out-Null

    Write-Host "[1/3] 交叉编译 Linux/$Arch 静态二进制..."
    $env:CGO_ENABLED = "0"
    $env:GOOS = "linux"
    $env:GOARCH = $Arch
    go build -trimpath -ldflags="-s -w" -o $binPath .
    if ($LASTEXITCODE -ne 0) {
        throw "go build 失败，退出码 $LASTEXITCODE"
    }

    Write-Host "[2/3] 复制部署配置与文档..."
    Copy-Item "LICENSE" $stageDir
    Copy-Item "README.md" $stageDir
    Copy-Item "deploy\offline-dictionary.service" (Join-Path $stageDir "deploy")

    if ($DictFile -ne "") {
        if (-not (Test-Path $DictFile)) {
            throw "指定的词库文件不存在: $DictFile"
        }
        Copy-Item $DictFile (Join-Path $stageDir "data")
        Write-Host "    已打包词库文件: $(Split-Path -Leaf $DictFile)"
    } else {
        Write-Host "    未指定 -DictFile，发布包内 data/ 为空，请部署时将 cedict_ts.u8 或 .zip 放入 data/。"
    }

    Write-Host "[3/3] 生成归档包..."
    $archivePath = Join-Path $repoRoot (Join-Path $OutDir "$pkgName.tar.gz")
    if (Test-Path $archivePath) {
        Remove-Item -Force $archivePath
    }

    $tarCmd = Get-Command tar -ErrorAction SilentlyContinue
    if ($null -ne $tarCmd) {
        tar -czf $archivePath -C (Join-Path $repoRoot $OutDir) $pkgName
        if ($LASTEXITCODE -ne 0) {
            throw "tar 打包失败，退出码 $LASTEXITCODE"
        }
        Write-Host "打包完成: $archivePath"
    } else {
        $zipArchive = Join-Path $repoRoot (Join-Path $OutDir "$pkgName.zip")
        if (Test-Path $zipArchive) {
            Remove-Item -Force $zipArchive
        }
        Compress-Archive -Path $stageDir -DestinationPath $zipArchive
        Write-Host "打包完成: $zipArchive"
    }
} finally {
    Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
    Remove-Item Env:GOOS -ErrorAction SilentlyContinue
    Remove-Item Env:GOARCH -ErrorAction SilentlyContinue
    Pop-Location
}
