package ledger

import (
	"sort"
)

// minRateSteps is how many quanta of measured growth a window needs before its rate is
// used for estimates. Below that, rounding dominates the rate.
const minRateSteps = 3

type charge struct {
	measured  float64
	estimated float64
}

// attribution is how a window cycle's growth splits between keys.
type attribution struct {
	keys map[string]*charge
	// total is the window's utilization at the latest reading.
	total float64
	// outside is growth no proxy request caused.
	outside float64
	// measured and measuredCost add up the measured intervals, for the rate.
	measured     float64
	measuredCost float64
	// rate is percentage points per cost unit, or 0 when unknown.
	rate float64
}

func (a *attribution) charge(key string) *charge {
	c := a.keys[key]
	if c == nil {
		c = &charge{}
		a.keys[key] = c
	}
	return c
}

// attribute splits a window cycle's growth between the requests that caused it.
//
// The readings, sorted by time, cut the cycle into gaps; the cycle starts at 0%. A
// request runs from the latest reading taken before it started to the first reading
// taken after it finished and settled: upstream counted it somewhere in those gaps.
//
//   - A gap no request runs through grew from use outside the proxy. Nobody pays.
//   - A gap with an idle stretch longer than MaxIdle may hold outside use as well, so it
//     is stale. The requests running through it are charged cost times the window's
//     rate, together at most the growth of their stale gaps. Without a rate yet, they
//     split that growth by cost.
//   - The remaining gaps form measured intervals: runs of consecutive gaps where proxy
//     requests kept running. Each interval's growth is split by cost between the
//     requests inside it. Rounding of the readings stays within one quantum per interval.
//   - Requests no reading follows yet are charged cost times the rate.
//
// The rate is the measured growth per cost unit, over this cycle and the window's ended
// cycles in the lookback.
func (l *Ledger) attribute(account *Account, window *WindowState, resetAt int64, cycle *Cycle) *attribution {
	result := &attribution{keys: map[string]*charge{}}
	cycleStart, cycleEnd := (resetAt-window.LengthSeconds)*1000, resetAt*1000
	settle, maxIdle := l.settings.Settle.Milliseconds(), l.settings.MaxIdle.Milliseconds()

	// Readings, with the cycle's start at 0%. Overlapping requests can report out of
	// order, and utilization never falls within a cycle, so percents are a running maximum.
	readings := append([]Reading{{At: cycleStart}}, cycle.Readings...)
	sort.SliceStable(readings, func(i, j int) bool { return readings[i].At < readings[j].At })
	percent := make([]float64, len(readings))
	for i, reading := range readings {
		percent[i] = reading.Percent
		if i > 0 {
			percent[i] = max(percent[i], percent[i-1])
		}
	}
	last := len(readings) - 1
	result.total = percent[last]
	growth := func(from, to int) float64 { return percent[to] - percent[from] }

	// Each request runs through gaps from+1..to; gap g lies between readings g-1 and g.
	// to is past the last reading while no reading follows the request.
	type span struct {
		request  Request
		from, to int
	}
	var spans []span
	var busyTimes []interval
	for _, request := range account.Requests {
		if request.Start < cycleStart || request.Start >= cycleEnd {
			continue
		}
		from := sort.Search(len(readings), func(i int) bool { return readings[i].At > request.Start }) - 1
		to := sort.Search(len(readings), func(i int) bool { return readings[i].At > request.End+settle })
		spans = append(spans, span{request: request, from: from, to: to})
		busyTimes = append(busyTimes, interval{request.Start, request.End + settle})
	}
	busyTimes = mergeIntervals(busyTimes)

	busy := make([]bool, len(readings))
	for _, s := range spans {
		for g := s.from + 1; g <= min(s.to, last); g++ {
			busy[g] = true
		}
	}
	stale := make([]bool, len(readings))
	cursor := 0
	for g := 1; g <= last; g++ {
		if !busy[g] {
			continue
		}
		var idle int64
		idle, cursor = longestIdle(busyTimes, cursor, readings[g-1].At, readings[g].At)
		stale[g] = idle > maxIdle
	}

	// Measured intervals: runs of busy gaps that are not stale.
	intervalOf := make([]int, len(readings))
	type measuredInterval struct {
		from, to int
		cost     float64
	}
	var intervals []measuredInterval
	for g := 1; g <= last; g++ {
		intervalOf[g] = -1
		if !busy[g] || stale[g] {
			continue
		}
		if g > 1 && intervalOf[g-1] >= 0 {
			intervalOf[g] = intervalOf[g-1]
			intervals[intervalOf[g]].to = g
			continue
		}
		intervalOf[g] = len(intervals)
		intervals = append(intervals, measuredInterval{from: g - 1, to: g})
	}

	// Stale gaps that requests share are charged together.
	groups := newUnionFind(len(readings))
	var measuredSpans, staleSpans, pendingSpans []span
	for _, s := range spans {
		switch {
		case s.to > last:
			pendingSpans = append(pendingSpans, s)
		case anyStale(stale, s.from+1, s.to):
			staleSpans = append(staleSpans, s)
			first := -1
			for g := s.from + 1; g <= s.to; g++ {
				if stale[g] {
					if first < 0 {
						first = g
					}
					groups.union(first, g)
				}
			}
		default:
			measuredSpans = append(measuredSpans, s)
			intervals[intervalOf[s.to]].cost += s.request.Cost
		}
	}

	for _, s := range measuredSpans {
		in := intervals[intervalOf[s.to]]
		result.charge(s.request.Key).measured += growth(in.from, in.to) * s.request.Cost / in.cost
	}
	charged := 0.0
	for _, in := range intervals {
		if in.cost > 0 {
			result.measured += growth(in.from, in.to)
			result.measuredCost += in.cost
			charged += growth(in.from, in.to)
		}
	}

	pastPercent, pastCost := 0.0, 0.0
	for _, measurement := range window.History {
		pastPercent += measurement.Percent
		pastCost += measurement.Cost
	}
	if totalCost := pastCost + result.measuredCost; totalCost > 0 && pastPercent+result.measured >= minRateSteps*cycle.Quantum {
		result.rate = (pastPercent + result.measured) / totalCost
	}

	groupGrowth := map[int]float64{}
	for g := 1; g <= last; g++ {
		if stale[g] {
			groupGrowth[groups.find(g)] += growth(g-1, g)
		}
	}
	groupCost := map[int]float64{}
	groupWanted := map[int]float64{}
	groupOf := func(s span) int {
		for g := s.from + 1; g <= s.to; g++ {
			if stale[g] {
				return groups.find(g)
			}
		}
		return -1
	}
	for _, s := range staleSpans {
		group := groupOf(s)
		groupCost[group] += s.request.Cost
		groupWanted[group] += s.request.Cost * result.rate
	}
	for _, s := range staleSpans {
		group := groupOf(s)
		share := s.request.Cost / groupCost[group]
		amount := groupGrowth[group] * share
		if result.rate > 0 {
			amount = min(s.request.Cost*result.rate, groupGrowth[group]*s.request.Cost*result.rate/groupWanted[group])
		}
		result.charge(s.request.Key).estimated += amount
		charged += amount
	}
	for _, s := range pendingSpans {
		result.charge(s.request.Key).estimated += s.request.Cost * result.rate
	}
	result.outside = max(0, result.total-charged)
	return result
}

