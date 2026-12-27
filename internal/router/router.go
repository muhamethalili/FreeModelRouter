package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// FallbackMessage is the single user-facing message when no endpoint can serve a request.
	FallbackMessage = "Free services are not responding right now — try again later or add your own key in Settings."
	// StreamInterruptedPrefix starts the error message sent when a stream breaks after tokens were emitted.
	StreamInterruptedPrefix = "stream interrupted"

	maxErrorSnippet = 240
	maxRequestBody  = 8 << 20
	maxResponseBody = 8 << 20
)

// Config holds the router's timeouts, retry cap and pool settings.
type Config struct {
	MaxAttempts       int
	RequestTimeout    time.Duration
	ConnectTimeout    time.Duration
	FirstTokenTimeout time.Duration
	StreamIdleTimeout time.Duration
	Pool              PoolConfig
	UserAgent         string
	HTTPClient        *http.Client
	Logf              func(format string, args ...any)
}

// DefaultConfig returns the production defaults.
func DefaultConfig() Config {
	return Config{
		MaxAttempts:       4,
		RequestTimeout:    90 * time.Second,
		ConnectTimeout:    5 * time.Second,
		FirstTokenTimeout: 12 * time.Second,
		StreamIdleTimeout: 20 * time.Second,
		Pool: PoolConfig{
			BaseCooldown:  2 * time.Second,
			MaxCooldown:   60 * time.Second,
			MaxRetryAfter: 30 * time.Minute,
		},
		UserAgent: "FreeModelRouter/1.0 (OpenAI-compatible keyless pool)",
	}
}

// Router serves OpenAI-compatible chat completions from a pooled set of
// upstream endpoints, rotating away from unhealthy ones.
type Router struct {
	pool   *Pool
	cfg    Config
	client *http.Client
	logf   func(string, ...any)
}

// New builds a Router around an existing pool.
func New(pool *Pool, cfg Config) *Router {
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 1
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 90 * time.Second
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 5 * time.Second
	}
	if cfg.FirstTokenTimeout <= 0 {
		cfg.FirstTokenTimeout = 12 * time.Second
	}
	if cfg.StreamIdleTimeout <= 0 {
		cfg.StreamIdleTimeout = 20 * time.Second
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = "FreeModelRouter/1.0"
	}
	logf := cfg.Logf
	if logf == nil {
		logf = log.Printf
	}
	client := cfg.HTTPClient
	if client == nil {
		transport := &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   cfg.ConnectTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   cfg.ConnectTimeout,
			ResponseHeaderTimeout: cfg.FirstTokenTimeout,
			ExpectContinueTimeout: time.Second,
		}
		client = &http.Client{
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &Router{pool: pool, cfg: cfg, client: client, logf: logf}
}

// Pool returns the underlying endpoint pool.
func (rt *Router) Pool() *Pool { return rt.pool }

// SetUserEndpoint replaces (or removes, with nil) the optional user-keyed endpoint.
func (rt *Router) SetUserEndpoint(ep *Endpoint) { rt.pool.SetUserEndpoint(ep) }

type chatRequest struct {
	raw    map[string]any
	stream bool
}

func parseChatRequest(r *http.Request) (*chatRequest, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody))
	if err != nil {
		return nil, fmt.Errorf("reading request body: %w", err)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, errors.New("request body is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("request body is not a JSON object: %w", err)
	}
	if raw == nil {
		return nil, errors.New("request body is not a JSON object")
	}
	msgs, ok := raw["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return nil, errors.New(`"messages" must be a non-empty array`)
	}
	stream, _ := raw["stream"].(bool)
	return &chatRequest{raw: raw, stream: stream}, nil
}

type outcomeKind int

const (
	outcomeSuccess outcomeKind = iota
	outcomeRetry
	outcomeInterrupted
	outcomeClientGone
)

type attemptOutcome struct {
	kind    outcomeKind
	failure Failure
}

