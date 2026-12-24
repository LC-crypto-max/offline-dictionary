<#
.SYNOPSIS
    在 Windows 开发机上交叉编译 Linux 静态二进制，并可选离线编译多源词库为 .odict.gz 后打包发布目录。

.EXAMPLE
    # 使用 CC-CEDICT 编译生成 data/dictionary.odict.gz 并打包 amd64
    .\scripts\package-linux.ps1 -Arch amd64 -DictFile ..\offline-dictionary\data\cedict_1_0_ts_utf-8_mdbg.zip

.EXAMPLE
    # 合并多个词库（自定义 TSV + CC-CEDICT + Kaikki Wiktionary）编译为一个 .odict.gz 并打包
    .\scripts\package-linux.ps1 -Arch amd64 -DictFiles .\10-custom.tsv,..\offline-dictionary\data\cedict_1_0_ts_utf-8_mdbg.zip,.\80-kaikki-zh.jsonl.gz

.EXAMPLE
    # 直接拷贝原始词库文件而不编译为 .odict.gz
    .\scripts\package-linux.ps1 -Arch arm64 -DictFile ..\offline-dictionary\data\cedict_1_0_ts_utf-8_mdbg.zip -NoCompile
#>
param(
    [ValidateSet("amd64", "arm64")]
    [string]$Arch = "amd64",

    [string]$Version = "",

    [string]$DictFile = "",

    [string[]]$DictFiles = @(),

    [string]$DictDir = "",

    [int]$MaxMeanings = 20,

    [switch]$NoCompile,

    [string]$OutDir = "dist"
)

$ErrorActionPreference = "Stop"

$repoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $repoRoot

try {
    if ($Version -eq "") {
        $gitVer = (git describe --tags --always --dirty 2>$null)
        if ($LASTEXITCODE -eq 0 -and $gitVer) {
            $Version = $gitVer.Trim()
        } else {
            $Version = "dev"
        }
    }

    $pkgName = "offline-dictionary-linux-$Arch"
    $stageDir = Join-Path $repoRoot (Join-Path $OutDir $pkgName)
    $binPath = Join-Path $stageDir "offline-dictionary"
    $dataDir = Join-Path $stageDir "data"

    if (Test-Path $stageDir) {
        Remove-Item -Recurse -Force $stageDir
    }
    New-Item -ItemType Directory -Path $stageDir | Out-Null
    New-Item -ItemType Directory -Path (Join-Path $stageDir "deploy") | Out-Null
    New-Item -ItemType Directory -Path $dataDir | Out-Null
    New-Item -ItemType Directory -Path (Join-Path $dataDir "dicts.d") | Out-Null

    Write-Host "[1/4] 交叉编译 Linux/$Arch 静态二进制 (version=$Version)..."
    $env:CGO_ENABLED = "0"
    $env:GOOS = "linux"
    $env:GOARCH = $Arch
    go build -trimpath -ldflags="-s -w -X main.version=$Version" -o $binPath ./cmd/offline-dictionary
    if ($LASTEXITCODE -ne 0) {
        throw "go build 失败，退出码 $LASTEXITCODE"
    }
    Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
    Remove-Item Env:GOOS -ErrorAction SilentlyContinue
    Remove-Item Env:GOARCH -ErrorAction SilentlyContinue

    Write-Host "[2/4] 复制部署配置与文档..."
    Copy-Item "LICENSE" $stageDir
    Copy-Item "README.md" $stageDir
    Copy-Item "deploy\offline-dictionary.service" (Join-Path $stageDir "deploy")

    $allInputs = @()
    if ($DictFile -ne "") {
        $allInputs += $DictFile
    }
    foreach ($f in $DictFiles) {
        if ($f -ne "") {
            $allInputs += $f
        }
    }

    Write-Host "[3/4] 准备离线词库数据..."
    if ($allInputs.Count -gt 0 -or $DictDir -ne "") {
        foreach ($item in $allInputs) {
            if (-not (Test-Path $item)) {
                throw "指定的词库路径不存在: $item"
            }
        }
        if ($DictDir -ne "" -and -not (Test-Path $DictDir)) {
            throw "指定的词库目录不存在: $DictDir"
        }

        if (-not $NoCompile) {
            $outODict = Join-Path $dataDir "dictionary.odict.gz"
            $buildArgs = @("run", "./cmd/offline-dictionary", "build", "-out", $outODict, "-max-meanings", "$MaxMeanings")
            foreach ($item in $allInputs) {
                $buildArgs += @("-in", $item)
            }
            if ($DictDir -ne "") {
                $buildArgs += @("-in-dir", $DictDir)
            }
            Write-Host "    离线编译多源词库 -> data/dictionary.odict.gz ..."
            & go @buildArgs
            if ($LASTEXITCODE -ne 0) {
                throw "离线编译 .odict.gz 失败，退出码 $LASTEXITCODE"
            }
        } else {
            foreach ($item in $allInputs) {
                Copy-Item $item $dataDir
                Write-Host "    已复制原始词库文件: $(Split-Path -Leaf $item)"
            }
            if ($DictDir -ne "") {
                Copy-Item (Join-Path $DictDir "*") (Join-Path $dataDir "dicts.d") -Force
                Write-Host "    已复制词库目录到 data/dicts.d/"
            }
        }
    } else {
        Write-Host "    未指定词库源文件，发布包内 data/ 为空；部署时可放入 dictionary.odict(.gz)、cedict*.zip 或 data/dicts.d/ 多词库。"
    }

    Write-Host "[4/4] 生成归档包..."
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
