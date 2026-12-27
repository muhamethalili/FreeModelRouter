package router

import (
	"math/rand"
	"strconv"
	"strings"
	"testing"
	"time"
)

func poolWithOne(t *testing.T, cfg PoolConfig) *Pool {
	t.Helper()
	ep := Endpoint{ID: "a", Provider: "mock", BaseURL: "http://127.0.0.1:1/v1", ModelID: "m", Auth: AuthNone, Priority: 1}
	return NewPool([]Endpoint{ep}, cfg)
}

func TestPoolRetryAfterIsRespectedAndCapped(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	pool := poolWithOne(t, PoolConfig{
		BaseCooldown:  time.Second,
		MaxCooldown:   10 * time.Second,
		MaxRetryAfter: time.Minute,
		Rand:          rand.New(rand.NewSource(1)),
	})
	pool.MarkFailure("a", now, Failure{StatusCode: 429, RetryAfter: 7 * time.Second, Reason: "HTTP 429: slow down"})
	st := pool.Statuses(now)[0]
	if st.Healthy {
		t.Fatalf("endpoint should be in cooldown")
	}
	if st.CooldownUntil == nil {
		t.Fatalf("cooldown_until not set")
	}
	if got := st.CooldownUntil.Sub(now); got != 7*time.Second {
		t.Fatalf("cooldown = %s, want 7s from Retry-After", got)
	}
	if st.CooldownSeconds != 7 {
		t.Fatalf("cooldown_seconds = %d, want 7", st.CooldownSeconds)
	}
	if len(pool.Candidates(now, 0)) != 0 {
		t.Fatalf("endpoint in cooldown must not be a candidate")
	}
	if len(pool.Candidates(now.Add(7*time.Second), 0)) != 1 {
		t.Fatalf("endpoint should be a candidate once the cooldown elapsed")
	}

	pool.MarkFailure("a", now, Failure{StatusCode: 429, RetryAfter: 10 * time.Minute, Reason: "HTTP 429"})
	st = pool.Statuses(now)[0]
	if got := st.CooldownUntil.Sub(now); got != time.Minute {
		t.Fatalf("cooldown = %s, want it capped at 1m", got)
	}
}

func TestPoolExponentialBackoffWithJitter(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	pool := poolWithOne(t, PoolConfig{
		BaseCooldown:  time.Second,
		MaxCooldown:   8 * time.Second,
		MaxRetryAfter: time.Minute,
		Rand:          rand.New(rand.NewSource(1)),
	})
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second}
	for i, base := range want {
		pool.MarkFailure("a", now, Failure{StatusCode: 500, Reason: "HTTP 500"})
		st := pool.Statuses(now)[0]
		got := st.CooldownUntil.Sub(now)
		lo := time.Duration(float64(base)*0.8) - 5*time.Millisecond
		hi := time.Duration(float64(base)*1.2) + 5*time.Millisecond
		if got < lo || got > hi {
			t.Fatalf("failure %d: cooldown = %s, want within [%s, %s]", i+1, got, lo, hi)
		}
	}
}

func TestPoolDisablesOn401403404(t *testing.T) {
	for _, code := range []int{401, 403, 404} {
		now := time.Now()
		pool := poolWithOne(t, PoolConfig{BaseCooldown: time.Second, MaxCooldown: time.Minute})
		pool.MarkFailure("a", now, Failure{StatusCode: code, Reason: "HTTP " + strconv.Itoa(code)})
		st := pool.Statuses(now)[0]
		if !st.Disabled {
			t.Fatalf("HTTP %d should disable the endpoint", code)
		}
		if st.DisabledReason != "HTTP "+strconv.Itoa(code) {
			t.Fatalf("disabled_reason = %q", st.DisabledReason)
		}
		if len(pool.Candidates(now.Add(24*time.Hour), 0)) != 0 {
			t.Fatalf("disabled endpoint must not be a candidate")
		}
		pool.Reset()
		if len(pool.Candidates(now, 0)) != 1 {
			t.Fatalf("reset should re-enable the endpoint")
		}
	}
}

func TestPoolSuccessClearsCooldownAndFailures(t *testing.T) {
	now := time.Now()
	pool := poolWithOne(t, PoolConfig{})
	pool.MarkFailure("a", now, Failure{StatusCode: 503, Reason: "HTTP 503"})
	pool.MarkSuccess("a", now.Add(time.Second))
	st := pool.Statuses(now.Add(time.Second))[0]
	if !st.Healthy || st.ConsecutiveFailures != 0 {
		t.Fatalf("success should clear failures and cooldown: %+v", st)
	}
	if st.LastSuccess == nil {
		t.Fatalf("last_success not set")
	}
	if !strings.Contains(st.LastError, "503") {
		t.Fatalf("last_error should stay visible, got %q", st.LastError)
	}
}

func TestPoolOrdersByPriorityAndCapsCandidates(t *testing.T) {
	eps := []Endpoint{
		{ID: "low", BaseURL: "http://x/v1", ModelID: "m1", Priority: 1},
		{ID: "high", BaseURL: "http://x/v1", ModelID: "m2", Priority: 10},
		{ID: "mid", BaseURL: "http://x/v1", ModelID: "m3", Priority: 5},
	}
	pool := NewPool(eps, PoolConfig{})
	cands := pool.Candidates(time.Now(), 0)
	order := make([]string, 0, len(cands))
	for _, c := range cands {
		order = append(order, c.ID)
	}
	if strings.Join(order, ",") != "high,mid,low" {
		t.Fatalf("order = %v, want high,mid,low", order)
	}
	capped := pool.Candidates(time.Now(), 2)
	if len(capped) != 2 || capped[0].ID != "high" || capped[1].ID != "mid" {
		t.Fatalf("capped candidates = %+v", capped)
	}
	if got := pool.Candidates(time.Now(), 1); len(got) != 1 {
		t.Fatalf("limit 1 returned %d candidates", len(got))
	}
}

func TestPoolSkipsIncompleteEndpoints(t *testing.T) {
	pool := NewPool([]Endpoint{
		{ID: "", BaseURL: "http://x/v1", ModelID: "m"},
		{ID: "ok", BaseURL: "http://x/v1", ModelID: "m"},
	}, PoolConfig{})
	if got := len(pool.Candidates(time.Now(), 0)); got != 1 {
		t.Fatalf("candidates = %d, want 1", got)
	}
}
