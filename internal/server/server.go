// Package server wires the router API, the local settings endpoints and the
// embedded web UI into one HTTP handler.
package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"freemodelrouter/internal/router"
	"freemodelrouter/internal/settings"
)

// New builds the HTTP handler for the router service.
func New(rt *router.Router, store *settings.Store, ui http.Handler) http.Handler {
	mux := http.NewServeMux()
	rt.Register(mux)
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		st, err := store.Load()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not read settings"})
			return
		}
		writeJSON(w, http.StatusOK, st.View())
	})
	mux.HandleFunc("POST /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var in settings.Settings
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		if err := dec.Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
		in.BaseURL = strings.TrimSpace(in.BaseURL)
		in.APIKey = strings.TrimSpace(in.APIKey)
		in.Model = strings.TrimSpace(in.Model)
		if in.Empty() {
			if err := store.Save(in); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save settings"})
				return
			}
			rt.SetUserEndpoint(nil)
			writeJSON(w, http.StatusOK, in.View())
			return
		}
		if err := settings.Validate(in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		u, err := url.Parse(in.BaseURL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "base_url must be an http(s) OpenAI-compatible base URL, e.g. https://api.example.com/v1"})
			return
		}
		if err := store.Save(in); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save settings"})
			return
		}
		rt.SetUserEndpoint(userEndpoint(in))
		writeJSON(w, http.StatusOK, in.View())
	})
	if ui != nil {
		mux.Handle("/", ui)
	}
	return mux
}

// ApplyStored loads saved settings and adds the user-keyed endpoint to the
// pool when one is configured. A missing or broken file never blocks startup.
func ApplyStored(rt *router.Router, store *settings.Store) error {
	st, err := store.Load()
	if err != nil {
		return err
	}
	if st.Empty() || st.BaseURL == "" || st.APIKey == "" || st.Model == "" {
		return nil
	}
	rt.SetUserEndpoint(userEndpoint(st))
	return nil
}

func userEndpoint(st settings.Settings) *router.Endpoint {
	return &router.Endpoint{
		ID:         router.UserEndpointID,
		Provider:   "User key",
		BaseURL:    st.BaseURL,
		ModelID:    st.Model,
		Auth:       router.AuthUserKey,
		APIKey:     st.APIKey,
		Priority:   100,
		VerifiedAt: time.Now().UTC(),
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
