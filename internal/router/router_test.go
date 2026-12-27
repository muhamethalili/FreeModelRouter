package router

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"freemodelrouter/internal/webui"
)

func testRouter(t *testing.T, eps []Endpoint, tweak func(*Config)) *Router {
	t.Helper()
	cfg := DefaultConfig()
	cfg.MaxAttempts = len(eps)
	if cfg.MaxAttempts < 1 {
		cfg.MaxAttempts = 1
	}
	cfg.RequestTimeout = 5 * time.Second
	cfg.FirstTokenTimeout = 2 * time.Second
	cfg.StreamIdleTimeout = 2 * time.Second
	cfg.Pool.BaseCooldown = 5 * time.Second
	cfg.Pool.MaxCooldown = 60 * time.Second
	cfg.Pool.MaxRetryAfter = time.Hour
	cfg.Logf = func(string, ...any) {}
	if tweak != nil {
		tweak(&cfg)
	}
	pool := NewPool(eps, cfg.Pool)
	return New(pool, cfg)
}

func endpointAt(baseURL, id string, priority int) Endpoint {
	return Endpoint{
		ID:         id,
		Provider:   "mock-" + id,
		BaseURL:    baseURL,
		ModelID:    "mock/model-" + id,
		Auth:       AuthNone,
		Priority:   priority,
		VerifiedAt: time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC),
	}
}

func mockEndpoint(srv *httptest.Server, id string, priority int) Endpoint {
	return endpointAt(srv.URL+"/v1", id, priority)
}

func sseChunkJSON(content string, roleOnly bool) string {
	delta := map[string]any{}
	if roleOnly {
		delta["role"] = "assistant"
	} else {
		delta["content"] = content
	}
	obj := map[string]any{
		"id":      "chatcmpl-mock",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "mock-served-model",
		"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": nil}},
	}
	b, _ := json.Marshal(obj)
	return string(b)
}

func sseOK(w http.ResponseWriter, token string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	_, _ = io.WriteString(w, "data: "+sseChunkJSON("", true)+"\n\n")
	_, _ = io.WriteString(w, "data: "+sseChunkJSON(token, false)+"\n\n")
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func doChat(t *testing.T, rt *Router, stream bool) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"model":"auto","stream":%t,"messages":[{"role":"user","content":"hi"}]}`, stream)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	rt.Handler().ServeHTTP(rec, req)
	return rec
}

func statusByID(t *testing.T, rt *Router, id string) EndpointStatus {
	t.Helper()
	for _, st := range rt.Pool().Statuses(time.Now()) {
		if st.ID == id {
			return st
		}
	}
	t.Fatalf("endpoint %q not found in status list", id)
	return EndpointStatus{}
}

type capture struct {
	mu     sync.Mutex
	model  string
	stream bool
	auth   string
	calls  int
}

func (c *capture) handler(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		c.mu.Lock()
		c.calls++
		if m, ok := parsed["model"].(string); ok {
			c.model = m
		}
		if s, ok := parsed["stream"].(bool); ok {
			c.stream = s
		}
		c.auth = r.Header.Get("Authorization")
		c.mu.Unlock()
		sseOK(w, token)
	}
}

// 1. Mock endpoint returns streamed "hello" -> router streams it back.
func TestStreamHello(t *testing.T) {
	cap := &capture{}
	srv := httptest.NewServer(cap.handler("hello"))
	defer srv.Close()
	rt := testRouter(t, []Endpoint{mockEndpoint(srv, "a", 1)}, nil)

	rec := doChat(t, rt, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"content":"hello"`) {
		t.Fatalf("streamed body does not contain hello: %s", body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("stream missing [DONE]: %s", body)
	}
	if got := rec.Header().Get("X-Router-Endpoint"); got != "a" {
		t.Fatalf("X-Router-Endpoint = %q, want a", got)
	}

	cap.mu.Lock()
	defer cap.mu.Unlock()
	if cap.calls != 1 {
		t.Fatalf("upstream calls = %d, want 1", cap.calls)
	}
	if cap.model != "mock/model-a" {
		t.Fatalf("upstream model = %q, want mock/model-a", cap.model)
	}
	if !cap.stream {
		t.Fatalf("upstream stream flag = false, want true")
	}
}