// timeout kinds recorded by the per-attempt timer.
const (
	timeoutNone int32 = iota
	timeoutFirstToken
	timeoutStreamIdle
)

// tryEndpoint makes one upstream attempt. It writes to w only once the first
// token arrives (streaming) or the full body is validated (non-streaming), so
// a failure before that point can still rotate to the next endpoint.
func (rt *Router) tryEndpoint(clientCtx, ctx context.Context, w http.ResponseWriter, ep Endpoint, req *chatRequest) attemptOutcome {
	start := time.Now()
	payload := make(map[string]any, len(req.raw)+1)
	for k, v := range req.raw {
		payload[k] = v
	}
	payload["model"] = ep.ModelID
	payload["stream"] = req.stream
	body, err := json.Marshal(payload)
	if err != nil {
		return attemptOutcome{kind: outcomeRetry, failure: Failure{Reason: "could not encode upstream request"}}
	}

	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var timeoutKind atomic.Int32
	var firstTokenSeen atomic.Bool
	timer := time.AfterFunc(rt.cfg.FirstTokenTimeout, func() {
		if firstTokenSeen.Load() {
			timeoutKind.Store(timeoutStreamIdle)
		} else {
			timeoutKind.Store(timeoutFirstToken)
		}
		cancel()
	})
	defer timer.Stop()

	httpReq, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, endpointURL(ep.BaseURL), bytes.NewReader(body))
	if err != nil {
		return attemptOutcome{kind: outcomeRetry, failure: Failure{Reason: "invalid endpoint URL: " + truncateReason(err.Error())}}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", rt.cfg.UserAgent)
	if req.stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	if ep.Auth == AuthUserKey && ep.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+ep.APIKey)
	}

	resp, err := rt.client.Do(httpReq)
	if err != nil {
		if clientCtx.Err() != nil {
			return attemptOutcome{kind: outcomeClientGone}
		}
		f := rt.transportFailure(err, &timeoutKind, attemptCtx.Err())
		rt.pool.MarkFailure(ep.ID, time.Now(), f)
		rt.logf("endpoint=%s result=error detail=%q", ep.ID, f.Reason)
		return attemptOutcome{kind: outcomeRetry, failure: f}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet := readSnippet(resp.Body)
		f := Failure{
			StatusCode: resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Header, time.Now()),
			Reason:     fmt.Sprintf("HTTP %d: %s", resp.StatusCode, snippet),
		}
		rt.pool.MarkFailure(ep.ID, time.Now(), f)
		rt.logf("endpoint=%s status=%d result=failure detail=%q", ep.ID, resp.StatusCode, f.Reason)
		return attemptOutcome{kind: outcomeRetry, failure: f}
	}

	if req.stream {
		return rt.streamResponse(clientCtx, w, ep, resp, timer, &timeoutKind, &firstTokenSeen, start)
	}
	return rt.collectResponse(clientCtx, w, ep, resp, timer, &timeoutKind, &firstTokenSeen, start)
}

func (rt *Router) transportFailure(err error, timeoutKind *atomic.Int32, attemptErr error) Failure {
	var reason string
	switch timeoutKind.Load() {
	case timeoutFirstToken:
		reason = fmt.Sprintf("first-token timeout after %s", rt.cfg.FirstTokenTimeout)
	case timeoutStreamIdle:
		reason = fmt.Sprintf("stream idle timeout after %s", rt.cfg.StreamIdleTimeout)
	default:
		if attemptErr != nil {
			if errors.Is(attemptErr, context.DeadlineExceeded) {
				reason = "request deadline exceeded"
			} else {
				reason = "request canceled"
			}
		} else {
			reason = truncateReason(err.Error())
		}
	}
	return Failure{Reason: reason}
}

