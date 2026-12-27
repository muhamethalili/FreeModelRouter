// Package router implements the keyless, OpenAI-compatible chat router:
// a pool of upstream endpoints with health tracking and rotation on failure.
package router

import (
	"fmt"
	"math"
	"math/rand"
	"sort"
	"sync"
	"time"
)

// AuthKind describes how a pooled endpoint authenticates to its upstream.
type AuthKind string

const (
	// AuthNone marks a keyless, anonymous endpoint.
	AuthNone AuthKind = "none"
	// AuthUserKey marks an endpoint that uses the operator's own API key.
	AuthUserKey AuthKind = "user_key"
)

// UserEndpointID is the pool ID of the optional user-keyed endpoint.
const UserEndpointID = "user-key"

// Endpoint is one upstream OpenAI-compatible chat completions target.
type Endpoint struct {
	ID         string    `json:"id"`
	Provider   string    `json:"provider"`
	BaseURL    string    `json:"base_url"`
	ModelID    string    `json:"model_id"`
	Auth       AuthKind  `json:"auth"`
	APIKey     string    `json:"-"` // never serialized, never logged
	Priority   int       `json:"priority"`
	VerifiedAt time.Time `json:"verified_at"`
	Notes      string    `json:"notes,omitempty"`
}

// Failure describes why an endpoint attempt failed.
type Failure struct {
	StatusCode int           // HTTP status, or 0 for transport/timeout errors
	RetryAfter time.Duration // parsed Retry-After, zero when absent
	Reason     string        // short, secret-free description
}

// EndpointStatus is the public, serializable view of an endpoint's health.
type EndpointStatus struct {
	ID                  string     `json:"id"`
	Provider            string     `json:"provider"`
	BaseURL             string     `json:"base_url"`
	ModelID             string     `json:"model_id"`
	Auth                AuthKind   `json:"auth"`
	Priority            int        `json:"priority"`
	VerifiedAt          time.Time  `json:"verified_at"`
	Healthy             bool       `json:"healthy"`
	LastSuccess         *time.Time `json:"last_success,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	LastErrorAt         *time.Time `json:"last_error_at,omitempty"`
	CooldownUntil       *time.Time `json:"cooldown_until,omitempty"`
	CooldownRemaining   string     `json:"cooldown_remaining,omitempty"`
	CooldownSeconds     int        `json:"cooldown_seconds"`
	Disabled            bool       `json:"disabled"`
	DisabledReason      string     `json:"disabled_reason,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
}

type poolEntry struct {
	ep             Endpoint
	lastSuccess    time.Time
	lastError      string
	lastErrorAt    time.Time
	cooldownUntil  time.Time
	disabled       bool
	disabledReason string
	failures       int
}

// PoolConfig bounds the health state machine.
type PoolConfig struct {
	BaseCooldown  time.Duration
	MaxCooldown   time.Duration
	MaxRetryAfter time.Duration
	Rand          *rand.Rand // optional; used for deterministic tests
}

// Pool holds the ordered endpoint set and its health state.
type Pool struct {
	mu      sync.Mutex
	entries []*poolEntry
	cfg     PoolConfig
	rng     *rand.Rand
}

