package router

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// Register adds the router's API routes to mux. It does not register "/",
// so the caller can mount the web UI there.
func (rt *Router) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/chat/completions", rt.HandleChatCompletions)
	mux.HandleFunc("GET /v1/models", rt.HandleModels)
	mux.HandleFunc("GET /api/status", rt.HandleStatus)
	mux.HandleFunc("POST /api/pool/reset", rt.HandleReset)
	mux.HandleFunc("GET /healthz", rt.HandleHealthz)
}

// Handler returns an http.Handler with the router's API routes only.
func (rt *Router) Handler() http.Handler {
	mux := http.NewServeMux()
	rt.Register(mux)
	return mux
}

// HandleChatCompletions serves POST /v1/chat/completions.
func (rt *Router) HandleChatCompletions(w http.ResponseWriter, r *http.Request) {
	req, err := parseChatRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request: "+err.Error(), "invalid_request_error", "invalid_request")
		return
	}
	candidates := rt.pool.Candidates(time.Now(), rt.cfg.MaxAttempts)
	if len(candidates) == 0 {
		rt.logf("request failed: no healthy endpoint available (pool exhausted or cooling down)")
		writeJSONError(w, http.StatusServiceUnavailable, FallbackMessage, "service_unavailable", "no_healthy_endpoint")
		return
	}
	clientCtx := r.Context()
	ctx, cancel := context.WithTimeout(clientCtx, rt.cfg.RequestTimeout)
	defer cancel()
	for _, ep := range candidates {
		if ctx.Err() != nil {
			break
		}
		out := rt.tryEndpoint(clientCtx, ctx, w, ep, req)
		switch out.kind {
		case outcomeSuccess, outcomeInterrupted:
			return
		case outcomeClientGone:
			rt.logf("request canceled by client during endpoint=%s", ep.ID)
			return
		default:
			// Rotate to the next eligible endpoint.
		}
	}
	if clientCtx.Err() != nil {
		return
	}
	rt.logf("request failed: no endpoint produced a completion after %d attempt(s)", len(candidates))
	writeJSONError(w, http.StatusServiceUnavailable, FallbackMessage, "service_unavailable", "no_healthy_endpoint")
}

// HandleModels serves GET /v1/models with the models currently in the pool.
func (rt *Router) HandleModels(w http.ResponseWriter, r *http.Request) {
	type modelEntry struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	data := []modelEntry{{ID: "auto", Object: "model", OwnedBy: "freemodelrouter"}}
	seen := map[string]bool{}
	for _, st := range rt.pool.Statuses(time.Now()) {
		if st.Disabled || seen[st.ModelID] {
			continue
		}
		seen[st.ModelID] = true
		owned := st.Provider
		if owned == "" {
			owned = "unknown"
		}
		data = append(data, modelEntry{ID: st.ModelID, Object: "model", OwnedBy: owned})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// HandleStatus serves GET /api/status with per-endpoint health.
func (rt *Router) HandleStatus(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	statuses := rt.pool.Statuses(now)
	healthy := 0
	for _, s := range statuses {
		if s.Healthy {
			healthy++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service":           "freemodelrouter",
		"server_time":       now.UTC().Format(time.RFC3339),
		"healthy_endpoints": healthy,
		"total_endpoints":   len(statuses),
		"max_attempts":      rt.cfg.MaxAttempts,
		"fallback_message":  FallbackMessage,
		"endpoints":         statuses,
	})
}

// HandleReset clears every cooldown and disabled flag.
func (rt *Router) HandleReset(w http.ResponseWriter, r *http.Request) {
	rt.pool.Reset()
	rt.logf("pool state reset via API")
	writeJSON(w, http.StatusOK, map[string]any{"status": "reset"})
}

// HandleHealthz answers immediately without contacting any upstream.
func (rt *Router) HandleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, message, typ, code string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    typ,
			"param":   nil,
			"code":    code,
		},
	})
}
