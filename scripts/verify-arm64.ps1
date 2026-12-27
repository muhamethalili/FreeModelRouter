#Requires -Version 5.1
<#
.SYNOPSIS
Verifies the Windows ARM64 build on a Windows 11 ARM64 machine.

.DESCRIPTION
Runs the deterministic test suite, checks the artifact (PE/ARM64, no model files), starts the
router, measures startup time and steady-state memory, checks the embedded chat page, status
API and failure path, and optionally performs an informational live smoke test against the
keyless endpoints. Writes verification-report.json next to the repository.
#>
[CmdletBinding()]
param(
    [string]$Exe = "",
    [int]$Port = 8787,
    [switch]$SkipTests,
    [switch]$SkipLive,
    [switch]$AllowNonArm64,
    [string]$ReportPath = ""
)

$ErrorActionPreference = "Stop"
$repoRoot = Split-Path -Parent $PSScriptRoot
if ([string]::IsNullOrWhiteSpace($Exe)) { $Exe = Join-Path $repoRoot "dist\freemodelrouter-windows-arm64.exe" }
if ([string]::IsNullOrWhiteSpace($ReportPath)) { $ReportPath = Join-Path $repoRoot "verification-report.json" }

# Keep this script ASCII-only: build the em dash from its code point so Windows PowerShell 5.1
# decodes this file the same way regardless of BOM.
$emDash = [string][char]0x2014
$fallbackMessage = "Free services are not responding right now $emDash try again later or add your own key in Settings."

$script:checks = New-Object System.Collections.ArrayList
$script:failed = 0

function Add-Check {
    param([string]$Name, [bool]$Passed, [string]$Detail = "")
    [void]$script:checks.Add([ordered]@{ name = $Name; passed = $Passed; detail = $Detail })
    if ($Passed) {
        Write-Host ("[PASS] " + $Name + " " + $Detail) -ForegroundColor Green
    } else {
        $script:failed = $script:failed + 1
        Write-Host ("[FAIL] " + $Name + " " + $Detail) -ForegroundColor Red
    }
}

function Get-ProcessMemoryMb {
    param([int]$ProcessId)
    $p = Get-Process -Id $ProcessId -ErrorAction SilentlyContinue
    if (-not $p) { return $null }
    return [ordered]@{
        working_set_mb    = [math]::Round($p.WorkingSet64 / 1MB, 2)
        private_memory_mb = [math]::Round($p.PrivateMemorySize64 / 1MB, 2)
    }
}

function Wait-ForHealth {
    param([string]$BaseUrl, [int]$TimeoutMs = 15000)
    $sw = [System.Diagnostics.Stopwatch]::StartNew()
    while ($sw.ElapsedMilliseconds -lt $TimeoutMs) {
        try {
            $r = Invoke-WebRequest -Uri ($BaseUrl + "/healthz") -UseBasicParsing -TimeoutSec 2
            if ($r.StatusCode -eq 200) { return [int]$sw.ElapsedMilliseconds }
        } catch { }
        Start-Sleep -Milliseconds 25
    }
    return -1
}

function Invoke-JsonPost {
    param([string]$Url, [string]$Json, [int]$TimeoutMs = 20000)
    $client = New-Object System.Net.Http.HttpClient
    $client.Timeout = [TimeSpan]::FromMilliseconds($TimeoutMs)
    try {
        $req = New-Object System.Net.Http.HttpRequestMessage([System.Net.Http.HttpMethod]::Post, $Url)
        $req.Content = New-Object System.Net.Http.StringContent($Json, [System.Text.Encoding]::UTF8, "application/json")
        $resp = $client.SendAsync($req).GetAwaiter().GetResult()
        $body = $resp.Content.ReadAsStringAsync().GetAwaiter().GetResult()
        return [ordered]@{ status = [int]$resp.StatusCode; body = $body }
    }
    finally {
        $client.Dispose()
    }
}