// NewPool builds a pool from endpoints. Entries without an ID, base URL or
// model ID are skipped. Entries are ordered by priority, highest first.
func NewPool(endpoints []Endpoint, cfg PoolConfig) *Pool {
	if cfg.BaseCooldown <= 0 {
		cfg.BaseCooldown = 2 * time.Second
	}
	if cfg.MaxCooldown <= 0 {
		cfg.MaxCooldown = 60 * time.Second
	}
	if cfg.MaxCooldown < cfg.BaseCooldown {
		cfg.MaxCooldown = cfg.BaseCooldown
	}
	if cfg.MaxRetryAfter <= 0 {
		cfg.MaxRetryAfter = 30 * time.Minute
	}
	p := &Pool{cfg: cfg}
	if cfg.Rand != nil {
		p.rng = cfg.Rand
	} else {
		p.rng = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	for _, ep := range endpoints {
		if ep.ID == "" || ep.BaseURL == "" || ep.ModelID == "" {
			continue
		}
		if ep.Auth == "" {
			ep.Auth = AuthNone
		}
		p.entries = append(p.entries, &poolEntry{ep: ep})
	}
	p.sortLocked()
	return p
}

func (p *Pool) sortLocked() {
	sort.SliceStable(p.entries, func(i, j int) bool {
		return p.entries[i].ep.Priority > p.entries[j].ep.Priority
	})
}

func (p *Pool) findLocked(id string) *poolEntry {
	for _, e := range p.entries {
		if e.ep.ID == id {
			return e
		}
	}
	return nil
}

// Candidates returns the healthy endpoints ordered by priority (highest
// first), capped at limit (limit <= 0 means no cap). Disabled endpoints and
// endpoints still in cooldown are skipped.
func (p *Pool) Candidates(now time.Time, limit int) []Endpoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Endpoint, 0, len(p.entries))
	for _, e := range p.entries {
		if e.disabled {
			continue
		}
		if !e.cooldownUntil.IsZero() && now.Before(e.cooldownUntil) {
			continue
		}
		out = append(out, e.ep)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// MarkSuccess records a successful completion from an endpoint and clears its
// cooldown and failure streak.
func (p *Pool) MarkSuccess(id string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.findLocked(id); e != nil {
		e.lastSuccess = now
		e.failures = 0
		e.cooldownUntil = time.Time{}
	}
}

// isDisablingStatus reports the statuses that disable an endpoint outright.
func isDisablingStatus(code int) bool {
	return code == 401 || code == 403 || code == 404
}

// MarkFailure records a failed attempt. 401/403/404 disable the endpoint;
// every other failure puts it in cooldown. Retry-After is respected and
// capped at MaxRetryAfter; otherwise the cooldown grows exponentially with
// jitter, capped at MaxCooldown.
func (p *Pool) MarkFailure(id string, now time.Time, f Failure) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.findLocked(id)
	if e == nil {
		return
	}
	if f.Reason != "" {
		e.lastError = f.Reason
		e.lastErrorAt = now
	}
	e.failures++
	if isDisablingStatus(f.StatusCode) {
		e.disabled = true
		e.disabledReason = fmt.Sprintf("HTTP %d", f.StatusCode)
		e.cooldownUntil = time.Time{}
		return
	}
	var d time.Duration
	if f.RetryAfter > 0 {
		d = f.RetryAfter
		if d > p.cfg.MaxRetryAfter {
			d = p.cfg.MaxRetryAfter
		}
	} else {
		shift := e.failures - 1
		if shift < 0 {
			shift = 0
		}
		if shift > 20 {
			shift = 20
		}
		d = p.cfg.BaseCooldown * time.Duration(int64(1)<<uint(shift))
		if d <= 0 || d > p.cfg.MaxCooldown {
			d = p.cfg.MaxCooldown
		}
		// +/-20% jitter so endpoints that failed together do not retry in lockstep.
		factor := 0.8 + 0.4*p.rng.Float64()
		d = time.Duration(float64(d) * factor)
		if d > p.cfg.MaxCooldown {
			d = p.cfg.MaxCooldown
		}
		if d < time.Millisecond {
			d = time.Millisecond
		}
	}
	e.cooldownUntil = now.Add(d)
}

// Reset clears every cooldown and disable flag. Last success and last error
// stay visible for diagnostics.
func (p *Pool) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range p.entries {
		e.cooldownUntil = time.Time{}
		e.disabled = false
		e.disabledReason = ""
		e.failures = 0
	}
}

// SetUserEndpoint replaces (or, with nil, removes) the optional user-keyed
// endpoint. User-keyed endpoints sort ahead of keyless ones by priority.
func (p *Pool) SetUserEndpoint(ep *Endpoint) {
	p.mu.Lock()
	defer p.mu.Unlock()
	kept := p.entries[:0]
	for _, e := range p.entries {
		if e.ep.Auth == AuthUserKey {
			continue
		}
		kept = append(kept, e)
	}
	p.entries = kept
	if ep != nil {
		u := *ep
		u.Auth = AuthUserKey
		u.ID = UserEndpointID
		if u.Provider == "" {
			u.Provider = "User key"
		}
		if u.Priority <= 0 {
			u.Priority = 100
		}
		p.entries = append(p.entries, &poolEntry{ep: u})
	}
	p.sortLocked()
}

// Statuses returns a snapshot of every endpoint's health, without API keys.
func (p *Pool) Statuses(now time.Time) []EndpointStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]EndpointStatus, 0, len(p.entries))
	for _, e := range p.entries {
		st := EndpointStatus{
			ID:                  e.ep.ID,
			Provider:            e.ep.Provider,
			BaseURL:             e.ep.BaseURL,
			ModelID:             e.ep.ModelID,
			Auth:                e.ep.Auth,
			Priority:            e.ep.Priority,
			VerifiedAt:          e.ep.VerifiedAt,
			LastError:           e.lastError,
			Disabled:            e.disabled,
			DisabledReason:      e.disabledReason,
			ConsecutiveFailures: e.failures,
		}
		if !e.lastSuccess.IsZero() {
			t := e.lastSuccess
			st.LastSuccess = &t
		}
		if !e.lastErrorAt.IsZero() {
			t := e.lastErrorAt
			st.LastErrorAt = &t
		}
		var remaining time.Duration
		if !e.cooldownUntil.IsZero() && now.Before(e.cooldownUntil) {
			remaining = e.cooldownUntil.Sub(now)
		}
		if remaining > 0 {
			t := e.cooldownUntil
			st.CooldownUntil = &t
			st.CooldownSeconds = int(math.Ceil(remaining.Seconds()))
			st.CooldownRemaining = fmt.Sprintf("%ds", st.CooldownSeconds)
		}
		st.Healthy = !e.disabled && remaining == 0
		out = append(out, st)
	}
	return out
}
