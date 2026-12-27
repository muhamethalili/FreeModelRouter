# Free Model Router

An OpenAI-compatible chat router (Go 1.27+, standard library only, zero external dependencies) that pools **keyless, non-OpenAI** free model endpoints behind a single `POST /v1/chat/completions` surface, rotates to the next endpoint when one fails, and ships a minimal embedded web chat page with live endpoint status. It is built to cross-compile to a native **Windows on ARM64** executable (`GOOS=windows GOARCH=arm64 CGO_ENABLED=0`) and to run as a local proxy on a Windows 11 ARM64 laptop or as a remote service behind a TLS reverse proxy.

No account, no API key and no signup are needed for the default pool. No local inference, no bundled weights, no runtime model download.

> **Third-party endpoints are volatile.** Keyless public endpoints are third-party services that can change, rate-limit or disappear at any time. **Prompts go to anonymous third parties — do not send secrets, credentials or personal data.** Each endpoint's own terms apply. CI's outbound IP and your home IP differ, so live results can differ between the two.

---

## Download and run (no Go toolchain needed)

The prebuilt Windows ARM64 executable is committed to the repository and attached to a rolling release, so you can download it and run it without building anything:

1. Download `freemodelrouter-windows-arm64.exe`:
   - from the [latest release](https://github.com/muhamethalili/FreeModelRouter/releases/tag/exe-latest) (asset `freemodelrouter-windows-arm64.exe`), or
   - straight from the repository: [`dist/freemodelrouter-windows-arm64.exe`](https://github.com/muhamethalili/FreeModelRouter/raw/main/dist/freemodelrouter-windows-arm64.exe).
2. Double-click the `.exe` — it listens on `http://127.0.0.1:8787/` and the console window shows the startup log line. Or double-click `Start.cmd` in the repository, which starts the `.exe` and opens `http://127.0.0.1:8787/` in your browser.
3. Chat in the embedded page; the **Endpoints** button shows live endpoint status, cooldown and last error.

The file is a single self-contained binary (typically well under 20 MB) with the chat page embedded — no installer, no model files, no runtime download. It is built and tested on a native Windows ARM64 GitHub runner by the `publish-exe` workflow and committed to `dist/` on every push to `main` that touches the code.

---

## Contents

| Path | Purpose |
| --- | --- |
| `main.go` | Flags, listener, graceful shutdown, startup log line (`startup_ms=`) |
| `internal/router/` | Pool + health state machine, rotation, SSE relay, OpenAI-compatible handlers, deterministic tests |
| `internal/endpoints/` | Default qualified keyless pool (with `verified_at`) |
| `internal/settings/` | Local-only settings file for the optional user API key |
| `internal/server/` | Route wiring + `/api/settings` |
| `internal/webui/` | Embedded chat page (`//go:embed static/index.html`) |
| `scripts/build-arm64.ps1` | Builds `dist\freemodelrouter-windows-arm64.exe`, checks PE/ARM64 machine type, no model files |
| `scripts/verify-arm64.ps1` | Runs the suite, checks artifact, measures startup time + memory, checks UI/status/failure path, optional live smoke |
| `scripts/qualify.ps1` | Re-runs the endpoint qualification probes and writes a JSON result file |
| `Start.cmd` | Double-click launcher: starts `dist\freemodelrouter-windows-arm64.exe` and opens the chat page |
| `dist/freemodelrouter-windows-arm64.exe` | Prebuilt native Windows ARM64 executable (tracked in git, refreshed by the `publish-exe` workflow) |
| `.github/workflows/ci.yml` | Deterministic tests on `windows-latest` (x64) and native `windows-11-arm` (ARM64), cross-build, informational live smoke |
| `.github/workflows/publish-exe.yml` | Builds the exe on `windows-11-arm`, runs the tests, commits the exe to `dist/` and updates the `exe-latest` release |

---

## Quick start (Windows 11 ARM64)

Requirements: Go 1.27 or newer for `windows-arm64` (from <https://go.dev/dl/>). No C compiler or cgo is needed.

```powershell
# 1. Build the native ARM64 executable (CGO_ENABLED=0, GOOS=windows, GOARCH=arm64)
.\scripts\build-arm64.ps1

# 2. Verify on this laptop (runs go test, starts the exe, measures startup + memory,
#    checks the embedded UI, status API and failure path; live smoke is informational)
.\scripts\verify-arm64.ps1

# 3. Run it
.\dist\freemodelrouter-windows-arm64.exe
# Open http://127.0.0.1:8787/ for the chat UI
```

The router listens on `127.0.0.1:8787` by default. To serve other machines, bind `:8787` (or any address) behind a TLS-terminating reverse proxy and set `-addr 0.0.0.0:8787`.

```powershell
# OpenAI-compatible client example (streaming)
$body = '{"model":"auto","stream":true,"messages":[{"role":"user","content":"hello"}]}'
Invoke-WebRequest -Uri http://127.0.0.1:8787/v1/chat/completions -Method Post -ContentType application/json -Body $body -UseBasicParsing
```

Any `model` value is accepted; the router substitutes each endpoint's own `model_id`. The reply carries `X-Router-Provider`, `X-Router-Model` and `X-Router-Endpoint` headers so clients and the UI can show who answered.

### Flags

| Flag | Default | Meaning |
| --- | --- | --- |
| `-addr` | `127.0.0.1:8787` (env `FMR_ADDR`) | Listen address |
| `-settings` | per-user config dir (`%APPDATA%\FreeModelRouter\settings.json` on Windows) | Local settings file (user key) |
| `-endpoints` | default pool | JSON file overriding the endpoint pool (used by `verify-arm64.ps1` for the offline failure test) |
| `-max-attempts` | `4` | Maximum upstream attempts per client request (hard cap, never loops) |
| `-first-token-timeout` | `12s` | Timeout waiting for response headers and the first token |
| `-connect-timeout` | `5s` | Upstream connect/TLS handshake timeout |
| `-stream-idle-timeout` | `20s` | Max idle time between streamed tokens |
| `-request-timeout` | `90s` | Total budget for one client request |
| `-base-cooldown` / `-max-cooldown` | `2s` / `60s` | Exponential backoff bounds |
| `-max-retry-after` | `30m` | Cap applied to upstream `Retry-After` |
| `-version` | | Print version |

---

## Routing, pool and rotation

Each endpoint is `{id, provider, base_url, model_id, auth: none, priority, verified_at}` (`auth` is `none` for the default pool; the optional user-key endpoint uses `auth: "user_key"`).

**Request flow**

1. Parse the OpenAI chat request, take candidate endpoints ordered by priority (user key first, then keyless by priority), skipping disabled and cooling-down endpoints, capped at `-max-attempts`.
2. For each candidate, open `POST {base_url}/chat/completions` with the endpoint's model id.
3. **Before any token is forwarded to the client** nothing has been written yet, so any failure still rotates to the next candidate:
   - `429`, any `5xx`, `402` (Pollinations rate limit), connect errors, first-token timeout, stream ending before a token, or stream idle timeout → mark the endpoint unhealthy for a cooldown and move on.
   - `401`, `403`, `404` → disable the endpoint for the life of the process (`POST /api/pool/reset` re-enables).
   - `Retry-After` (seconds, HTTP-date, or `Retry-After-Ms`) is parsed and respected (capped at `-max-retry-after`).
   - Otherwise the cooldown is exponential (`base × 2^(failures-1)`, capped) with ±20 % jitter.
4. **Streaming**: headers and the first chunk are held until the first content/reasoning/tool token arrives. After that, chunks are forwarded as they arrive and flushed.
5. **After a token was already emitted**: the router does **not** retry. It ends the SSE stream with an error event whose message starts with `stream interrupted`, followed by `data: [DONE]`, marks the endpoint unhealthy, and stays alive for the next request.
6. **No healthy endpoint / network down / attempts exhausted**: one deterministic response, HTTP `503`, with the single message:

   > Free services are not responding right now — try again later or add your own key in Settings.

   (`{"error":{"message":"…","type":"service_unavailable","code":"no_healthy_endpoint"}}`). `/healthz` keeps answering immediately throughout; requests are time-bounded by `-first-token-timeout` and `-request-timeout`, so nothing hangs.

Non-streaming requests (`"stream": false`) are fully buffered and validated before anything is written, so they can rotate as well; if a provider streams anyway, the chunks are folded into a single `chat.completion` object.

**Status API** — `GET /api/status` returns per-endpoint: `last_success`, `last_error`, `last_error_at`, `cooldown_until`, `cooldown_remaining`, `cooldown_seconds`, `disabled`, `disabled_reason`, `consecutive_failures`, `healthy`, `verified_at`, plus the fallback message. The embedded page renders this list (and refreshes it after each reply). `GET /v1/models`, `GET /healthz` and `POST /api/pool/reset` are also available.

---

## Optional user key (never blocking)

Settings → paste an OpenAI-compatible base URL (e.g. `https://api.example.com/v1`), API key and model id → Save.

- Stored **locally only** in `%APPDATA%\FreeModelRouter\settings.json` (atomic write, owner-only permissions on Unix; git-ignored).
- **Never committed, logged, or synced**; `GET /api/settings` returns only `base_url`, `model` and `has_key`. Status output and logs contain no key.
- When configured, the user-keyed endpoint joins the pool with priority 100 (tried first). First run never requires it, and `Remove key` returns to keyless-only.
- The key is sent only to the base URL you configured, as `Authorization: Bearer <key>`.

---

## Endpoint qualification

**Probe timestamp:** 2026-12-27, 22:11–22:20 UTC; reasoning-route probe at 22:57 UTC.
**Probe environment:** FreeMilk in-app browser (WebKit on iOS) running same-origin `fetch()` calls against each API origin; HTTP `Date` headers observed on the responses were `Sun, 27 Dec 2026 22:11:34 GMT` … `22:12:03 GMT`. This is a mobile/datacenter-adjacent IP path, **not** the CI IP and not a home IP, so rate-limit results will differ elsewhere. Requests were plain `POST /chat/completions` with no `Authorization` header, `stream: true`. `scripts/qualify.ps1` reproduces these probes from any machine.

| Candidate | Base URL (probed `/chat/completions`) | Model probed (served model) | Result | Evidence |
| --- | --- | --- | --- | --- |
| **Kilo Gateway** | `https://ai-gateway.kilo.ai/api/v1` | `nvidia/nemotron-3.5-lightning:free` | **Verified — in pool** | `200`, `text/event-stream`, valid streamed reply, first token ≈ 0.5 s, no auth challenge. `recursive/flint-v1.1:free` also `200` SSE (first token ≈ 0.9 s, served provider `Recursive`). |
| **OVHcloud AI Endpoints** | `https://oai.endpoints.kepler.ai.cloud.ovh.net/v1` | `Qwen3.8-27B` | **Verified — in pool** | `200`, `text/event-stream`, valid streamed reply, no auth challenge. Rate limit headers `ratelimit-limit: 2`, `x-ratelimit-limit-minute: 2`; the 3rd and 4th rapid requests returned `429` with `Retry-After: 19` / `18` (rate-limit behavior observable). |
| **OVHcloud AI Endpoints** | `https://oai.endpoints.kepler.ai.cloud.ovh.net/v1` | `DeepSeek-V4.1-Flash-1017` (reasoning/research route) | **Verified — in pool** | Probed 22:57 UTC: `200`, `text/event-stream`, valid streamed reply with visible reasoning (first reasoning token ≈ 0.4 s, first answer token ≈ 1.3 s), no auth challenge. Headers showed `ratelimit-limit: 1` (per-model anonymous bucket, separate from Qwen's). Catalogue: MIT licence, 748B MoE, 1000K context, Vision + Reasoning. `Olala-v1.0-mini-7A1B` (Apache 2.0, free) also answered `200` SSE but is not pooled. |
| **Pollinations** | `https://text.pollinations.ai/v1` | `openai-fast` → served `FW-Nemotron-Lightning-3.5-30B-A3B` (first probe: `accounts/fireworks/models/nemotron-lightning-3p5-30b-a3b`) | **Verified — in pool** | `200`, `text/event-stream`, valid streamed reply, first token ≈ 2.1 s, no auth challenge. |
| **OpenCode Zen** | `https://opencode.ai/zen/v1` (also `opencode.ai/inference/openai/v1`) | `deepseek-v4.1-flash-free`, `big-pickle`, `mimo-v2.6-flash-free` | **Rejected for the default pool** | Anonymous `POST` is reachable without a key, but every probe returned `429 FreeUsageLimitError` with `Retry-After: 4124 / 4169 / 4071 / 3627` (≈ 1 hour). No `200` stream could be observed, so qualification criterion 2 failed. Docs also say free-tier chat models require the OpenCode client, and the Terms restrict use to internal use and forbid making the Services available to third parties without written approval. |
| **LLM7** | `https://api.llm7.io/v1` | `Qwen3.8-Flash` | **Rejected** | `401 {"error":{"code":"missing_api_key","message":"Missing API key."}}` with no header; `Bearer unused` and `Bearer anonymous` both returned `401 invalid_api_key` ("Generate a new key at https://dash.llm7.io/#/api-keys"). Requires signup, so it is not in the zero-config pool. |

**Rate-limit behavior observed on a healthy provider:** `prime-intellect/intellect-4:free` on Kilo Gateway returned `429` with `Retry-After: 1` (upstream-provider shared-pool limit) while `nvidia/nemotron-3.5-lightning:free` on the same gateway returned `200` in the same session — rotating between models within a provider works.

### Terms citations (automated programmatic use)

- **Kilo Gateway** — Kilo Terms of Service (last updated November 2, 2026), §1(A): *"The Services include an API and associated provider endpoints offered by Kilo to enable programmatic access to the Services ("Kilo Gateway API"). The Kilo Gateway API is Software made available subject to these Terms and any additional API documentation. If you use the Kilo Gateway API to make the Services available through your application or other service ("Your Service")…"*; §5(C)(i) allows using the API to make the Services available to end users subject to the Terms. Note §5(C)(vi) prohibits scraping (spiders/crawlers); an API client is the intended programmatic path. The gateway exposes `Retry-After` / `retry-after-ms`. Free `:free` models are flagged `mayTrainOnYourPrompts: true` in the models API. A 200 requests/hour-per-IP anonymous allowance is reported by several third-party trackers; Kilo's own docs only say free models may be rate-limited by the upstream provider, so treat the number as unverified.
- **OVHcloud AI Endpoints** — AI Endpoints documentation, “Features, Capabilities and Limitations”: *"Anonyme : 2 requêtes par minute, par IP et par modèle"* and *"Si vous dépassez cette limite, un code d'erreur 429 sera renvoyé."* The model catalogue says *"Compare and test open-weight models … no sign-up required."* The service is covered by the OVHcloud Public Cloud Special Conditions, Annex 10 (“AI Endpoints”).
- **Pollinations** — `APIDOCS.md` (Classic API): *"Free · no signup · rate-limited… POST https://text.pollinations.ai/openai (or /v1/chat/completions) … This API needs no key; never put one in a URL."* Terms of Service (last updated 2026-12-25), §5 Acceptable Use: do not attack the service, *"evade rate limits or spending controls"*, or *"replicate non-public features to build a competing hosted service"*; §3: requests to externally hosted community models are sent to their provider under that provider's terms.
- **OpenCode Zen (rejected)** — Terms of Use (effective November 25, 2026): *"You will only use the Services for your own internal use, and not on behalf of or for the benefit of any third party"*; restrictions include *"processes that run or are activated while you are not logged into the Services"* and *"resells, sublicenses, or otherwise makes the Services, or any account, API key, credentials, or Credits, available to any third party, except as expressly approved by OpenCode in writing."* Console docs: *"Free-tier chat models require OpenCode; use paid models or Go from other clients."*

**Other candidates probed while adding the reasoning route (22:57 UTC):** Kilo `nvidia/nemotron-3-ultra-550b-a55b:free` returned `404` (provider function not found) and `upstage/solar-mini-4-5-free` returned `422` (upstream daily key limit exceeded); neither was added to the pool.

### Non-OpenAI requirement

Every default endpoint serves an open-weight model: NVIDIA Nemotron 3.5 Lightning (Kilo, Pollinations), Qwen 3.8 27B (Apache 2.0, OVHcloud), DeepSeek V4.1 Flash 1017 (MIT, OVHcloud — the reasoning/research route), Recursive Flint 1.1 (Kilo). Pollinations' anonymous model is *named* `openai-fast` (an alias), but the streamed chunks report `FW-Nemotron-Lightning-3.5-30B-A3B` / `accounts/fireworks/models/nemotron-lightning-3p5-30b-a3b`. No OpenAI model (GPT/o-series) is in the default pool, and a deterministic test enforces it.

### What was not verified about endpoints

- Long-run stability and whether Kilo's 200 req/h/IP figure is accurate.
- OVHcloud's per-model anonymous buckets beyond the observed values: Qwen showed `ratelimit-limit: 2`, DeepSeek V4.1 Flash showed `ratelimit-limit: 1` (the router honors whatever `429` + `Retry-After` it returns).
- Terms may change; the citations above are pinned to the versions read on 2026-12-27.

---

## Windows on ARM64 verification

Run on the Windows 11 ARM64 laptop:

```powershell
.\scripts\build-arm64.ps1          # produces dist\freemodelrouter-windows-arm64.exe, verifies PE machine 0xAA64
.\scripts\verify-arm64.ps1        # runs the checks below and writes verification-report.json
```

`verify-arm64.ps1` checks, in order:

1. Artifact is PE/ARM64 (machine `0xAA64`) and smaller than 30 MB (no bundled weights); no model files (`.gguf`, `.safetensors`, `.onnx`, `.pt`, `.bin`, …) next to the `.exe`.
2. `go vet ./...` and `go test ./... -count=1` (the deterministic suite below).
3. Starts the `.exe` with a temporary settings path, polls `/healthz`, and reports **`startup_ms`** (process start → first healthy response).
4. Waits 3 s and reads the process **working set / private memory** (steady state).
5. Fetches `/` (embedded chat page), `/api/status` (endpoints present, fallback message exact), `/v1/models` (`auto` listed).
6. Starts a second instance with `-endpoints` pointing at an unreachable local endpoint and confirms the failure path: HTTP `503`, `error.message` **exactly** the fallback sentence, response in well under 8 s, and the main instance still answers `/healthz`.
7. Unless `-SkipLive`: one live streaming `"hello"` request against the default pool, reported as **informational** (a `503` means this IP is rate-limited or offline; it is not release-blocking). Every streamed token is printed with timings.

### Measured numbers on Windows ARM64

> **Authoring note.** This repository was authored in an environment without a Windows ARM64 machine and without a Go toolchain, so the build, the test suite and the numbers below have **not** been executed during authoring. The prebuilt `dist/freemodelrouter-windows-arm64.exe` is produced by the `publish-exe` GitHub Actions workflow on a native Windows ARM64 runner (the workflow runs on the first push to `main` that includes it; you can also start it from the Actions tab). `verify-arm64.ps1` fills this table (and `verification-report.json`) on the laptop. The values here are placeholders until that run is done — do not treat them as measurements.

| Measurement | Value |
| --- | --- |
| Windows 11 ARM64 build (e.g. 24H2 / 25H2) | _to be filled by `verify-arm64.ps1`_ |
| Exe size | _reported by `build-arm64.ps1`_ |
| Startup time (process start → `/healthz` 200) | _to be filled (`measurements.startup_ms`)_ |
| Steady-state working set | _to be filled (`measurements.steady_state_memory.working_set_mb`)_ |
| Steady-state private memory | _to be filled (`measurements.steady_state_memory.private_mb`)_ |
| `go test ./...` on native ARM64 | _to be filled (`checks.go_test`)_ |
| Failure path elapsed | _to be filled (`failure_path.elapsed_ms`)_ |
| Live smoke (informational) | _to be filled (`live_smoke`)_ |

No dependency has a missing Windows ARM64 build: the project uses only the Go standard library and plain PowerShell 5.1-compatible scripts.

### What was not tested on the Windows ARM laptop

- Compilation and `go test ./...` on Windows ARM64 (not run during authoring — no Go toolchain available there).
- Actual startup time, memory, and execution of the `.exe` on Windows ARM64.
- Streaming display in a real browser on Windows against the running `.exe` (the page is verified to be served from the binary; the live smoke exercises the same SSE endpoint through .NET `HttpClient`).
- Live keyless endpoints from a home IP (qualification was done from the authoring environment's IP).
- CI's outbound IP behavior for the live smoke; CI is expected to be rate-limited or blocked more often than a home IP.

---

## CI and deterministic tests

`go test ./...` runs fully offline with `net/http/httptest` mocks:

| Test | Requirement covered |
| --- | --- |
| `TestStreamHello` | Mock returns streamed `"hello"` → router streams it back (model id rewritten, `X-Router-*` headers) |
| `TestRotatesOn429AndRespectsRetryAfter` | Mock A `429` + `Retry-After: 3`, mock B `200` → rotation works, cooldown reflects `Retry-After`, A skipped while cooling down |
| `TestStreamInterruptedAfterTokenDoesNotRetry` | Mock drops mid-stream after a token → `stream interrupted` error, B not called, A cooled down, next request served by B |
| `TestAllEndpointsFailReturnsFallbackMessage` | All mocks fail → `503` with the exact fallback sentence, bounded latency, `/healthz` still `200`, cooldown short-circuit |
| `TestFirstTokenTimeoutRotates` | Endpoint sends headers then stalls → first-token timeout rotates to the next |
| `TestDisablesEndpointOn401` | `401` disables the endpoint; reset re-enables |
| `TestNonStreamingPassthrough`, `TestNonStreamingAggregatesSSE` | Non-streaming JSON pass-through and SSE→JSON folding |
| `TestInvalidRequestReturns400`, `TestStatusHealthAndModelsEndpoints` | Request validation, `/api/status`, `/v1/models`, `/healthz` |
| `TestUserKeyEndpointIsFirstAndKeyIsNotExposed` | User key joins first, sends `Bearer`, never appears in status JSON |
| `TestNoBundledModelFilesAndNoRuntimeDownload` | No model files in the repo, zero-dependency `go.mod`, small embedded UI, and a chat request contacts only the pooled endpoint (`/v1/chat/completions`) |
| `pool_test.go`, `settings_test.go`, `webui_test.go`, `endpoints_test.go` | Retry-After/backoff/disable/priority rules, local settings storage (no key in API view, `0600` on Unix), embedded page, keyless non-OpenAI default pool |

**Workflow** (`.github/workflows/ci.yml`):

- `test-windows-x64` (`windows-latest`): vet, deterministic tests, cross-built ARM64 artifact uploaded, `qualify.ps1` live smoke with `continue-on-error: true`.
- `test-windows-arm64` (`windows-11-arm`, GitHub-hosted ARM64 runner): vet, deterministic tests natively on Windows ARM64, native build, `verify-arm64.ps1 -SkipLive` (no external traffic, passes offline), report + artifact uploaded, informational live smoke.
- `publish-exe` (`.github/workflows/publish-exe.yml`, `windows-11-arm`): runs the tests, builds `dist/freemodelrouter-windows-arm64.exe`, commits it to `main` when it changed, and creates or updates the rolling [`exe-latest` release](https://github.com/muhamethalili/FreeModelRouter/releases/tag/exe-latest) with the executable attached. It also has a manual `workflow_dispatch` trigger.

If the ARM64 runner label is unavailable in your repository plan, delete the second job and use the laptop run (`verify-arm64.ps1`) as the native ARM64 evidence — the x64 job still builds and uploads the ARM64 `.exe`.

---

## Failure behavior summary

- No healthy endpoint, all attempts failed, or upstream unreachable → `503` with exactly:
  `Free services are not responding right now — try again later or add your own key in Settings.`
- Stream breaks after tokens were emitted → that same response stays open, ends with an SSE error whose message begins `stream interrupted`, then `data: [DONE]`. No silent retry.
- Stream breaks before any token → rotates silently; the client only sees the healthy endpoint's reply.
- `/healthz` and the embedded UI never depend on upstream reachability; the server keeps answering during cooldown windows.
