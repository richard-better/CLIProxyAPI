package ledger

import (
	"math"
	"math/rand"
	"net/http"
	"testing"
	"time"
)

// sim models one account whose true usage is known, so tests can compare the ledger's
// shares with the truth. Upstream counts a request when it finishes, reports the
// utilization rounded down to the quantum, and takes the reading when the request starts.
type sim struct {
	t       *testing.T
	ledger  *Ledger
	rate    float64 // true percentage points per cost unit
	resetAt int64
	used    float64 // true utilization
	outside float64 // true use outside the proxy
	truth   map[string]float64
	now     time.Time
}

func newSim(t *testing.T) *sim {
	start := time.Unix(1_800_000_000, 0)
	return &sim{
		t:       t,
		ledger:  New(Settings{Lookback: 14 * 24 * time.Hour, Settle: 30 * time.Second, MaxIdle: 5 * time.Minute}, nil),
		rate:    0.0001,
		resetAt: start.Add(7 * 24 * time.Hour).Unix(),
		truth:   map[string]float64{},
		now:     start,
	}
}

func (s *sim) record(key string, cost float64, start, end time.Time) {
	s.ledger.Record(Usage{
		Auth:  "claude-account",
		Key:   key,
		Start: start,
		End:   end,
		Cost:  cost,
		Windows: []Window{{
			Name: "7d", Percent: math.Floor(s.used), Quantum: 1, ResetAt: s.resetAt, Length: 7 * 24 * time.Hour,
		}},
	})
}

// request runs a proxy request, then waits a minute.
func (s *sim) request(key string, cost float64) {
	start := s.now
	reported := math.Floor(s.used)
	s.now = s.now.Add(20 * time.Second)
	s.used += cost * s.rate
	s.truth[key] += cost * s.rate
	s.ledger.Record(Usage{
		Auth: "claude-account", Key: key, Start: start, End: s.now, Cost: cost,
		Windows: []Window{{Name: "7d", Percent: reported, Quantum: 1, ResetAt: s.resetAt, Length: 7 * 24 * time.Hour}},
	})
	s.now = s.now.Add(time.Minute)
}

// session runs requests that alternate between keys.
func (s *sim) session(random *rand.Rand, count int, keys ...string) {
	for i := 0; i < count; i++ {
		s.request(keys[i%len(keys)], 2000+random.Float64()*4000)
	}
}

// away spends time with use outside the proxy, which shows up in later readings only.
func (s *sim) away(d time.Duration, percent float64) {
	s.used += percent
	s.outside += percent
	s.now = s.now.Add(d)
}

func (s *sim) share(key string) Share {
	shares := s.ledger.Shares(key, "claude-account", s.now)
	if len(shares) != 1 {
		s.t.Fatalf("shares = %+v, want one", shares)
	}
	return shares[0]
}

func within(t *testing.T, what string, got, want, tolerance float64) {
	t.Helper()
	if math.Abs(got-want) > tolerance {
		t.Fatalf("%s = %.2f, want %.2f within %.2f", what, got, want, tolerance)
	}
}

func TestSharedUseIsSplitByCost(t *testing.T) {
	s := newSim(t)
	s.session(rand.New(rand.NewSource(1)), 200, "", "her")
	share := s.share("her")
	within(t, "her share", share.Percent, s.truth["her"], 1)
	within(t, "outside", share.Outside, 0, 1)
}

func TestOutsideUseBetweenSessionsIsNotCharged(t *testing.T) {
	s := newSim(t)
	random := rand.New(rand.NewSource(2))
	for day := 0; day < 3; day++ {
		s.session(random, 30, "her")
		s.away(2*time.Hour, 6)
		s.session(random, 30, "")
		s.away(10*time.Hour, 4)
	}
	// A last request reads the window after the final stretch away.
	s.request("", 3000)
	her := s.share("her")
	within(t, "her share", her.Percent, s.truth["her"], 1.5)
	within(t, "outside", her.Outside, s.outside, 2)
	if want := math.Floor(s.used - 3000*s.rate); her.Total != want {
		t.Fatalf("total = %.0f, want %.0f", her.Total, want)
	}
}

