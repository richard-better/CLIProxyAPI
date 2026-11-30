// Package ledger works out how much of each subscription window every client key used,
// from the window utilization that upstream reports on its responses.
//
// Each response reports a window's total utilization, so consecutive readings show how
// much the window grew in between. The ledger charges that growth to the proxy requests
// that caused it, split by their cost-weighted tokens. Growth while no proxy request was
// running came from use outside the proxy, and is charged to nobody. See attribute for
// the rules.
package ledger

import (
	"sort"
	"strconv"
	"time"
)

// StateVersion is the version of State this package reads and writes.
const StateVersion = 2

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
	// Lookback is how long ended cycles keep counting towards a window's rate.
	Lookback time.Duration
	// Settle is how long upstream may take to count a finished request.
	Settle time.Duration
	// MaxIdle is the longest stretch without a proxy request that a measured interval may
	// contain. Growth over a longer idle stretch may be use outside the proxy, so the
	// requests around it are charged at the window's rate instead.
	MaxIdle time.Duration
}

// State is the ledger's persisted state. Times are Unix milliseconds.
type State struct {
	Version  int                 `json:"version"`
	Accounts map[string]*Account `json:"accounts"`
}

// Account holds one upstream account's windows and the requests of its current cycles.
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
	// History holds the measured totals of ended cycles, for the window's rate.
	History []Measurement `json:"history,omitempty"`
}

// Cycle is one reset period of a window, identified by its reset time.
type Cycle struct {
	Quantum  float64   `json:"quantum"`
	Readings []Reading `json:"readings"`
}

// Reading is a window's utilization as reported on one response. At is when the
// request started: upstream takes the reading no earlier than that.
type Reading struct {
	At      int64   `json:"at"`
	Percent float64 `json:"percent"`
}

// Measurement is the growth measured over a cycle's measured intervals, and the cost of
// the requests in them.
type Measurement struct {
	ResetAt int64   `json:"reset_at"`
	Percent float64 `json:"percent"`
	Cost    float64 `json:"cost"`
}

// Ledger is not safe for concurrent use; the plugin serializes access.
type Ledger struct {
	settings Settings
	state    *State
	cache    map[string]*attribution
}

// New returns a ledger over state, which may be nil for an empty one. A state of another
// version is dropped.
func New(settings Settings, state *State) *Ledger {
	if state == nil || state.Version != StateVersion {
		state = &State{Version: StateVersion}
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
		account = &Account{}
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
			state = &WindowState{}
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
		cycle.Quantum = max(cycle.Quantum, window.Quantum)
		cycle.Readings = append(cycle.Readings, Reading{At: start, Percent: window.Percent})
	}
	l.cache = nil
	l.prune(usage.End)
}

// prune moves ended cycles into their window's history, and drops history older than the
// lookback and requests older than every current cycle.
func (l *Ledger) prune(now time.Time) {
	nowMs := now.UnixMilli()
	horizon := now.Add(-l.settings.Lookback).Unix()
	for _, account := range l.state.Accounts {
		longest := int64(7 * 24 * 3600)
		for _, window := range account.Windows {
			longest = max(longest, window.LengthSeconds)
			for resetAt, cycle := range window.Cycles {
				if resetAt*1000 > nowMs {
					continue
				}
				result := l.attribute(account, window, resetAt, cycle)
				window.History = append(window.History, Measurement{ResetAt: resetAt, Percent: result.measured, Cost: result.measuredCost})
				delete(window.Cycles, resetAt)
				l.cache = nil
			}
			kept := window.History[:0]
			for _, measurement := range window.History {
				if measurement.ResetAt >= horizon {
					kept = append(kept, measurement)
				}
			}
			window.History = kept
		}
		cutoff := nowMs - (longest+3600)*1000
		kept := account.Requests[:0]
		for _, request := range account.Requests {
			if request.End >= cutoff {
				kept = append(kept, request)
			}
		}
		account.Requests = kept
	}
}

// Share is a key's use of one account window's current cycle.
type Share struct {
	Auth    string
	Window  string
	ResetAt time.Time
	// Percent is the key's share, in percentage points of the window: Measured plus
	// Estimated.
	Percent float64
	// Measured is the growth the key caused in measured intervals.
	Measured float64
	// Estimated is charged at the window's rate, for requests around long idle stretches
	// and requests no reading covers yet.
	Estimated float64
	// Total is the window's reported utilization.
	Total float64
	// Outside is the growth no proxy request caused: use outside the proxy.
	Outside float64
	// Calibrated is true when the window has a rate for estimates.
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
		result := l.cached(auth, name, account, window, resetAt, cycle)
		share := Share{
			Auth:       auth,
			Window:     name,
			ResetAt:    time.Unix(resetAt, 0),
			Total:      result.total,
			Outside:    result.outside,
			Calibrated: result.rate > 0,
		}
		if charge := result.keys[key]; charge != nil {
			share.Measured, share.Estimated = charge.measured, charge.estimated
		}
		share.Percent = share.Measured + share.Estimated
		shares = append(shares, share)
	}
	return shares
}

func (l *Ledger) cached(auth, name string, account *Account, window *WindowState, resetAt int64, cycle *Cycle) *attribution {
	id := auth + "\x00" + name + "\x00" + strconv.FormatInt(resetAt, 10)
	if result := l.cache[id]; result != nil {
		return result
	}
	if l.cache == nil {
		l.cache = map[string]*attribution{}
	}
	result := l.attribute(account, window, resetAt, cycle)
	l.cache[id] = result
	return result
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
		if limit >= 0 && share.Percent >= limit {
			exhausted = append(exhausted, share)
		}
	}
	return exhausted
}