function Invoke-ChatStream {
    param([string]$BaseUrl, [string]$Prompt, [int]$TimeoutMs = 45000)
    $client = New-Object System.Net.Http.HttpClient
    $client.Timeout = [TimeSpan]::FromMilliseconds($TimeoutMs)
    try {
        $payloadObj = @{ model = "auto"; stream = $true; messages = @(@{ role = "user"; content = $Prompt }) }
        $payload = ConvertTo-Json -InputObject $payloadObj -Depth 6 -Compress
        $req = New-Object System.Net.Http.HttpRequestMessage([System.Net.Http.HttpMethod]::Post, ($BaseUrl + "/v1/chat/completions"))
        $req.Content = New-Object System.Net.Http.StringContent($payload, [System.Text.Encoding]::UTF8, "application/json")
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $resp = $client.SendAsync($req, [System.Net.Http.HttpCompletionOption]::ResponseHeadersRead).GetAwaiter().GetResult()
        $out = [ordered]@{
            status         = [int]$resp.StatusCode
            content        = ""
            events         = 0
            first_token_ms = $null
            provider       = $null
            model          = $null
            retry_after    = $null
            error          = $null
            interrupted    = $false
            raw_body       = $null
        }
        if ($null -ne $resp.Headers.RetryAfter) { $out.retry_after = $resp.Headers.RetryAfter.ToString() }
        if ($resp.Headers.Contains("X-Router-Provider")) { $out.provider = ($resp.Headers.GetValues("X-Router-Provider") | Select-Object -First 1) }
        if ($resp.Headers.Contains("X-Router-Model")) { $out.model = ($resp.Headers.GetValues("X-Router-Model") | Select-Object -First 1) }
        $stream = $resp.Content.ReadAsStreamAsync().GetAwaiter().GetResult()
        $reader = New-Object System.IO.StreamReader($stream, [System.Text.Encoding]::UTF8)
        $builder = New-Object System.Text.StringBuilder
        $all = New-Object System.Text.StringBuilder
        $done = $false
        while (-not $reader.EndOfStream) {
            $line = $reader.ReadLine()
            if ($null -eq $line) { break }
            [void]$all.AppendLine($line)
            if (-not $line.StartsWith("data:")) { continue }
            $data = $line.Substring(5).Trim()
            if ($data -eq "" -or $data -eq "[DONE]") { continue }
            $obj = $null
            try { $obj = $data | ConvertFrom-Json } catch { continue }
            if ($obj.error) {
                $out.error = [string]$obj.error.message
                $out.interrupted = $out.error.ToLowerInvariant().Contains("stream interrupted")
                continue
            }
            $out.events = $out.events + 1
            $choices = @($obj.choices)
            if ($choices.Count -gt 0) {
                $delta = $choices[0].delta
                if ($delta) {
                    $piece = $null
                    $names = @($delta.PSObject.Properties | ForEach-Object { $_.Name })
                    if ($names -contains "content" -and $delta.content) { $piece = [string]$delta.content }
                    elseif ($names -contains "reasoning_content" -and $delta.reasoning_content) { $piece = [string]$delta.reasoning_content }
                    elseif ($names -contains "reasoning" -and $delta.reasoning) { $piece = [string]$delta.reasoning }
                    if ($piece) {
                        if ($null -eq $out.first_token_ms) { $out.first_token_ms = [int]$sw.ElapsedMilliseconds }
                        [void]$builder.Append($piece)
                    }
                }
            }
        }
        $reader.Dispose()
        $stream.Dispose()
        $resp.Dispose()
        $out.content = $builder.ToString()
        if ($out.status -ne 200) {
            $raw = $all.ToString()
            $out.raw_body = $raw
            try {
                $parsed = $raw | ConvertFrom-Json
                if ($parsed.error -and $parsed.error.message) { $out.error = [string]$parsed.error.message }
            } catch { }
        }
        return $out
    }
    finally {
        $client.Dispose()
    }
}

$results = [ordered]@{
    timestamp_utc = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
    host          = [ordered]@{
        os                      = [System.Environment]::OSVersion.VersionString
        processor_architecture  = $env:PROCESSOR_ARCHITECTURE
        processor_architecture2 = $env:PROCESSOR_ARCHITEW6432
        machine                 = $env:COMPUTERNAME
        powershell              = $PSVersionTable.PSVersion.ToString()
    }
    exe            = $Exe
    checks         = @()
    measurements   = [ordered]@{}
    live_smoke     = $null
    failure_path   = $null
}

