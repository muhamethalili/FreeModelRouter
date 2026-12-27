#Requires -Version 5.1
<#
.SYNOPSIS
Qualifies the keyless candidate endpoints: sends an anonymous streaming chat request to each
candidate and records status, Content-Type, Retry-After, time to first token and the reply.

.DESCRIPTION
Informational by default: prints a table and writes a JSON result file. This is the script that
produced the qualification evidence in README.md; run it again whenever you need fresh results.
Your source IP (home, office or CI) decides whether a candidate answers or rate-limits you.
#>
[CmdletBinding()]
param(
    [string]$OutputFile = "",
    [int]$TimeoutMs = 25000,
    [switch]$FailOnError
)

$ErrorActionPreference = "Stop"
$repoRoot = Split-Path -Parent $PSScriptRoot
if ([string]::IsNullOrWhiteSpace($OutputFile)) {
    $stamp = (Get-Date).ToUniversalTime().ToString("yyyyMMdd-HHmmss")
    $OutputFile = Join-Path $repoRoot ("qualification-results-" + $stamp + ".json")
}

$candidates = @(
    @{ provider = "Kilo Gateway"; url = "https://ai-gateway.kilo.ai/api/v1/chat/completions"; model = "nvidia/nemotron-3.5-lightning:free"; expected = "pass" },
    @{ provider = "Kilo Gateway"; url = "https://ai-gateway.kilo.ai/api/v1/chat/completions"; model = "recursive/flint-v1.1:free"; expected = "pass" },
    @{ provider = "OVHcloud AI Endpoints"; url = "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1/chat/completions"; model = "Qwen3.8-27B"; expected = "pass" },
    @{ provider = "OVHcloud AI Endpoints"; url = "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1/chat/completions"; model = "DeepSeek-V4.1-Flash-1017"; expected = "pass" },
    @{ provider = "Pollinations"; url = "https://text.pollinations.ai/v1/chat/completions"; model = "openai-fast"; expected = "pass" },
    @{ provider = "OpenCode Zen"; url = "https://opencode.ai/zen/v1/chat/completions"; model = "deepseek-v4.1-flash-free"; expected = "rate-limited/rejected" },
    @{ provider = "LLM7"; url = "https://api.llm7.io/v1/chat/completions"; model = "Qwen3.8-Flash"; expected = "rejected (API key required)" }
)