func TestOutsideUseRightAfterHerSessionIsNotCharged(t *testing.T) {
	s := newSim(t)
	random := rand.New(rand.NewSource(3))
	s.session(random, 100, "")
	s.request("her", 5000)
	// The next reading comes hours later, after heavy use outside the proxy.
	s.away(6*time.Hour, 20)
	s.request("", 3000)
	her := s.share("her")
	if !her.Calibrated {
		t.Fatal("the window should have a rate")
	}
	within(t, "her share", her.Percent, s.truth["her"], 0.2)
	if her.Measured != 0 {
		t.Fatalf("measured %.2f across a 6 hour idle stretch", her.Measured)
	}
}

// The readings that once blocked her at 62% of a window that stood at 51%: one request of
// hers, one of Richard's a quarter hour later, then nothing through the proxy for 11 hours
// while Richard used the account directly.
func TestSparseReadingsDoNotPinOutsideUseOnHer(t *testing.T) {
	s := newSim(t)
	at := func(clock string) time.Time {
		parsed, err := time.Parse("2006-01-02 15:04", clock)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	s.resetAt = at("2026-12-01 01:00").Unix()
	s.used = 32
	s.record("her", 300_000, at("2026-11-29 21:14"), at("2026-11-29 21:15"))
	s.used = 36
	s.record("", 200_000, at("2026-11-29 21:30"), at("2026-11-29 21:31"))
	s.used = 51
	s.record("her", 317_000, at("2026-11-30 08:15"), at("2026-11-30 08:16"))
	her := s.ledger.Shares("her", "claude-account", at("2026-11-30 08:17"))[0]
	if her.Percent > 4 {
		t.Fatalf("share = %.2f%%, want at most the 4%% the window grew around her request", her.Percent)
	}
	if exhausted := s.ledger.Exhausted("her", "claude-account", at("2026-11-30 08:17"), func(string) float64 { return 25 }); len(exhausted) > 0 {
		t.Fatalf("blocked: %+v", exhausted)
	}
}

func TestChargesNeverExceedTheWindow(t *testing.T) {
	for seed := int64(0); seed < 20; seed++ {
		s := newSim(t)
		random := rand.New(rand.NewSource(seed))
		for step := 0; step < 40; step++ {
			switch random.Intn(3) {
			case 0:
				s.session(random, 1+random.Intn(20), "her")
			case 1:
				s.session(random, 1+random.Intn(20), "", "her")
			default:
				s.away(time.Duration(random.Intn(180))*time.Minute, random.Float64()*3)
			}
		}
		her, richard := s.share("her"), s.share("")
		if her.Percent+richard.Percent > her.Total+1 {
			t.Fatalf("seed %d: shares %.2f + %.2f exceed the window's %.0f", seed, her.Percent, richard.Percent, her.Total)
		}
		within(t, "her share", her.Percent, s.truth["her"], 3)
	}
}

func TestExhaustedAtCap(t *testing.T) {
	s := newSim(t)
	random := rand.New(rand.NewSource(4))
	s.session(random, 100, "")
	capFor := func(string) float64 { return 5 }
	for i := 0; i < 200; i++ {
		if exhausted := s.ledger.Exhausted("her", "claude-account", s.now, capFor); len(exhausted) > 0 {
			within(t, "her true use when blocked", s.truth["her"], 5, 1)
			return
		}
		s.request("her", 3000)
	}
	t.Fatalf("never blocked; true use %.2f%%", s.truth["her"])
}

func TestNewCycleResetsTheShareAndKeepsTheRate(t *testing.T) {
	s := newSim(t)
	s.session(rand.New(rand.NewSource(5)), 100, "", "her")
	if s.share("her").Percent == 0 {
		t.Fatal("share is zero before the reset")
	}
	s.now = time.Unix(s.resetAt, 0).Add(time.Minute)
	s.resetAt += 7 * 24 * 3600
	s.used = 0
	// No reading covers this request yet, so it is charged at the rate of the last cycle.
	s.request("her", 4000)
	share := s.share("her")
	if !share.Calibrated {
		t.Fatal("the rate measured in the last cycle should carry over")
	}
	within(t, "her share after the reset", share.Percent, 4000*s.rate, 0.1)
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