Write-Host ("Host: " + $results.host.os + " | " + $results.host.processor_architecture + " | " + $env:COMPUTERNAME)

$isArm64 = ($env:PROCESSOR_ARCHITECTURE -eq "ARM64") -or ($env:PROCESSOR_ARCHITEW6432 -eq "ARM64")
if (-not $isArm64) {
    if ($AllowNonArm64) {
        Write-Host "WARNING: not a Windows ARM64 host; ARM64 binary execution may fail on x64." -ForegroundColor Yellow
    } else {
        throw ("This is not a Windows ARM64 host (PROCESSOR_ARCHITECTURE=" + $env:PROCESSOR_ARCHITECTURE + "). Run on the Windows 11 ARM64 laptop or pass -AllowNonArm64.")
    }
}

# --- 1. Artifact checks -----------------------------------------------------
if (-not (Test-Path -LiteralPath $Exe)) {
    throw ("Artifact not found: " + $Exe + ". Run scripts/build-arm64.ps1 first.")
}
$bytes = [System.IO.File]::ReadAllBytes($Exe)
$peMachine = 0
if ($bytes.Length -ge 0x40 -and $bytes[0] -eq 0x4D -and $bytes[1] -eq 0x5A) {
    $peOffset = [System.BitConverter]::ToInt32($bytes, 0x3C)
    if ($peOffset + 6 -lt $bytes.Length -and $bytes[$peOffset] -eq 0x50 -and $bytes[$peOffset + 1] -eq 0x45) {
        $peMachine = [System.BitConverter]::ToUInt16($bytes, $peOffset + 4)
    }
}
Add-Check "artifact_is_pe_arm64" ($peMachine -eq 0xAA64) ("machine=0x{0:X4}" -f $peMachine)
$exeSizeMb = [math]::Round($bytes.Length / 1MB, 2)
$results.measurements["artifact_size_mb"] = $exeSizeMb
Add-Check "artifact_has_no_bundled_weights" ($exeSizeMb -lt 30) ("size={0} MB (expected well under 30 MB; no model weights)" -f $exeSizeMb)

$modelExts = @(".gguf", ".safetensors", ".onnx", ".pt", ".pth", ".ckpt", ".bin", ".tflite", ".h5", ".pb", ".mlmodel")
$artifactDir = Split-Path -Parent $Exe
$modelFiles = @(Get-ChildItem -Path $artifactDir -Recurse -File | Where-Object { $modelExts -contains $_.Extension.ToLowerInvariant() })
Add-Check "no_model_files_next_to_exe" ($modelFiles.Count -eq 0) ("found=" + $modelFiles.Count)

# --- 2. Deterministic tests -------------------------------------------------
if (-not $SkipTests) {
    $go = Get-Command go -ErrorAction SilentlyContinue
    if (-not $go) {
        Add-Check "go_test" $false "Go toolchain not found on PATH; cannot run the deterministic suite"
    } else {
        Push-Location $repoRoot
        try {
            & go vet ./...
            Add-Check "go_vet" ($LASTEXITCODE -eq 0) ("exit=" + $LASTEXITCODE)
            & go test ./... -count=1
            Add-Check "go_test" ($LASTEXITCODE -eq 0) ("exit=" + $LASTEXITCODE)
        }
        finally {
            Pop-Location
        }
    }
}

