package ledger

import (
	"math"
	"math/rand"
	"net/http"
	"testing"
	"time"
)

// sim models one account whose real usage rate is known, so tests can compare the
// ledger's estimates with the truth.
type sim struct {
	t        *testing.T
	ledger   *Ledger
	rate     float64 // true percentage points per cost unit
	quantum  float64
	resetAt  int64
	used     float64 // true utilization
	now      time.Time
	herTruth float64 // true percentage points used by the limited key
}

func newSim(t *testing.T, rate float64) *sim {
	start := time.Unix(1_800_000_000, 0)
	return &sim{
		t:       t,
		ledger:  New(Settings{Lookback: 14 * 24 * time.Hour, Settle: 30 * time.Second, MinSteps: 5}, nil),
		rate:    rate,
		quantum: 1,
		resetAt: start.Add(7 * 24 * time.Hour).Unix(),
		now:     start,
	}
}

// request runs a proxy request. Upstream reports utilization at the start of the
// response, before counting the request itself, and rounds it down to the quantum.
func (s *sim) request(key string, cost float64, duration time.Duration) {
	start := s.now
	reported := math.Floor(s.used/s.quantum) * s.quantum
	s.now = s.now.Add(duration)
	s.used += cost * s.rate
	if key != "" {
		s.herTruth += cost * s.rate
	}
	s.ledger.Record(Usage{
		Auth:  "claude-account",
		Key:   key,
		Start: start,
		End:   s.now,
		Cost:  cost,
		Windows: []Window{{
			Name: "7d", Percent: reported, Quantum: s.quantum, ResetAt: s.resetAt, Length: 7 * 24 * time.Hour,
		}},
	})
	s.now = s.now.Add(time.Minute)
}

// outside spends usage outside the proxy, which only shows up in later readings.
func (s *sim) outside(percent float64) {
	s.used += percent
	s.now = s.now.Add(time.Minute)
}

func (s *sim) share(key string) Share {
	shares := s.ledger.Shares(key, "claude-account", s.now)
	if len(shares) != 1 {
		s.t.Fatalf("shares = %+v, want one", shares)
	}
	return shares[0]
}

func TestRateIsAnUpperBoundThatConverges(t *testing.T) {
	s := newSim(t, 0.0001)
	random := rand.New(rand.NewSource(1))
	// Busy hours with heavy outside use, then a quiet stretch where only the proxy runs.
	for hour := 0; hour < 20; hour++ {
		for i := 0; i < 10; i++ {
			s.request("", 2000+random.Float64()*4000, 20*time.Second)
			s.outside(0.3)
		}
	}
	for i := 0; i < 300; i++ {
		s.request("", 2000+random.Float64()*4000, 20*time.Second)
	}
	rate := s.ledger.Rate("claude-account", "7d", s.now)
	if rate < s.rate {
		t.Fatalf("rate %.8f is below the true rate %.8f", rate, s.rate)
	}
	if rate > s.rate*1.05 {
		t.Fatalf("rate %.8f is more than 5%% above the true rate %.8f", rate, s.rate)
	}
}

func TestOutsideUseIsNotChargedToTheLimitedKey(t *testing.T) {
	s := newSim(t, 0.0001)
	random := rand.New(rand.NewSource(2))
	for i := 0; i < 400; i++ {
		s.request("", 2000+random.Float64()*4000, 20*time.Second)
	}
	for i := 0; i < 100; i++ {
		s.request("her", 3000, 20*time.Second)
		// Richard uses the subscription heavily outside the proxy at the same time.
		s.outside(0.2)
	}
	share := s.share("her")
	if !share.Calibrated {
		t.Fatal("share is not calibrated")
	}
	if share.Percent < s.herTruth {
		t.Fatalf("share %.2f%% is below her true use %.2f%%", share.Percent, s.herTruth)
	}
	if share.Percent > s.herTruth*1.1 {
		t.Fatalf("share %.2f%% is more than 10%% above her true use %.2f%%; outside use leaked in", share.Percent, s.herTruth)
	}
	if share.Total < 45 {
		t.Fatalf("total %.0f%% should include the outside use", share.Total)
	}
}

func TestWithoutQuietTimeTheKeyIsOverchargedNotUndercharged(t *testing.T) {
	s := newSim(t, 0.0001)
	for i := 0; i < 200; i++ {
		s.request("her", 3000, 20*time.Second)
		s.outside(0.1)
	}
	share := s.share("her")
	if share.Percent < s.herTruth {
		t.Fatalf("share %.2f%% is below her true use %.2f%%", share.Percent, s.herTruth)
	}
}

func TestSmallDeltasDoNotCalibrate(t *testing.T) {
	s := newSim(t, 0.0001)
	// 40 requests of 1000 units use 4% of the window, below the 5 steps a rate needs.
	for i := 0; i < 40; i++ {
		s.request("her", 1000, 20*time.Second)
	}
	if share := s.share("her"); share.Calibrated {
		t.Fatalf("calibrated on a 4-step delta: %+v", share)
	}
	if exhausted := s.ledger.Exhausted("her", "claude-account", s.now, func(string) float64 { return 1 }); len(exhausted) > 0 {
		t.Fatal("an uncalibrated window must not block")
	}
}

