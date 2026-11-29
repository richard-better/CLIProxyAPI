// Package ledger estimates how much of a subscription's usage windows each limited
// client key has consumed, and decides when a key has used up its share.
//
// Upstream responses report each window's total utilization, which also moves with use
// outside the proxy. So the ledger never charges a key with observed deltas. It charges
// a key with its own cost-weighted tokens times a learned rate (percentage points per
// cost unit) for each account window.
//
// The rate comes from pairs of readings A and B in one window cycle. The requests that
// started after A completed and completed before B started are certainly inside the
// delta B-A. Outside usage only adds to the delta, and rounding is at most one quantum,
// so (B-A+quantum)/cost is an upper bound of the true rate. The ledger uses the smallest
// such bound seen recently: it converges to the true rate whenever the proxy is the only
// user for a while, and otherwise errs towards charging limited keys more. Only pairs whose
// delta spans MinSteps quanta count, so rounding inflates the bound by at most 1/MinSteps.
package ledger

import (
	"math"
	"sort"
	"time"
)

// Usage is one finished upstream request.
type Usage struct {
	// Auth identifies the upstream account that served the request.
	Auth string
	// Key is the limited key's name, or empty for unlimited callers.
	Key string
	// Start and End bound the request.
	Start, End time.Time
	// Cost is the request's cost-weighted token count.
	Cost float64
	// Windows holds the account's windows as reported on this response.
	Windows []Window
}

// Settings tune the ledger.
type Settings struct {
	// Lookback is how long requests and rate estimates are kept.
	Lookback time.Duration
	// Settle is how long upstream may take to count a finished request. A request only
	// counts towards a delta when it finished this long before the later reading.
	Settle time.Duration
	// MinSteps is the smallest delta, in quanta, that calibrates a rate. Until a window has
	// such a pair it is uncalibrated and limits nothing.
	MinSteps float64
}

// State is the ledger's persisted state. Times are Unix milliseconds.
type State struct {
	Accounts map[string]*Account `json:"accounts"`
}

// Account holds one upstream account's windows and recent requests.
type Account struct {
	Windows  map[string]*WindowState `json:"windows"`
	Requests []Request               `json:"requests"`
}

// Request is one stored request.
type Request struct {
	Key   string  `json:"key,omitempty"`
	Start int64   `json:"start"`
	End   int64   `json:"end"`
	Cost  float64 `json:"cost"`
}

// WindowState holds one account window's cycles.
type WindowState struct {
	LengthSeconds int64            `json:"length_seconds"`
	Cycles        map[int64]*Cycle `json:"cycles"`
}

// Cycle is one reset period of a window, identified by its reset time.
type Cycle struct {
	Quantum float64 `json:"quantum"`
	// Readings keeps the earliest reading of each utilization value. A later reading with
	// the same value has a shorter interval to any later reading and the same delta, so it
	// never gives a tighter bound.
	Readings []Reading `json:"readings"`
	// Latest is the most recently reported utilization.
	Latest float64 `json:"latest"`
	// Rate is the smallest rate bound seen in this cycle, or 0 when none is known.
	Rate float64 `json:"rate,omitempty"`
}

// Reading is a window's utilization as reported on one response.
type Reading struct {
	Start   int64   `json:"start"`
	End     int64   `json:"end"`
	Percent float64 `json:"percent"`
}

// Ledger is not safe for concurrent use; the plugin serializes access.
type Ledger struct {
	settings Settings
	state    *State
}

// New returns a ledger over state, which may be nil for an empty one.
func New(settings Settings, state *State) *Ledger {
	if state == nil {
		state = &State{}
	}
	if state.Accounts == nil {
		state.Accounts = map[string]*Account{}
	}
	return &Ledger{settings: settings, state: state}
}

// State returns the ledger's state for persisting.
func (l *Ledger) State() *State { return l.state }

// Record adds a finished request and its window readings.
func (l *Ledger) Record(usage Usage) {
	account := l.state.Accounts[usage.Auth]
	if account == nil {
		if len(usage.Windows) == 0 {
			// Accounts without windows, such as API keys, have nothing to share.
			return
		}
		account = &Account{Windows: map[string]*WindowState{}}
		l.state.Accounts[usage.Auth] = account
	}
	if account.Windows == nil {
		account.Windows = map[string]*WindowState{}
	}
	start, end := usage.Start.UnixMilli(), usage.End.UnixMilli()
	if usage.Cost > 0 {
		account.Requests = append(account.Requests, Request{Key: usage.Key, Start: start, End: end, Cost: usage.Cost})
	}
	for _, window := range usage.Windows {
		state := account.Windows[window.Name]
		if state == nil {
			state = &WindowState{Cycles: map[int64]*Cycle{}}
			account.Windows[window.Name] = state
		}
		if state.Cycles == nil {
			state.Cycles = map[int64]*Cycle{}
		}
		state.LengthSeconds = int64(window.Length / time.Second)
		cycle := state.Cycles[window.ResetAt]
		if cycle == nil {
			cycle = &Cycle{}
			state.Cycles[window.ResetAt] = cycle
		}
		cycle.Quantum = math.Max(cycle.Quantum, window.Quantum)
		reading := Reading{Start: start, End: end, Percent: window.Percent}
		l.updateRate(account, cycle, reading)
		cycle.Latest = reading.Percent
		if !hasValue(cycle.Readings, reading.Percent) {
			cycle.Readings = append(cycle.Readings, reading)
		}
	}
	l.prune(usage.End)
}