// 2. Mock endpoint A returns 429, mock endpoint B returns 200 -> rotation works.
func TestRotatesOn429AndRespectsRetryAfter(t *testing.T) {
	var aHits, bHits atomic.Int32
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aHits.Add(1)
		w.Header().Set("Retry-After", "3")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bHits.Add(1)
		sseOK(w, "hello")
	}))
	defer b.Close()

	rt := testRouter(t, []Endpoint{mockEndpoint(a, "a", 10), mockEndpoint(b, "b", 1)}, nil)
	rec := doChat(t, rt, true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"content":"hello"`) {
		t.Fatalf("rotated request failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if aHits.Load() != 1 || bHits.Load() != 1 {
		t.Fatalf("hits a=%d b=%d, want 1 and 1", aHits.Load(), bHits.Load())
	}
	sa := statusByID(t, rt, "a")
	if sa.Healthy {
		t.Errorf("a should be cooling down after 429")
	}
	if !strings.Contains(sa.LastError, "429") {
		t.Errorf("a last_error = %q, want it to mention 429", sa.LastError)
	}
	if sa.CooldownSeconds < 2 || sa.CooldownSeconds > 3 {
		t.Errorf("a cooldown_seconds = %d, want about 3 from Retry-After", sa.CooldownSeconds)
	}
	sb := statusByID(t, rt, "b")
	if sb.LastSuccess == nil {
		t.Errorf("b last_success was not recorded")
	}

	// Second request must skip a while its cooldown is active.
	rec2 := doChat(t, rt, true)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second request status = %d", rec2.Code)
	}
	if aHits.Load() != 1 {
		t.Errorf("a was retried during cooldown (hits=%d)", aHits.Load())
	}
	if bHits.Load() != 2 {
		t.Errorf("b hits = %d, want 2", bHits.Load())
	}
}

// 3. Mock endpoint drops mid-stream after emitting a token -> "stream interrupted"
// error, no retry, and the router stays alive.
func TestStreamInterruptedAfterTokenDoesNotRetry(t *testing.T) {
	var aHits, bHits atomic.Int32
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", "100000") // far more than will be sent
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: "+sseChunkJSON("", true)+"\n\n")
		_, _ = io.WriteString(w, "data: "+sseChunkJSON("hel", false)+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		// Returning early leaves Content-Length unsatisfied: the server closes the
		// connection, so the router sees an unexpected EOF mid-stream.
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bHits.Add(1)
		sseOK(w, "world")
	}))
	defer b.Close()

	rt := testRouter(t, []Endpoint{mockEndpoint(a, "a", 10), mockEndpoint(b, "b", 1)}, nil)
	rec := doChat(t, rt, true)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (headers already sent): %s", rec.Code, body)
	}
	if !strings.Contains(body, "hel") {
		t.Fatalf("first token was not forwarded: %s", body)
	}
	if !strings.Contains(body, "stream interrupted") {
		t.Fatalf("missing stream interrupted error: %s", body)
	}
	if strings.Contains(body, "world") {
		t.Fatalf("router retried after a token was emitted: %s", body)
	}
	if bHits.Load() != 0 {
		t.Fatalf("second endpoint called %d times, want 0", bHits.Load())
	}
	if aHits.Load() != 1 {
		t.Fatalf("first endpoint called %d times, want 1", aHits.Load())
	}
	if sa := statusByID(t, rt, "a"); sa.Healthy {
		t.Errorf("a should be in cooldown after an interrupted stream")
	}

	// Router stays alive: the next request is served by b while a cools down.
	rec2 := doChat(t, rt, true)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `"content":"world"`) {
		t.Fatalf("follow-up request failed: status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if bHits.Load() != 1 {
		t.Errorf("b hits = %d, want 1", bHits.Load())
	}
}

// 4. All mock endpoints fail -> single graceful fallback message, quickly, and
// the service stays responsive.
func TestAllEndpointsFailReturnsFallbackMessage(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "upstream down")
	}))
	defer bad.Close()
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close() // nothing listens here any more: connection refused

	rt := testRouter(t, []Endpoint{mockEndpoint(bad, "bad", 10), endpointAt(deadURL+"/v1", "dead", 1)}, nil)

	start := time.Now()
	rec := doChat(t, rt, true)
	elapsed := time.Since(start)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}
	var parsed struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("fallback body is not JSON: %v (%s)", err, rec.Body.String())
	}
	if parsed.Error.Message != FallbackMessage {
		t.Fatalf("fallback message = %q, want %q", parsed.Error.Message, FallbackMessage)
	}
	if parsed.Error.Type != "service_unavailable" {
		t.Fatalf("fallback type = %q, want service_unavailable", parsed.Error.Type)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("failure path took %s, want a quick response", elapsed)
	}

	// Service remains responsive after the failure.
	hz := httptest.NewRecorder()
	rt.Handler().ServeHTTP(hz, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if hz.Code != http.StatusOK {
		t.Fatalf("/healthz = %d after failure, want 200", hz.Code)
	}

	// Second request: both endpoints are cooling down, so it fails immediately
	// with the same single message instead of hanging.
	start2 := time.Now()
	rec2 := doChat(t, rt, true)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("second status = %d, want 503", rec2.Code)
	}
	if !strings.Contains(rec2.Body.String(), "no_healthy_endpoint") {
		t.Fatalf("second body = %s, want no_healthy_endpoint", rec2.Body.String())
	}
	if time.Since(start2) > time.Second {
		t.Fatalf("cooldown short-circuit took %s, want under 1s", time.Since(start2))
	}
}

// First-token timeout rotates to the next endpoint.
func TestFirstTokenTimeoutRotates(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer slow.Close()
	defer close(release)

	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseOK(w, "hello")
	}))
	defer fast.Close()

	rt := testRouter(t, []Endpoint{mockEndpoint(slow, "slow", 10), mockEndpoint(fast, "fast", 1)}, func(c *Config) {
		c.FirstTokenTimeout = 150 * time.Millisecond
		c.StreamIdleTimeout = 150 * time.Millisecond
	})
	start := time.Now()
	rec := doChat(t, rt, true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"content":"hello"`) {
		t.Fatalf("rotation after first-token timeout failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Router-Endpoint"); got != "fast" {
		t.Fatalf("X-Router-Endpoint = %q, want fast", got)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("request took %s, want under 3s", time.Since(start))
	}
	ss := statusByID(t, rt, "slow")
	if !strings.Contains(ss.LastError, "timeout") {
		t.Errorf("slow last_error = %q, want a timeout reason", ss.LastError)
	}
}

