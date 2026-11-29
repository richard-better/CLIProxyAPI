package ledger

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Window is one subscription usage window as reported on an upstream response.
type Window struct {
	// Name identifies the window on its account, for example "5h" or "7d".
	Name string
	// Percent is the share of the window used so far, from 0 to 100.
	Percent float64
	// Quantum is the reporting precision of Percent, in percentage points.
	Quantum float64
	// ResetAt is when the window resets, in Unix seconds. It identifies the window cycle.
	ResetAt int64
	// Length is how long one cycle of the window lasts.
	Length time.Duration
}

const (
	claudePrefix = "Anthropic-Ratelimit-Unified-"
	codexPrefix  = "X-Codex-"
)

// ParseWindows reads the subscription windows from upstream response headers.
// Claude reports utilization as a fraction per named window; Codex reports a used
// percentage for its primary and secondary windows. Other providers report none.
func ParseWindows(headers http.Header, respondedAt time.Time) []Window {
	var windows []Window
	for key, values := range headers {
		if len(values) == 0 {
			continue
		}
		canonical := http.CanonicalHeaderKey(key)
		if name, ok := claudeWindowName(canonical); ok {
			if window, okWindow := parseClaudeWindow(headers, name, values[0]); okWindow {
				windows = append(windows, window)
			}
		}
	}
	for _, slot := range []string{"Primary", "Secondary"} {
		if window, ok := parseCodexWindow(headers, slot, respondedAt); ok {
			windows = append(windows, window)
		}
	}
	return windows
}

func claudeWindowName(canonical string) (string, bool) {
	if !strings.HasPrefix(canonical, claudePrefix) || !strings.HasSuffix(canonical, "-Utilization") {
		return "", false
	}
	name := strings.TrimSuffix(strings.TrimPrefix(canonical, claudePrefix), "-Utilization")
	if name == "" {
		return "", false
	}
	return strings.ToLower(name), true
}

func parseClaudeWindow(headers http.Header, name, rawUtilization string) (Window, bool) {
	fraction, decimals, ok := parseNumber(rawUtilization)
	if !ok || fraction < 0 {
		return Window{}, false
	}
	length, ok := claudeWindowLength(name)
	if !ok {
		return Window{}, false
	}
	resetAt, ok := parseUnix(headerValue(headers, claudePrefix+name+"-Reset"))
	if !ok {
		return Window{}, false
	}
	// Anthropic sends two decimals of a fraction, so one step is one percentage point.
	// Shorter values are treated as trimmed two-decimal values.
	if decimals < 2 {
		decimals = 2
	}
	return Window{
		Name:    name,
		Percent: fraction * 100,
		Quantum: 100 * math.Pow10(-decimals),
		ResetAt: resetAt,
		Length:  length,
	}, true
}

// claudeWindowLength maps a window name such as "5h", "7d" or "7d_opus" to its duration.
func claudeWindowLength(name string) (time.Duration, bool) {
	head := name
	if index := strings.IndexAny(head, "_-"); index > 0 {
		head = head[:index]
	}
	if len(head) < 2 {
		return 0, false
	}
	count, err := strconv.Atoi(head[:len(head)-1])
	if err != nil || count <= 0 {
		return 0, false
	}
	switch head[len(head)-1] {
	case 'h':
		return time.Duration(count) * time.Hour, true
	case 'd':
		return time.Duration(count) * 24 * time.Hour, true
	default:
		return 0, false
	}
}

func parseCodexWindow(headers http.Header, slot string, respondedAt time.Time) (Window, bool) {
	prefix := codexPrefix + slot + "-"
	percent, decimals, ok := parseNumber(headerValue(headers, prefix+"Used-Percent"))
	if !ok || percent < 0 || percent > 100 {
		return Window{}, false
	}
	minutes, err := strconv.ParseInt(strings.TrimSpace(headerValue(headers, prefix+"Window-Minutes")), 10, 64)
	if err != nil || minutes <= 0 {
		return Window{}, false
	}
	resetAt, ok := parseUnix(headerValue(headers, prefix+"Reset-At"))
	if !ok {
		after, errAfter := strconv.ParseInt(strings.TrimSpace(headerValue(headers, prefix+"Reset-After-Seconds")), 10, 64)
		if errAfter != nil || after <= 0 || respondedAt.IsZero() {
			return Window{}, false
		}
		// A relative reset drifts by the response latency; round it so one cycle keeps one ID.
		resetAt = respondedAt.Add(time.Duration(after) * time.Second).Round(time.Minute).Unix()
	}
	return Window{
		Name:    windowNameForMinutes(minutes),
		Percent: percent,
		Quantum: math.Pow10(-decimals),
		ResetAt: resetAt,
		Length:  time.Duration(minutes) * time.Minute,
	}, true
}

func windowNameForMinutes(minutes int64) string {
	switch {
	case minutes%(24*60) == 0:
		return fmt.Sprintf("%dd", minutes/(24*60))
	case minutes%60 == 0:
		return fmt.Sprintf("%dh", minutes/60)
	default:
		return fmt.Sprintf("%dm", minutes)
	}
}

func headerValue(headers http.Header, key string) string {
	for name, values := range headers {
		if strings.EqualFold(name, key) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

// parseNumber parses a decimal and reports how many digits follow the decimal point.
func parseNumber(raw string) (float64, int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, 0, false
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, 0, false
	}
	decimals := 0
	if index := strings.IndexByte(raw, '.'); index >= 0 {
		decimals = len(raw) - index - 1
	}
	return value, decimals, true
}

func parseUnix(raw string) (int64, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value <= 0 {
		return 0, false
	}
	return value, true
}