# --- 3. Start the router and measure startup / memory ------------------------
$tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ("fmr-verify-" + [guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Force -Path $tempRoot | Out-Null
$baseUrl = "http://127.0.0.1:$Port"
$primaryProc = $null
$deadProc = $null
try {
    $settingsPath = Join-Path $tempRoot "settings.json"
    $outLog = Join-Path $tempRoot "router-stdout.log"
    $errLog = Join-Path $tempRoot "router-stderr.log"
    $primaryArgs = @("-addr", "127.0.0.1:$Port", "-settings", ('"' + $settingsPath + '"'))
    $primaryProc = Start-Process -FilePath $Exe -ArgumentList $primaryArgs -PassThru -WindowStyle Hidden -RedirectStandardOutput $outLog -RedirectStandardError $errLog

    $startupMs = Wait-ForHealth -BaseUrl $baseUrl -TimeoutMs 15000
    $results.measurements["startup_ms"] = $startupMs
    Add-Check "startup_healthz" ($startupMs -ge 0) ("startup_ms=" + $startupMs)

    if ($startupMs -ge 0) {
        # Steady-state memory after the server has settled.
        Start-Sleep -Seconds 3
        $mem = Get-ProcessMemoryMb -ProcessId $primaryProc.Id
        $results.measurements["steady_state_memory"] = $mem
        Add-Check "steady_state_memory" ($null -ne $mem -and $mem.working_set_mb -lt 256) ("working_set_mb=" + $mem.working_set_mb + " private_mb=" + $mem.private_memory_mb)

        # Embedded chat page.
        $ui = Invoke-WebRequest -Uri ($baseUrl + "/") -UseBasicParsing -TimeoutSec 5
        $uiText = [string]$ui.Content
        $uiOk = ($ui.StatusCode -eq 200) -and $uiText.Contains("Free Model Router") -and $uiText.Contains("/v1/chat/completions") -and $uiText.Contains("/api/status")
        Add-Check "embedded_chat_ui" $uiOk ("bytes=" + $uiText.Length + " (served from the binary, no external assets)")

        # Status API.
        $statusResp = Invoke-WebRequest -Uri ($baseUrl + "/api/status") -UseBasicParsing -TimeoutSec 5
        $status = $statusResp.Content | ConvertFrom-Json
        $endpointCount = @($status.endpoints).Count
        $statusOk = ($statusResp.StatusCode -eq 200) -and ($endpointCount -ge 3) -and ($status.fallback_message -eq $fallbackMessage)
        Add-Check "status_api" $statusOk ("endpoints=" + $endpointCount + " healthy=" + $status.healthy_endpoints)
        $results.measurements["endpoint_ids"] = @($status.endpoints | ForEach-Object { $_.id })

        # Models API.
        $modelsResp = Invoke-WebRequest -Uri ($baseUrl + "/v1/models") -UseBasicParsing -TimeoutSec 5
        $modelsOk = ($modelsResp.StatusCode -eq 200) -and ([string]$modelsResp.Content).Contains('"auto"')
        Add-Check "models_api" $modelsOk ("status=" + $modelsResp.StatusCode)

        # --- 4. Failure path with unreachable endpoints ---------------------
        $deadPort = $Port + 1
        $deadJson = @'
[
  {
    "id": "dead-local",
    "provider": "offline-test",
    "base_url": "http://127.0.0.1:1/v1",
    "model_id": "offline/model",
    "auth": "none",
    "priority": 1,
    "verified_at": "2026-12-27T00:00:00Z"
  }
]
'@
        $deadFile = Join-Path $tempRoot "dead-endpoints.json"
        # Write UTF-8 without a BOM: Windows PowerShell 5.1's Set-Content -Encoding UTF8 adds one,
        # and Go's json.Unmarshal rejects a leading BOM.
        [System.IO.File]::WriteAllText($deadFile, $deadJson, (New-Object System.Text.UTF8Encoding($false)))
        $deadSettings = Join-Path $tempRoot "dead-settings.json"
        $deadLog = Join-Path $tempRoot "dead-stderr.log"
        $deadArgs = @("-addr", "127.0.0.1:$deadPort", "-settings", ('"' + $deadSettings + '"'), "-endpoints", ('"' + $deadFile + '"'))
        $deadProc = Start-Process -FilePath $Exe -ArgumentList $deadArgs -PassThru -WindowStyle Hidden -RedirectStandardOutput (Join-Path $tempRoot "dead-stdout.log") -RedirectStandardError $deadLog
        $deadBase = "http://127.0.0.1:$deadPort"
        $deadStartup = Wait-ForHealth -BaseUrl $deadBase -TimeoutMs 15000
        if ($deadStartup -ge 0) {
            $chatBody = ConvertTo-Json -InputObject @{ model = "auto"; stream = $true; messages = @(@{ role = "user"; content = "hello" }) } -Depth 6 -Compress
            $swFail = [System.Diagnostics.Stopwatch]::StartNew()
            $fr = Invoke-JsonPost -Url ($deadBase + "/v1/chat/completions") -Json $chatBody -TimeoutMs 20000
            $failMs = [int]$swFail.ElapsedMilliseconds
            $failMsg = $null
            try { $failMsg = [string](($fr.body | ConvertFrom-Json).error.message) } catch { }
            $results.failure_path = [ordered]@{ status = $fr.status; message = $failMsg; elapsed_ms = $failMs }
            Add-Check "failure_path_fallback_message" (($fr.status -eq 503) -and ($failMsg -eq $fallbackMessage) -and ($failMs -lt 8000)) ("status=" + $fr.status + " elapsed_ms=" + $failMs + " message_matches=" + ($failMsg -eq $fallbackMessage))
            $after = Wait-ForHealth -BaseUrl $baseUrl -TimeoutMs 3000
            Add-Check "service_responsive_after_failure" ($after -ge 0) ("primary_healthz_ms=" + $after)
        } else {
            Add-Check "failure_path_fallback_message" $false "second instance with offline endpoints did not start"
        }

        # --- 5. Live smoke test (informational; never release-blocking) -----
        if (-not $SkipLive) {
            Write-Host "Running informational live smoke test ('hello')..."
            $live = Invoke-ChatStream -BaseUrl $baseUrl -Prompt "Reply with the single word: hello" -TimeoutMs 45000
            $results.live_smoke = $live
            if ($live.status -eq 200 -and $live.content) {
                Write-Host ("[INFO] live smoke: status=200 provider=" + $live.provider + " model=" + $live.model + " first_token_ms=" + $live.first_token_ms + " content=" + $live.content.Trim()) -ForegroundColor Green
            } elseif ($live.status -eq 503) {
                Write-Host ("[INFO] live smoke: 503 from this IP (" + $live.error + "); informational only, not release-blocking.") -ForegroundColor Yellow
            } else {
                Write-Host ("[INFO] live smoke: status=" + $live.status + " error=" + $live.error + " (informational only).") -ForegroundColor Yellow
            }
            # A streamed reply also exercises the SSE path end to end when it succeeds.
            Add-Check "live_smoke_informational" $true ("status=" + $live.status + " content_len=" + ([string]$live.content).Length)

            $mem2 = Get-ProcessMemoryMb -ProcessId $primaryProc.Id
            $results.measurements["steady_state_memory_after_requests"] = $mem2
            $failures2 = @($status.endpoints | Where-Object { $_.disabled })
            if ($failures2.Count -gt 0) {
                Write-Host ("[INFO] endpoints disabled by 401/403/404 during live smoke: " + (($failures2 | ForEach-Object { $_.id }) -join ", ")) -ForegroundColor Yellow
            }
        }
    }
}
finally {
    if ($null -ne $deadProc) { Stop-Process -Id $deadProc.Id -Force -ErrorAction SilentlyContinue }
    if ($null -ne $primaryProc) { Stop-Process -Id $primaryProc.Id -Force -ErrorAction SilentlyContinue }
}

$results.checks = @($script:checks)
$results.passed = ($script:failed -eq 0)
$json = ConvertTo-Json -InputObject $results -Depth 8
Set-Content -Path $ReportPath -Value $json -Encoding UTF8

Write-Host ""
Write-Host ("Startup time           : " + $results.measurements["startup_ms"] + " ms")
if ($results.measurements.Contains("steady_state_memory") -and $results.measurements["steady_state_memory"]) {
    Write-Host ("Steady-state memory    : " + $results.measurements["steady_state_memory"].working_set_mb + " MB working set, " + $results.measurements["steady_state_memory"].private_memory_mb + " MB private")
}
Write-Host ("Report written to      : " + $ReportPath)

if ($script:failed -gt 0) {
    Write-Host ("RESULT: FAILED (" + $script:failed + " check(s) failed)") -ForegroundColor Red
    exit 1
}
Write-Host "RESULT: PASSED" -ForegroundColor Green
exit 0