// 401 disables an endpoint permanently for the process.
func TestDisablesEndpointOn401(t *testing.T) {
	var aHits atomic.Int32
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aHits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"unauthorized"}}`)
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseOK(w, "hello")
	}))
	defer b.Close()

	rt := testRouter(t, []Endpoint{mockEndpoint(a, "a", 10), mockEndpoint(b, "b", 1)}, nil)
	for i := 0; i < 2; i++ {
		rec := doChat(t, rt, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i+1, rec.Code)
		}
	}
	if aHits.Load() != 1 {
		t.Fatalf("disabled endpoint was retried (hits=%d)", aHits.Load())
	}
	sa := statusByID(t, rt, "a")
	if !sa.Disabled {
		t.Fatalf("a should be disabled after 401")
	}
	rt.Pool().Reset()
	if statusByID(t, rt, "a").Disabled {
		t.Fatalf("reset should re-enable a")
	}
}

func TestNonStreamingPassthrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		if parsed["stream"] == true {
			t.Errorf("upstream received stream=true for a non-stream request")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"mock-served-model","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	rt := testRouter(t, []Endpoint{mockEndpoint(srv, "a", 1)}, nil)
	rec := doChat(t, rt, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content-type = %q, want application/json", ct)
	}
	if !strings.Contains(rec.Body.String(), `"content":"hello"`) {
		t.Fatalf("body = %s, want it to contain hello", rec.Body.String())
	}
}

func TestNonStreamingAggregatesSSE(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseOK(w, "hello")
	}))
	defer srv.Close()
	rt := testRouter(t, []Endpoint{mockEndpoint(srv, "a", 1)}, nil)
	rec := doChat(t, rt, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Object  string `json:"object"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("aggregated body is not JSON: %v (%s)", err, rec.Body.String())
	}
	if out.Object != "chat.completion" || len(out.Choices) != 1 || out.Choices[0].Message.Content != "hello" {
		t.Fatalf("aggregated completion = %+v", out)
	}
}

func TestInvalidRequestReturns400(t *testing.T) {
	rt := testRouter(t, nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto"}`))
	rec := httptest.NewRecorder()
	rt.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "messages") {
		t.Fatalf("error body = %s, want it to mention messages", rec.Body.String())
	}
}

func TestStatusHealthAndModelsEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseOK(w, "hello")
	}))
	defer srv.Close()
	rt := testRouter(t, []Endpoint{mockEndpoint(srv, "a", 1)}, nil)
	h := rt.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("/healthz = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/status = %d", rec.Code)
	}
	var st struct {
		HealthyEndpoints int              `json:"healthy_endpoints"`
		TotalEndpoints   int              `json:"total_endpoints"`
		FallbackMessage  string           `json:"fallback_message"`
		Endpoints        []EndpointStatus `json:"endpoints"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("status body is not JSON: %v", err)
	}
	if st.TotalEndpoints != 1 || st.HealthyEndpoints != 1 {
		t.Fatalf("status counts = %d/%d, want 1/1", st.HealthyEndpoints, st.TotalEndpoints)
	}
	if st.FallbackMessage != FallbackMessage {
		t.Fatalf("status fallback_message = %q", st.FallbackMessage)
	}
	if len(st.Endpoints) != 1 || st.Endpoints[0].VerifiedAt.IsZero() {
		t.Fatalf("status endpoints missing verified_at: %+v", st.Endpoints)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "mock/model-a") || !strings.Contains(rec.Body.String(), `"auto"`) {
		t.Fatalf("/v1/models body = %s", rec.Body.String())
	}
}

func TestUserKeyEndpointIsFirstAndKeyIsNotExposed(t *testing.T) {
	var gotAuth, gotModel atomic.Value
	userSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		if m, ok := parsed["model"].(string); ok {
			gotModel.Store(m)
		}
		sseOK(w, "hello")
	}))
	defer userSrv.Close()
	keyless := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseOK(w, "keyless")
	}))
	defer keyless.Close()

	rt := testRouter(t, []Endpoint{mockEndpoint(keyless, "keyless", 10)}, nil)
	rt.SetUserEndpoint(&Endpoint{
		Provider: "User key",
		BaseURL:  userSrv.URL + "/v1",
		ModelID:  "my-model",
		APIKey:   "sk-test-secret",
		Priority: 100,
		Auth:     AuthUserKey,
	})
	rec := doChat(t, rt, true)
	if got := rec.Header().Get("X-Router-Endpoint"); got != UserEndpointID {
		t.Fatalf("X-Router-Endpoint = %q, want %q", got, UserEndpointID)
	}
	if gotAuth.Load() != "Bearer sk-test-secret" {
		t.Fatalf("upstream Authorization = %v", gotAuth.Load())
	}
	if gotModel.Load() != "my-model" {
		t.Fatalf("upstream model = %v, want my-model", gotModel.Load())
	}
	st, err := json.Marshal(rt.Pool().Statuses(time.Now()))
	if err != nil {
		t.Fatalf("marshaling statuses: %v", err)
	}
	if strings.Contains(string(st), "sk-test-secret") {
		t.Fatalf("status JSON leaks the API key: %s", st)
	}
	rt.SetUserEndpoint(nil)
	rec = doChat(t, rt, true)
	if got := rec.Header().Get("X-Router-Endpoint"); got != "keyless" {
		t.Fatalf("after clearing the user key X-Router-Endpoint = %q, want keyless", got)
	}
}

type hostRecorder struct {
	mu    sync.Mutex
	hosts []string
	paths []string
	base  http.RoundTripper
}

func (h *hostRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	h.mu.Lock()
	h.hosts = append(h.hosts, req.URL.Host)
	h.paths = append(h.paths, req.URL.Path)
	h.mu.Unlock()
	return h.base.RoundTrip(req)
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(file)))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", root, err)
	}
	return root
}

// 5. No local model files in the artifact; no runtime model download.
func TestNoBundledModelFilesAndNoRuntimeDownload(t *testing.T) {
	root := moduleRoot(t)
	modelExts := map[string]bool{
		".gguf": true, ".safetensors": true, ".onnx": true, ".pt": true, ".pth": true,
		".ckpt": true, ".bin": true, ".tflite": true, ".h5": true, ".pb": true,
		".mlmodel": true, ".msgpack": true,
	}
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "dist", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if modelExts[strings.ToLower(filepath.Ext(d.Name()))] {
			if rel, rerr := filepath.Rel(root, path); rerr == nil {
				found = append(found, rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking repository: %v", err)
	}
	if len(found) > 0 {
		t.Errorf("bundled model files found in repository: %s", strings.Join(found, ", "))
	}

	gomod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("reading go.mod: %v", err)
	}
	if strings.Contains(string(gomod), "require") {
		t.Errorf("go.mod declares external dependencies:\n%s", gomod)
	}

	ui := webui.IndexHTML()
	if len(ui) == 0 || len(ui) > 128*1024 {
		t.Errorf("embedded UI size = %d bytes, want 0 < size <= 128 KiB", len(ui))
	}
	if !strings.Contains(string(ui), "/v1/chat/completions") {
		t.Errorf("embedded UI does not call /v1/chat/completions")
	}
	if !strings.Contains(string(ui), "/api/status") {
		t.Errorf("embedded UI does not read /api/status")
	}

	// Runtime: a chat request must contact only the pooled endpoint and never a
	// model download host.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseOK(w, "hello")
	}))
	defer srv.Close()
	rec := &hostRecorder{base: http.DefaultTransport}
	rt := testRouter(t, []Endpoint{mockEndpoint(srv, "a", 1)}, func(c *Config) {
		c.HTTPClient = &http.Client{Transport: rec}
	})
	res := doChat(t, rt, true)
	if res.Code != http.StatusOK {
		t.Fatalf("chat status = %d", res.Code)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.hosts) != 1 {
		t.Fatalf("upstream requests = %d (%v), want exactly 1 to the mock endpoint", len(rec.hosts), rec.hosts)
	}
	if rec.hosts[0] != strings.TrimPrefix(srv.URL, "http://") {
		t.Errorf("request host = %q, want the mock host", rec.hosts[0])
	}
	if rec.paths[0] != "/v1/chat/completions" {
		t.Errorf("request path = %q, want /v1/chat/completions (no model download)", rec.paths[0])
	}
}