// updateRate tightens the cycle's rate bound with every pair that ends at reading b.
func (l *Ledger) updateRate(account *Account, cycle *Cycle, b Reading) {
	cutoff := b.Start - l.settings.Settle.Milliseconds()
	for _, a := range cycle.Readings {
		delta := b.Percent - a.Percent
		if a.End >= b.Start || delta < l.settings.MinSteps*cycle.Quantum {
			continue
		}
		cost := 0.0
		for _, request := range account.Requests {
			if request.Start > a.End && request.End < cutoff {
				cost += request.Cost
			}
		}
		if cost <= 0 {
			continue
		}
		rate := (delta + cycle.Quantum) / cost
		if cycle.Rate == 0 || rate < cycle.Rate {
			cycle.Rate = rate
		}
	}
}

func hasValue(readings []Reading, percent float64) bool {
	for _, reading := range readings {
		if reading.Percent == percent {
			return true
		}
	}
	return false
}

func (l *Ledger) prune(now time.Time) {
	horizon := now.Add(-l.settings.Lookback)
	for _, account := range l.state.Accounts {
		kept := account.Requests[:0]
		for _, request := range account.Requests {
			if request.End >= horizon.UnixMilli() {
				kept = append(kept, request)
			}
		}
		account.Requests = kept
		for _, window := range account.Windows {
			for resetAt := range window.Cycles {
				if resetAt < horizon.Unix() {
					delete(window.Cycles, resetAt)
				}
			}
		}
	}
}

// Rate returns the current rate bound for an account window, or 0 when none is known.
func (l *Ledger) Rate(auth, window string, now time.Time) float64 {
	account := l.state.Accounts[auth]
	if account == nil || account.Windows[window] == nil {
		return 0
	}
	horizon := now.Add(-l.settings.Lookback).Unix()
	rate := 0.0
	for resetAt, cycle := range account.Windows[window].Cycles {
		if resetAt < horizon || cycle.Rate == 0 {
			continue
		}
		if rate == 0 || cycle.Rate < rate {
			rate = cycle.Rate
		}
	}
	return rate
}

// Share is a key's estimated use of one account window's current cycle.
type Share struct {
	Auth    string
	Window  string
	ResetAt time.Time
	// Percent is the key's estimated share, in percentage points of the window.
	Percent float64
	// Total is the window's reported utilization at the latest reading.
	Total float64
	// Calibrated is false until the account window has a rate bound.
	Calibrated bool
}

// Shares returns a key's share of every current window on an account.
func (l *Ledger) Shares(key, auth string, now time.Time) []Share {
	account := l.state.Accounts[auth]
	if account == nil {
		return nil
	}
	names := make([]string, 0, len(account.Windows))
	for name := range account.Windows {
		names = append(names, name)
	}
	sort.Strings(names)
	var shares []Share
	for _, name := range names {
		window := account.Windows[name]
		resetAt, cycle := currentCycle(window, now)
		if cycle == nil {
			continue
		}
		cycleStart := (resetAt - window.LengthSeconds) * 1000
		cost := 0.0
		for _, request := range account.Requests {
			if request.Key == key && request.Start >= cycleStart {
				cost += request.Cost
			}
		}
		rate := l.Rate(auth, name, now)
		shares = append(shares, Share{
			Auth:       auth,
			Window:     name,
			ResetAt:    time.Unix(resetAt, 0),
			Percent:    cost * rate,
			Total:      cycle.Latest,
			Calibrated: rate > 0,
		})
	}
	return shares
}

// currentCycle returns the latest cycle that has not reset yet.
func currentCycle(window *WindowState, now time.Time) (int64, *Cycle) {
	var latest int64
	for resetAt := range window.Cycles {
		if resetAt > latest {
			latest = resetAt
		}
	}
	if latest <= now.Unix() {
		return 0, nil
	}
	return latest, window.Cycles[latest]
}

// Auths lists the accounts the ledger knows.
func (l *Ledger) Auths() []string {
	auths := make([]string, 0, len(l.state.Accounts))
	for auth := range l.state.Accounts {
		auths = append(auths, auth)
	}
	sort.Strings(auths)
	return auths
}

// Exhausted returns the window shares at or over their caps. capFor returns a window's
// cap in percentage points, or a negative value for no cap.
func (l *Ledger) Exhausted(key, auth string, now time.Time, capFor func(window string) float64) []Share {
	var exhausted []Share
	for _, share := range l.Shares(key, auth, now) {
		limit := capFor(share.Window)
		if limit >= 0 && share.Calibrated && share.Percent >= limit {
			exhausted = append(exhausted, share)
		}
	}
	return exhausted
}