func anyStale(stale []bool, from, to int) bool {
	for g := from; g <= to; g++ {
		if stale[g] {
			return true
		}
	}
	return false
}

type interval struct{ start, end int64 }

// mergeIntervals sorts and merges overlapping intervals.
func mergeIntervals(intervals []interval) []interval {
	sort.Slice(intervals, func(i, j int) bool { return intervals[i].start < intervals[j].start })
	var merged []interval
	for _, next := range intervals {
		if n := len(merged); n > 0 && next.start <= merged[n-1].end {
			merged[n-1].end = max(merged[n-1].end, next.end)
			continue
		}
		merged = append(merged, next)
	}
	return merged
}

// longestIdle returns the longest stretch of [from, to] outside the merged busy
// intervals. Calls must come in order of from; cursor carries the scan position.
func longestIdle(busy []interval, cursor int, from, to int64) (int64, int) {
	for cursor < len(busy) && busy[cursor].end <= from {
		cursor++
	}
	longest, at := int64(0), from
	for i := cursor; i < len(busy) && busy[i].start < to; i++ {
		longest = max(longest, busy[i].start-at)
		at = max(at, busy[i].end)
	}
	return max(longest, to-at), cursor
}

type unionFind []int

func newUnionFind(n int) unionFind {
	parents := make(unionFind, n)
	for i := range parents {
		parents[i] = i
	}
	return parents
}

func (u unionFind) find(i int) int {
	for u[i] != i {
		u[i] = u[u[i]]
		i = u[i]
	}
	return i
}

func (u unionFind) union(a, b int) { u[u.find(a)] = u.find(b) }