// collectResponse handles non-streaming requests: the full body is read and
// validated before anything is written, so a failure can still rotate.
func (rt *Router) collectResponse(clientCtx context.Context, w http.ResponseWriter, ep Endpoint, resp *http.Response, timer *time.Timer, timeoutKind *atomic.Int32, firstTokenSeen *atomic.Bool, start time.Time) attemptOutcome {
	firstTokenSeen.Store(true)
	timer.Reset(rt.cfg.StreamIdleTimeout)
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var body []byte
	var err error
	if strings.HasPrefix(ct, "text/event-stream") {
		body, err = aggregateSSE(resp.Body, func() { timer.Reset(rt.cfg.StreamIdleTimeout) })
	} else {
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	}
	if err != nil {
		if clientCtx.Err() != nil {
			return attemptOutcome{kind: outcomeClientGone}
		}
		f := rt.transportFailure(err, timeoutKind, nil)
		rt.pool.MarkFailure(ep.ID, time.Now(), f)
		rt.logf("endpoint=%s result=error detail=%q", ep.ID, f.Reason)
		return attemptOutcome{kind: outcomeRetry, failure: f}
	}
	if f, ok := validateCompletion(body); !ok {
		rt.pool.MarkFailure(ep.ID, time.Now(), f)
		rt.logf("endpoint=%s result=invalid detail=%q", ep.ID, f.Reason)
		return attemptOutcome{kind: outcomeRetry, failure: f}
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	setAttributionHeaders(h, ep)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	rt.pool.MarkSuccess(ep.ID, time.Now())
	rt.logf("endpoint=%s result=ok stream=false latency_ms=%d", ep.ID, time.Since(start).Milliseconds())
	return attemptOutcome{kind: outcomeSuccess}
}

func validateCompletion(body []byte) (Failure, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return Failure{StatusCode: http.StatusBadGateway, Reason: "upstream returned invalid JSON: " + truncateReason(err.Error())}, false
	}
	if _, ok := obj["choices"]; ok {
		return Failure{}, true
	}
	if raw, ok := obj["error"]; ok && len(raw) > 0 && string(raw) != "null" {
		return Failure{StatusCode: http.StatusBadGateway, Reason: "upstream error: " + extractErrorMessage(raw)}, false
	}
	return Failure{StatusCode: http.StatusBadGateway, Reason: "upstream response missing choices"}, false
}

type completionMessage struct {
	Role             string `json:"role"`
	Content          string `json:"content"`
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

type completionChoice struct {
	Index        int               `json:"index"`
	Message      completionMessage `json:"message"`
	FinishReason string            `json:"finish_reason"`
}

type completionResponse struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []completionChoice `json:"choices"`
}

