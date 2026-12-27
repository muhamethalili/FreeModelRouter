#Requires -Version 5.1
<#
.SYNOPSIS
Builds the native Windows on ARM64 executable (GOOS=windows, GOARCH=arm64, CGO disabled).

.DESCRIPTION
Produces dist\freemodelrouter-windows-arm64.exe with the Go toolchain, then checks that the
artifact is a PE/ARM64 image and that no local model files are shipped next to it.
#>
[CmdletBinding()]
param(
    [string]$OutputDir = "",
    [string]$Version = "dev"
)

$ErrorActionPreference = "Stop"

if ([string]::IsNullOrWhiteSpace($OutputDir)) {
    $OutputDir = Join-Path (Split-Path -Parent $PSScriptRoot) "dist"
}
$repoRoot = Split-Path -Parent $PSScriptRoot

Push-Location $repoRoot
try {
    $go = Get-Command go -ErrorAction SilentlyContinue
    if (-not $go) {
        throw "Go toolchain not found on PATH. Install Go 1.27+ (windows-arm64 zip from https://go.dev/dl/) and re-run."
    }
    Write-Host ("Go toolchain: " + (& go version))

    $env:CGO_ENABLED = "0"
    $env:GOOS = "windows"
    $env:GOARCH = "arm64"

    New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null
    $exePath = Join-Path $OutputDir "freemodelrouter-windows-arm64.exe"
    $ldflags = "-s -w -X main.version=$Version"

    Write-Host ("Building " + $exePath + " (GOOS=windows GOARCH=arm64 CGO_ENABLED=0)...")
    & go build -trimpath -ldflags $ldflags -o $exePath .
    if ($LASTEXITCODE -ne 0) {
        throw ("go build failed with exit code " + $LASTEXITCODE)
    }

    # Confirm the artifact is a PE/ARM64 image (machine 0xAA64).
    $bytes = [System.IO.File]::ReadAllBytes($exePath)
    if ($bytes.Length -lt 0x40 -or $bytes[0] -ne 0x4D -or $bytes[1] -ne 0x5A) {
        throw "Artifact is not a PE file (missing MZ header)."
    }
    $peOffset = [System.BitConverter]::ToInt32($bytes, 0x3C)
    if ($bytes[$peOffset] -ne 0x50 -or $bytes[$peOffset + 1] -ne 0x45) {
        throw "Artifact is not a PE file (missing PE signature)."
    }
    $machine = [System.BitConverter]::ToUInt16($bytes, $peOffset + 4)
    if ($machine -ne 0xAA64) {
        throw ("Artifact machine type is 0x{0:X4}, expected 0xAA64 (ARM64)." -f $machine)
    }

    # The artifact folder must not contain bundled model weights.
    $modelExts = @(".gguf", ".safetensors", ".onnx", ".pt", ".pth", ".ckpt", ".bin", ".tflite", ".h5", ".pb", ".mlmodel")
    $modelFiles = @(Get-ChildItem -Path $OutputDir -Recurse -File | Where-Object { $modelExts -contains $_.Extension.ToLowerInvariant() })
    if ($modelFiles.Count -gt 0) {
        throw ("Model files found in the artifact folder: " + (($modelFiles | ForEach-Object { $_.Name }) -join ", "))
    }

    $hash = (Get-FileHash -Path $exePath -Algorithm SHA256).Hash
    $sizeKb = [math]::Round((Get-Item $exePath).Length / 1KB, 1)
    Write-Host ("Built " + $exePath)
    Write-Host ("  PE machine : 0x{0:X4} (ARM64)" -f $machine)
    Write-Host ("  Size       : {0} KB" -f $sizeKb)
    Write-Host ("  SHA256     : " + $hash)
    Write-Host "  Embedded web UI: single HTML page, no model files, no runtime model download."
}
finally {
    Pop-Location
}
