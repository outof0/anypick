package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Recorded shape of Claude Code /usage: the Fable window exists only in
// limits[], and percent is USED (the UI shows its complement).
const claudeQuotaFixture = `{"five_hour":{"utilization":46,"resets_at":"2026-10-16T17:40:00.221692+00:00"},"seven_day":{"utilization":66},"seven_day_opus":null,"limits":[{"kind":"session","group":"session","percent":46,"resets_at":"2026-10-16T17:40:00.221692+00:00"},{"kind":"weekly_all","group":"weekly","percent":66},{"kind":"weekly_scoped","group":"weekly","percent":42,"resets_at":"2026-10-16T20:00:00.221882+00:00","scope":{"model":{"display_name":"Fable"}}}]}`

func TestClaudeQuotaUsesEveryNativeWindowWithoutDuplicates(t *testing.T) {
	usage, err := parseClaudeUsage([]byte(claudeQuotaFixture))
	if err != nil || usage == nil || len(usage.Windows) != 3 {
		t.Fatalf("usage=%+v err=%v", usage, err)
	}
	for i, want := range []struct {
		label              string
		remaining, seconds int
	}{{"5h", 54, 18000}, {"Weekly", 34, 604800}, {"Fable · Weekly", 58, 604800}} {
		got := usage.Windows[i]
		if got.Label != want.label || got.RemainingPercent != want.remaining || got.LimitWindowSeconds == nil || *got.LimitWindowSeconds != want.seconds {
			t.Fatalf("window %d = %+v", i, got)
		}
	}
	if usage.Windows[0].ResetsAtMs == nil || usage.Windows[2].ResetsAtMs == nil {
		t.Fatal("reset instants were lost")
	}
}

func TestClaudeQuotaLegacyPartialAndMalformedWindows(t *testing.T) {
	u, err := parseClaudeUsage([]byte(`{"limits":[{"kind":"session","percent":0},{"kind":"weekly_scoped","percent":"invalid","scope":{"model":{"display_name":"Fable"}}}],"five_hour":{"utilization":20},"seven_day":{"utilization":100},"seven_day_fable":{"utilization":40},"seven_day_opus":{"utilization":null}}`))
	if err != nil || u == nil || len(u.Windows) != 3 {
		t.Fatalf("usage=%+v err=%v", u, err)
	}
	if u.Windows[0].RemainingPercent != 100 || u.Windows[1].RemainingPercent != 0 || u.Windows[2].RemainingPercent != 60 {
		t.Fatalf("wrong complements: %+v", u.Windows)
	}
	for _, raw := range []string{`{}`, `{"five_hour":null}`, `{"limits":[{"kind":"weekly_scoped","percent":5}]}`} {
		if u, err := parseClaudeUsage([]byte(raw)); err != nil || u != nil {
			t.Fatalf("%s -> %+v %v", raw, u, err)
		}
	}
}

func TestClaudeLiveUsageReadsCredentialWithoutWritingOrLeaking(t *testing.T) {
	t.Setenv("ANYPICK_CLAUDE_NO_KEYCHAIN", "1")
	home := t.TempDir()
	path := filepath.Join(home, ".claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	before := `{"claudeAiOauth":{"accessToken":"test-secret","scopes":["user:profile"]}}`
	if err := os.WriteFile(path, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANYPICK_CLAUDE_CREDENTIALS_PATH", path)
	status := 200
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-secret" || r.Header.Get("anthropic-beta") != "oauth-2025-04-20" {
			t.Error("missing native OAuth headers")
		}
		w.WriteHeader(status)
		if status == 200 {
			_, _ = w.Write([]byte(claudeQuotaFixture))
		} else {
			_, _ = w.Write([]byte("test-secret private vendor body"))
		}
	}))
	defer server.Close()
	t.Setenv("ANYPICK_CLAUDE_USAGE_ENDPOINT", server.URL)
	p := newClaude(home)
	if usage, err := p.LiveUsage(context.Background()); err != nil || usage == nil || len(usage.Windows) != 3 {
		t.Fatalf("usage=%+v err=%v", usage, err)
	}
	status = 429
	p = newClaude(home)
	if _, err := p.LiveUsage(context.Background()); err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "vendor") {
		t.Fatalf("error leaked or absent: %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != before {
		t.Fatal("quota polling changed login")
	}
	t.Setenv("ANYPICK_CLAUDE_USAGE_ENDPOINT", "https://other.example/usage")
	if _, err := p.LiveUsage(context.Background()); err == nil {
		t.Fatal("non-loopback override accepted")
	}
}

