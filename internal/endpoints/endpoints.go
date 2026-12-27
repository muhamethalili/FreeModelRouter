// Package endpoints defines the default zero-config pool of keyless,
// non-OpenAI free model endpoints that were qualified on 2026-12-27 (UTC).
package endpoints

import (
	"time"

	"freemodelrouter/internal/router"
)

// VerifiedAt is when the endpoints below were last probed live (UTC).
var VerifiedAt = time.Date(2026, 12, 27, 22, 12, 0, 0, time.UTC)

// VerifiedAtReasoning is when the reasoning/research route was probed live (UTC).
var VerifiedAtReasoning = time.Date(2026, 12, 27, 22, 57, 0, 0, time.UTC)

// Default returns the keyless pool in priority order (highest priority first).
// Every entry requires no account, no key and no signup, and serves an
// open-weight, non-OpenAI model. See README.md for the qualification evidence.
func Default() []router.Endpoint {
	return []router.Endpoint{
		{
			ID:         "kilo-nemotron-3.5-lightning",
			Provider:   "Kilo Gateway",
			BaseURL:    "https://ai-gateway.kilo.ai/api/v1",
			ModelID:    "nvidia/nemotron-3.5-lightning:free",
			Auth:       router.AuthNone,
			Priority:   10,
			VerifiedAt: VerifiedAt,
			Notes:      "Open-weight NVIDIA Nemotron 3.5 Lightning; anonymous :free route.",
		},
		{
			ID:         "ovh-qwen3.8-27b",
			Provider:   "OVHcloud AI Endpoints",
			BaseURL:    "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1",
			ModelID:    "Qwen3.8-27B",
			Auth:       router.AuthNone,
			Priority:   9,
			VerifiedAt: VerifiedAt,
			Notes:      "Open-weight Qwen 3.8 27B (Apache 2.0); anonymous tier, 2 requests/min/IP/model.",
		},
		{
			ID:         "kilo-flint-1.1",
			Provider:   "Kilo Gateway",
			BaseURL:    "https://ai-gateway.kilo.ai/api/v1",
			ModelID:    "recursive/flint-v1.1:free",
			Auth:       router.AuthNone,
			Priority:   8,
			VerifiedAt: VerifiedAt,
			Notes:      "Open-weight Recursive Flint 1.1; anonymous :free route.",
		},
		{
			ID:         "ovh-deepseek-v4.1-flash",
			Provider:   "OVHcloud AI Endpoints",
			BaseURL:    "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1",
			ModelID:    "DeepSeek-V4.1-Flash-1017",
			Auth:       router.AuthNone,
			Priority:   7,
			VerifiedAt: VerifiedAtReasoning,
			Notes:      "Open-weight DeepSeek V4.1 Flash 1017 (MIT, 748B MoE, 1000K context, reasoning + vision); reasoning/research route; anonymous tier, per-model rate limit.",
		},
		{
			ID:         "pollinations-nemotron-3.5-lightning",
			Provider:   "Pollinations",
			BaseURL:    "https://text.pollinations.ai/v1",
			ModelID:    "openai-fast",
			Auth:       router.AuthNone,
			Priority:   5,
			VerifiedAt: VerifiedAt,
			Notes:      "Open-weight NVIDIA Nemotron 3.5 Lightning served under the alias openai-fast; anonymous classic API, one request per 45s and 100 replies/day per IP.",
		},
	}
}