func TestExhaustedAtCap(t *testing.T) {
	s := newSim(t, 0.0001)
	for i := 0; i < 300; i++ {
		s.request("", 4000, 20*time.Second)
	}
	capFor := func(string) float64 { return 5 }
	for i := 0; i < 200; i++ {
		if exhausted := s.ledger.Exhausted("her", "claude-account", s.now, capFor); len(exhausted) > 0 {
			if s.herTruth < 4.5 {
				t.Fatalf("blocked at a true use of %.2f%%, cap 5%%", s.herTruth)
			}
			return
		}
		s.request("her", 3000, 20*time.Second)
	}
	t.Fatalf("never blocked; true use %.2f%%", s.herTruth)
}

func TestNewCycleResetsTheShare(t *testing.T) {
	s := newSim(t, 0.0001)
	for i := 0; i < 50; i++ {
		s.request("", 4000, 20*time.Second)
		s.request("her", 4000, 20*time.Second)
	}
	if s.share("her").Percent == 0 {
		t.Fatal("share is zero before the reset")
	}
	s.now = time.Unix(s.resetAt, 0).Add(time.Minute)
	s.resetAt += 7 * 24 * 3600
	s.used = 0
	s.request("", 4000, 20*time.Second)
	share := s.share("her")
	if share.Percent != 0 {
		t.Fatalf("share after reset = %.2f%%, want 0", share.Percent)
	}
	if !share.Calibrated {
		t.Fatal("the rate learned in the last cycle should carry over")
	}
}

func TestAccountsWithoutWindowsAreIgnored(t *testing.T) {
	l := New(Settings{Lookback: time.Hour}, nil)
	l.Record(Usage{Auth: "api-key", Key: "her", Start: time.Unix(1, 0), End: time.Unix(2, 0), Cost: 100})
	if len(l.Auths()) != 0 {
		t.Fatalf("auths = %v, want none", l.Auths())
	}
}

func TestParseClaudeWindows(t *testing.T) {
	headers := http.Header{}
	headers.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.17")
	headers.Set("Anthropic-Ratelimit-Unified-7d-Reset", "1796086800")
	headers.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.4")
	headers.Set("Anthropic-Ratelimit-Unified-5h-Reset", "1796000000")
	headers.Set("Anthropic-Ratelimit-Unified-Status", "allowed")
	windows := byName(ParseWindows(headers, time.Time{}))
	if len(windows) != 2 {
		t.Fatalf("windows = %+v", windows)
	}
	week := windows["7d"]
	if math.Abs(week.Percent-17) > 1e-9 || week.Quantum != 1 || week.ResetAt != 1796086800 || week.Length != 7*24*time.Hour {
		t.Fatalf("7d = %+v", week)
	}
	if math.Abs(windows["5h"].Percent-40) > 1e-9 || windows["5h"].Length != 5*time.Hour {
		t.Fatalf("5h = %+v", windows["5h"])
	}
}

func TestParseCodexWindows(t *testing.T) {
	headers := http.Header{}
	headers.Set("X-Codex-Primary-Used-Percent", "25")
	headers.Set("X-Codex-Primary-Window-Minutes", "10080")
	headers.Set("X-Codex-Primary-Reset-At", "1796021132")
	headers.Set("X-Codex-Secondary-Used-Percent", "0")
	headers.Set("X-Codex-Secondary-Window-Minutes", "0")
	headers.Set("X-Codex-Secondary-Reset-At", "")
	windows := byName(ParseWindows(headers, time.Unix(1795984885, 0)))
	if len(windows) != 1 {
		t.Fatalf("windows = %+v", windows)
	}
	week := windows["7d"]
	if week.Percent != 25 || week.Quantum != 1 || week.ResetAt != 1796021132 || week.Length != 7*24*time.Hour {
		t.Fatalf("7d = %+v", week)
	}
}

func TestCost(t *testing.T) {
	tokens := Tokens{Input: 100, Output: 10, CacheRead: 1000, CacheCreation: 40}
	if got := Cost("claude", "claude-opus-5-5", tokens, DefaultModelWeights); got != 5*(100+50+100+50) {
		t.Fatalf("claude cost = %v", got)
	}
	openai := Tokens{Input: 1100, Output: 10, CacheRead: 1000}
	if got := Cost("codex", "gpt-6.1-sol", openai, DefaultModelWeights); got != 100+100+80 {
		t.Fatalf("codex cost = %v", got)
	}
	if got := ModelWeight("claude-opus-5-5", map[string]float64{"opus": 5, "opus-5-5": 4}); got != 4 {
		t.Fatalf("longest key should win, got %v", got)
	}
}

func byName(windows []Window) map[string]Window {
	out := map[string]Window{}
	for _, window := range windows {
		out[window.Name] = window
	}
	return out
}
