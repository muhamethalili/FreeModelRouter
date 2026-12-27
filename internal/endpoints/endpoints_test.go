package endpoints

import (
	"strings"
	"testing"

	"freemodelrouter/internal/router"
)

func TestDefaultPoolIsKeylessNonOpenAI(t *testing.T) {
	eps := Default()
	if len(eps) < 3 {
		t.Fatalf("default pool has %d endpoints, want at least 3", len(eps))
	}
	seen := map[string]bool{}
	openAIPatterns := []string{"gpt-", "chatgpt", "openai/", "o1-", "o3-", "o4-"}
	for _, ep := range eps {
		if ep.ID == "" || ep.Provider == "" || ep.ModelID == "" {
			t.Errorf("incomplete endpoint: %+v", ep)
		}
		if seen[ep.ID] {
			t.Errorf("duplicate endpoint id %q", ep.ID)
		}
		seen[ep.ID] = true
		if ep.Auth != router.AuthNone {
			t.Errorf("%s: auth = %q, want %q (keyless only)", ep.ID, ep.Auth, router.AuthNone)
		}
		if ep.APIKey != "" {
			t.Errorf("%s: default endpoint must not carry a key", ep.ID)
		}
		if !strings.HasPrefix(ep.BaseURL, "https://") {
			t.Errorf("%s: base_url = %q, want https", ep.ID, ep.BaseURL)
		}
		if !strings.HasSuffix(ep.BaseURL, "/v1") {
			t.Errorf("%s: base_url = %q, want it to end with /v1", ep.ID, ep.BaseURL)
		}
		if ep.VerifiedAt.IsZero() {
			t.Errorf("%s: verified_at is zero", ep.ID)
		}
		if ep.Priority <= 0 {
			t.Errorf("%s: priority = %d, want positive", ep.ID, ep.Priority)
		}
		lower := strings.ToLower(ep.ModelID)
		for _, banned := range openAIPatterns {
			if strings.Contains(lower, banned) {
				t.Errorf("%s: model %q looks like an OpenAI model (%q)", ep.ID, ep.ModelID, banned)
			}
		}
	}
}