type streamChunk struct {
	ID      string `json:"id"`
	Created int64  `json:"created"`
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content          *string `json:"content"`
			ReasoningContent *string `json:"reasoning_content"`
			Reasoning        *string `json:"reasoning"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Error json.RawMessage `json:"error"`
}

// aggregateSSE folds an SSE stream into a single chat.completion object for
// clients that asked for stream:false but hit a provider that streamed anyway.
func aggregateSSE(r io.Reader, onLine func()) ([]byte, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	var out completionResponse
	var content, reasoning strings.Builder
	var finishReason string
	done := false
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 && onLine != nil {
			onLine()
		}
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(trimmed, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if data == "[DONE]" {
					done = true
				} else if data != "" {
					var chunk streamChunk
					if jerr := json.Unmarshal([]byte(data), &chunk); jerr == nil {
						if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
							return nil, fmt.Errorf("upstream stream error: %s", extractErrorMessage(chunk.Error))
						}
						if chunk.ID != "" {
							out.ID = chunk.ID
						}
						if chunk.Model != "" {
							out.Model = chunk.Model
						}
						if chunk.Created != 0 {
							out.Created = chunk.Created
						}
						for _, c := range chunk.Choices {
							if c.Delta.Content != nil {
								content.WriteString(*c.Delta.Content)
							}
							if c.Delta.ReasoningContent != nil {
								reasoning.WriteString(*c.Delta.ReasoningContent)
							}
							if c.Delta.Reasoning != nil {
								reasoning.WriteString(*c.Delta.Reasoning)
							}
							if c.FinishReason != nil && *c.FinishReason != "" {
								finishReason = *c.FinishReason
							}
						}
					}
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				if !done && finishReason == "" && content.Len() == 0 && reasoning.Len() == 0 {
					return nil, errors.New("upstream stream ended before any token")
				}
				break
			}
			return nil, err
		}
	}
	if out.ID == "" {
		out.ID = "chatcmpl-router"
	}
	out.Object = "chat.completion"
	if out.Created == 0 {
		out.Created = time.Now().Unix()
	}
	if finishReason == "" {
		finishReason = "stop"
	}
	out.Choices = []completionChoice{{
		Index: 0,
		Message: completionMessage{
			Role:             "assistant",
			Content:          content.String(),
			ReasoningContent: reasoning.String(),
		},
		FinishReason: finishReason,
	}}
	return json.Marshal(out)
}

// streamResponse relays an upstream SSE stream. Nothing is written to the
// client until the first content token arrives; after that an upstream break
// produces a "stream interrupted" error event instead of a retry.
func (rt *Router) streamResponse(clientCtx context.Context, w http.ResponseWriter, ep Endpoint, resp *http.Response, timer *time.Timer, timeoutKind *atomic.Int32, firstTokenSeen *atomic.Bool, start time.Time) attemptOutcome {
	flusher, _ := w.(http.Flusher)
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.HasPrefix(ct, "text/event-stream") {
		// Some gateways ignore stream=true and answer with one JSON completion.
		firstTokenSeen.Store(true)
		timer.Reset(rt.cfg.StreamIdleTimeout)
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
		if err != nil {
			if clientCtx.Err() != nil {
				return attemptOutcome{kind: outcomeClientGone}
			}
			f := rt.transportFailure(err, timeoutKind, nil)
			rt.pool.MarkFailure(ep.ID, time.Now(), f)
			rt.logf("endpoint=%s result=error detail=%q", ep.ID, f.Reason)
			return attemptOutcome{kind: outcomeRetry, failure: f}
		}
		if f, ok := validateCompletion(b); !ok {
			rt.pool.MarkFailure(ep.ID, time.Now(), f)
			rt.logf("endpoint=%s result=invalid detail=%q", ep.ID, f.Reason)
			return attemptOutcome{kind: outcomeRetry, failure: f}
		}
		startSSE(w, ep)
		writeSSEData(w, flusher, string(b))
		writeSSEDone(w, flusher)
		rt.pool.MarkSuccess(ep.ID, time.Now())
		rt.logf("endpoint=%s result=ok stream=true(non-sse) latency_ms=%d", ep.ID, time.Since(start).Milliseconds())
		return attemptOutcome{kind: outcomeSuccess}
	}

	br := bufio.NewReaderSize(resp.Body, 64*1024)
	emitted := false
	finishSeen := false
	var pending []string

	failBeforeToken := func(reason string) attemptOutcome {
		f := Failure{StatusCode: http.StatusBadGateway, Reason: reason}
		rt.pool.MarkFailure(ep.ID, time.Now(), f)
		rt.logf("endpoint=%s result=failure detail=%q", ep.ID, reason)
		return attemptOutcome{kind: outcomeRetry, failure: f}
	}
	succeed := func(note string) attemptOutcome {
		rt.pool.MarkSuccess(ep.ID, time.Now())
		rt.logf("endpoint=%s result=ok stream=true%s latency_ms=%d", ep.ID, note, time.Since(start).Milliseconds())
		return attemptOutcome{kind: outcomeSuccess}
	}

	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			if firstTokenSeen.Load() {
				timer.Reset(rt.cfg.StreamIdleTimeout)
			} else {
				timer.Reset(rt.cfg.FirstTokenTimeout)
			}
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(trimmed, "data:"):
				data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if data == "[DONE]" {
					if !emitted {
						startSSE(w, ep)
						emitted = true
					}
					for _, ev := range pending {
						_, _ = io.WriteString(w, ev)
					}
					pending = nil
					writeSSEDone(w, flusher)
					return succeed("")
				}
				info := inspectChunk(data)
				if info.hasError {
					if !emitted {
						return failBeforeToken("upstream stream error: " + info.errMsg)
					}
					rt.finishInterrupted(w, ep, flusher, "upstream stream error: "+info.errMsg)
					return attemptOutcome{kind: outcomeInterrupted}
				}
				event := "data: " + data + "\n\n"
				if info.finish {
					finishSeen = true
				}
				if !emitted {
					if info.hasToken {
						firstTokenSeen.Store(true)
						timer.Reset(rt.cfg.StreamIdleTimeout)
						startSSE(w, ep)
						emitted = true
						for _, ev := range pending {
							_, _ = io.WriteString(w, ev)
						}
						pending = nil
						_, _ = io.WriteString(w, event)
						if flusher != nil {
							flusher.Flush()
						}
					} else {
						pending = append(pending, event)
					}
				} else {
					_, _ = io.WriteString(w, event)
					if flusher != nil {
						flusher.Flush()
					}
				}
			case emitted:
				// Forward comments and other SSE fields verbatim once streaming.
				_, _ = io.WriteString(w, ensureNewline(line))
				if flusher != nil && trimmed == "" {
					flusher.Flush()
				}
			case trimmed != "":
				pending = append(pending, ensureNewline(line))
			}
		}

		if err == nil {
			continue
		}
		if err == io.EOF {
			if finishSeen {
				if !emitted {
					startSSE(w, ep)
					emitted = true
				}
				for _, ev := range pending {
					_, _ = io.WriteString(w, ev)
				}
				pending = nil
				writeSSEDone(w, flusher)
				return succeed("(eof-after-finish)")
			}
			if !emitted {
				return failBeforeToken("upstream stream ended before any token was received")
			}
			rt.finishInterrupted(w, ep, flusher, "upstream connection closed before the stream finished")
			return attemptOutcome{kind: outcomeInterrupted}
		}
		if clientCtx.Err() != nil {
			return attemptOutcome{kind: outcomeClientGone}
		}
		if !emitted {
			if timeoutKind.Load() != timeoutNone {
				return failBeforeToken(fmt.Sprintf("timed out waiting for first token after %s", rt.cfg.FirstTokenTimeout))
			}
			return failBeforeToken("stream read error before first token: " + truncateReason(err.Error()))
		}
		detail := "upstream connection lost: " + truncateReason(err.Error())
		if timeoutKind.Load() == timeoutStreamIdle {
			detail = fmt.Sprintf("upstream stream stalled for more than %s", rt.cfg.StreamIdleTimeout)
		} else if timeoutKind.Load() == timeoutFirstToken {
			detail = fmt.Sprintf("upstream timed out after %s", rt.cfg.FirstTokenTimeout)
		}
		rt.finishInterrupted(w, ep, flusher, detail)
		return attemptOutcome{kind: outcomeInterrupted}
	}
}

// finishInterrupted emits a final SSE error event when a stream breaks after
// tokens were already sent to the client. It never retries.
func (rt *Router) finishInterrupted(w http.ResponseWriter, ep Endpoint, flusher http.Flusher, detail string) {
	msg := StreamInterruptedPrefix + ": " + detail
	_, _ = io.WriteString(w, "data: "+streamInterruptedEvent(detail)+"\n\n")
	writeSSEDone(w, flusher)
	rt.pool.MarkFailure(ep.ID, time.Now(), Failure{StatusCode: http.StatusBadGateway, Reason: msg})
	rt.logf("endpoint=%s result=interrupted detail=%q", ep.ID, msg)
}
