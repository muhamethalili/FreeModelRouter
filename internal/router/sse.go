package router

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// inspectChunk looks at one SSE data payload and reports whether it carries a
// user-visible token, a terminal finish reason, or an inline error.
type chunkInfo struct {
	hasToken bool
	finish   bool
	hasError bool
	errMsg   string
}

func inspectChunk(data string) chunkInfo {
	var raw struct {
		Choices []struct {
			Delta        map[string]json.RawMessage `json:"delta"`
			FinishReason json.RawMessage            `json:"finish_reason"`
		} `json:"choices"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &raw); err != nil {
		return chunkInfo{}
	}
	var info chunkInfo
	if len(raw.Error) > 0 && string(raw.Error) != "null" {
		info.hasError = true
		info.errMsg = extractErrorMessage(raw.Error)
	}
	for _, c := range raw.Choices {
		fr := strings.TrimSpace(string(c.FinishReason))
		if fr != "" && fr != "null" && fr != `""` {
			info.finish = true
		}
		for _, key := range []string{"content", "reasoning", "reasoning_content"} {
			if v, ok := c.Delta[key]; ok {
				var s string
				if json.Unmarshal(v, &s) == nil && s != "" {
					info.hasToken = true
				}
			}
		}
		for _, key := range []string{"tool_calls", "function_call"} {
			if v, ok := c.Delta[key]; ok {
				t := strings.TrimSpace(string(v))
				if t != "" && t != "null" && t != "[]" && t != "{}" {
					info.hasToken = true
				}
			}
		}
	}
	return info
}

// extractErrorMessage pulls a readable message out of an upstream error value.
func extractErrorMessage(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return sanitizeSnippet(s)
	}
	var obj struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		msg := obj.Message
		if msg == "" {
			msg = obj.Type
		}
		if msg != "" {
			return sanitizeSnippet(msg)
		}
	}
	return sanitizeSnippet(string(raw))
}

// parseRetryAfter reads Retry-After (seconds or HTTP date) and the
// Retry-After-Ms variant some gateways send.
func parseRetryAfter(h http.Header, now time.Time) time.Duration {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if secs, err := strconv.Atoi(v); err == nil {
			if secs <= 0 {
				return 0
			}
			return time.Duration(secs) * time.Second
		}
		if t, err := http.ParseTime(v); err == nil {
			d := t.Sub(now)
			if d <= 0 {
				return 0
			}
			return d
		}
	}
	if v := strings.TrimSpace(h.Get("Retry-After-Ms")); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return 0
}

func endpointURL(base string) string {
	return strings.TrimRight(base, "/") + "/chat/completions"
}

func sanitizeSnippet(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "(empty body)"
	}
	r := []rune(s)
	if len(r) > maxErrorSnippet {
		s = string(r[:maxErrorSnippet]) + "..."
	}
	return s
}

func truncateReason(s string) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > maxErrorSnippet {
		return string(r[:maxErrorSnippet]) + "..."
	}
	return string(r)
}

func readSnippet(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 4096))
	return sanitizeSnippet(string(b))
}

func setAttributionHeaders(h http.Header, ep Endpoint) {
	h.Set("X-Router-Endpoint", ep.ID)
	h.Set("X-Router-Provider", ep.Provider)
	h.Set("X-Router-Model", ep.ModelID)
}

func startSSE(w http.ResponseWriter, ep Endpoint) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	setAttributionHeaders(h, ep)
	w.WriteHeader(http.StatusOK)
}

func writeSSEData(w io.Writer, flusher http.Flusher, data string) {
	_, _ = io.WriteString(w, "data: "+data+"\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func writeSSEDone(w io.Writer, flusher http.Flusher) {
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func ensureNewline(s string) string {
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

const streamInterruptedType = "stream_interrupted"

// streamInterruptedEvent is the SSE error payload sent when an upstream
// breaks after tokens were already forwarded to the client.
func streamInterruptedEvent(detail string) string {
	payload, err := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": fmt.Sprintf("%s: %s", StreamInterruptedPrefix, detail),
			"type":    streamInterruptedType,
			"code":    streamInterruptedType,
		},
	})
	if err != nil {
		return fmt.Sprintf(`{"error":{"message":"%s","type":"%s","code":"%s"}}`, StreamInterruptedPrefix, streamInterruptedType, streamInterruptedType)
	}
	return string(payload)
}