function Invoke-Probe {
    param([string]$Url, [string]$Model, [int]$TimeoutMs)
    $client = New-Object System.Net.Http.HttpClient
    $client.Timeout = [TimeSpan]::FromMilliseconds($TimeoutMs)
    try {
        $payload = ConvertTo-Json -InputObject @{
            model    = $Model
            stream   = $true
            messages = @(@{ role = "user"; content = "Reply with the single word: hello" })
            max_tokens = 32
        } -Depth 6 -Compress
        $req = New-Object System.Net.Http.HttpRequestMessage([System.Net.Http.HttpMethod]::Post, $Url)
        $req.Content = New-Object System.Net.Http.StringContent($payload, [System.Text.Encoding]::UTF8, "application/json")
        $req.Headers.TryAddWithoutValidation("Accept", "text/event-stream") | Out-Null
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $resp = $client.SendAsync($req, [System.Net.Http.HttpCompletionOption]::ResponseHeadersRead).GetAwaiter().GetResult()
        $out = [ordered]@{
            status          = [int]$resp.StatusCode
            content_type    = $null
            retry_after     = $null
            rate_limit      = $null
            first_token_ms  = $null
            served_model    = $null
            content         = ""
            error           = $null
            valid_sse       = $false
            streamed        = $false
        }
        if ($resp.Content.Headers.ContentType) { $out.content_type = $resp.Content.Headers.ContentType.ToString() }
        if ($null -ne $resp.Headers.RetryAfter) { $out.retry_after = $resp.Headers.RetryAfter.ToString() }
        if ($resp.Headers.Contains("x-ratelimit-limit-minute")) { $out.rate_limit = ($resp.Headers.GetValues("x-ratelimit-limit-minute") | Select-Object -First 1) }
        $stream = $resp.Content.ReadAsStreamAsync().GetAwaiter().GetResult()
        $reader = New-Object System.IO.StreamReader($stream, [System.Text.Encoding]::UTF8)
        $builder = New-Object System.Text.StringBuilder
        $raw = New-Object System.Text.StringBuilder
        $events = 0
        while (-not $reader.EndOfStream) {
            $line = $reader.ReadLine()
            if ($null -eq $line) { break }
            [void]$raw.AppendLine($line)
            if (-not $line.StartsWith("data:")) { continue }
            $data = $line.Substring(5).Trim()
            if ($data -eq "" -or $data -eq "[DONE]") { continue }
            $obj = $null
            try { $obj = $data | ConvertFrom-Json } catch { continue }
            $events = $events + 1
            if ($obj.error) { $out.error = [string]$obj.error.message; continue }
            if ($obj.model) { $out.served_model = [string]$obj.model }
            $choices = @($obj.choices)
            if ($choices.Count -gt 0) {
                $delta = $choices[0].delta
                if ($delta) {
                    $names = @($delta.PSObject.Properties | ForEach-Object { $_.Name })
                    $piece = $null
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
        $out.valid_sse = ($out.content_type -ne $null) -and ($out.content_type.ToLowerInvariant().Contains("text/event-stream")) -and ($events -gt 0)
        $out.streamed = ($out.first_token_ms -ne $null) -and ($out.content.Length -gt 0)
        if ($out.status -ne 200) {
            $text = $raw.ToString()
            try {
                $parsed = $text | ConvertFrom-Json
                if ($parsed.error -and $parsed.error.message) { $out.error = [string]$parsed.error.message }
            } catch {
                if (-not $out.error) { $out.error = $text.Trim() }
            }
        }
        return $out
    }
    catch {
        return [ordered]@{ status = 0; error = $_.Exception.Message; valid_sse = $false; streamed = $false }
    }
    finally {
        $client.Dispose()
    }
}

$results = New-Object System.Collections.ArrayList
Write-Host ("Qualifying " + $candidates.Count + " candidate endpoints at " + (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ") + " from " + $env:PROCESSOR_ARCHITECTURE + " host " + $env:COMPUTERNAME)
foreach ($c in $candidates) {
    Write-Host ("Probing " + $c.provider + " / " + $c.model + " ...")
    $probe = Invoke-Probe -Url $c.url -Model $c.model -TimeoutMs $TimeoutMs
    $passed = ($probe.status -eq 200) -and ($probe.valid_sse -eq $true) -and ($probe.streamed -eq $true)
    $row = [ordered]@{
        provider        = $c.provider
        url             = $c.url
        model           = $c.model
        expected        = $c.expected
        passed          = $passed
        status          = $probe.status
        content_type    = $probe.content_type
        retry_after     = $probe.retry_after
        rate_limit      = $probe.rate_limit
        first_token_ms  = $probe.first_token_ms
        served_model    = $probe.served_model
        valid_sse       = $probe.valid_sse
        streamed        = $probe.streamed
        content         = $probe.content
        error           = $probe.error
    }
    [void]$results.Add($row)
    $verdict = "FAIL"
    if ($passed) { $verdict = "PASS" }
    $detail = "status=" + $row.status + " sse=" + $row.valid_sse + " streamed=" + $row.streamed + " first_token_ms=" + $row.first_token_ms + " retry_after=" + $row.retry_after + " model=" + $row.served_model
    if ($row.error) { $detail = $detail + " error=" + $row.error }
    if ($passed) {
        Write-Host ("  [" + $verdict + "] " + $c.provider + " " + $c.model + " " + $detail) -ForegroundColor Green
    } else {
        Write-Host ("  [" + $verdict + "] " + $c.provider + " " + $c.model + " " + $detail) -ForegroundColor Yellow
    }
}

$report = [ordered]@{
    timestamp_utc = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
    host          = [ordered]@{ machine = $env:COMPUTERNAME; arch = $env:PROCESSOR_ARCHITECTURE; os = [System.Environment]::OSVersion.VersionString }
    results       = @($results)
}
Set-Content -Path $OutputFile -Value (ConvertTo-Json -InputObject $report -Depth 8) -Encoding UTF8
Write-Host ("Results written to " + $OutputFile)

if ($FailOnError) {
    $bad = @($results | Where-Object { $_.expected -eq "pass" -and (-not $_.passed) })
    if ($bad.Count -gt 0) {
        Write-Host ("RESULT: " + $bad.Count + " expected-pass candidate(s) failed") -ForegroundColor Red
        exit 1
    }
}
exit 0