func TestClaudeQuotaDistinguishesRenewalFromSignIn(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	t.Setenv("ANYPICK_CLAUDE_USAGE_ENDPOINT", server.URL)
	for _, tc := range []struct {
		oauth    string
		want     error
		wantHTTP bool
	}{
		{`"expiresAt":1,"refreshToken":"refresh"`, ErrQuotaRenewalRequired, false},
		{`"expiresAt":1,"refreshToken":"refresh","refreshTokenExpiresAt":1`, ErrQuotaLoginRequired, false},
		{`"refreshToken":"refresh"`, ErrQuotaRenewalRequired, true},
		{`"refreshToken":""`, ErrQuotaLoginRequired, true},
	} {
		before := requests.Load()
		raw := `{"claudeAiOauth":{"accessToken":"fixture","scopes":["user:profile"],` + tc.oauth + `}}`
		if _, err := claudeUsageFromCredential(context.Background(), raw); !errors.Is(err, tc.want) {
			t.Fatalf("quota error = %v, want %v", err, tc.want)
		}
		if (requests.Load() > before) != tc.wantHTTP {
			t.Errorf("quota HTTP request did not match the expected expiry path for %v", tc.want)
		}
	}
}

func TestClaudeQuotaSharesRecentReadingsAndBacksOffAfter429(t *testing.T) {
	var requests atomic.Int32
	var rateLimitAll atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if rateLimitAll.Load() || r.Header.Get("Authorization") == "Bearer limited" {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":30}}`))
	}))
	defer server.Close()
	t.Setenv("ANYPICK_CLAUDE_USAGE_ENDPOINT", server.URL)
	p := newClaude(t.TempDir())
	const limited = `{"claudeAiOauth":{"accessToken":"limited","scopes":["user:profile"]}}`
	const available = `{"claudeAiOauth":{"accessToken":"available","scopes":["user:profile"]}}`
	ctx := context.Background()
	for range 2 {
		if _, err := p.cachedQuota(ctx, limited); !errors.Is(err, ErrQuotaRateLimited) {
			t.Fatalf("quota rate limit = %v", err)
		}
	}
	first, err := p.cachedQuota(ctx, available)
	if err != nil || first == nil || first.FetchedAtMs <= 0 {
		t.Fatalf("successful quota = %+v, error = %v", first, err)
	}
	second, err := p.cachedQuota(ctx, available)
	if err != nil || second == nil || first.FetchedAtMs != second.FetchedAtMs || requests.Load() != 2 {
		t.Fatalf("cached quota did not preserve the reading: requests = %d, error = %v", requests.Load(), err)
	}
	rateLimitAll.Store(true)
	p.quota.mu.Lock()
	for key, entry := range p.quota.entries {
		if entry.usage != nil {
			entry.until = time.Now().Add(-time.Second)
			p.quota.entries[key] = entry
		}
	}
	p.quota.mu.Unlock()
	for range 2 {
		last, err := p.cachedQuota(ctx, available)
		if !errors.Is(err, ErrQuotaRateLimited) || last == nil || last.FetchedAtMs != first.FetchedAtMs {
			t.Fatalf("expected previous reading during the cooldown, got %+v, %v", last, err)
		}
	}
	if requests.Load() != 3 {
		t.Fatalf("requests = %d, want 3", requests.Load())
	}
}

func TestClaudeQuotaCacheExpiresAtUpcomingReset(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	at := func(offset time.Duration) *float64 {
		ms := float64(now.Add(offset).UnixMilli())
		return &ms
	}
	usage := &LiveUsage{Windows: []UsageWindow{
		{ResetsAtMs: at(-time.Second)},
		{},
		{ResetsAtMs: at(45 * time.Second)},
		{ResetsAtMs: at(15 * time.Second)},
		{ResetsAtMs: at(time.Hour)},
	}}
	if got := claudeQuotaCacheUntil(now, usage); !got.Equal(now.Add(15 * time.Second)) {
		t.Fatalf("cache expires at %s; want the first upcoming reset", got)
	}
	usage.Windows = usage.Windows[:2]
	if got := claudeQuotaCacheUntil(now, usage); !got.Equal(now.Add(time.Minute)) {
		t.Fatalf("cache expires at %s; want normal TTL for already-passed reset", got)
	}
}
