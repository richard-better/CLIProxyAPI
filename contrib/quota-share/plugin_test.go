package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func testPlugin(t *testing.T, now *time.Time) *plugin {
	t.Helper()
	dir := t.TempDir()
	p := newPlugin()
	p.now = func() time.Time { return *now }
	config := "state_file: " + filepath.Join(dir, "state.json") + "\n" +
		"status_file: " + filepath.Join(dir, "status.json") + "\n" +
		"keys:\n  - name: her\n    key: sk-her\n    max_percent: 5\n"
	if err := p.configure([]byte(config)); err != nil {
		t.Fatal(err)
	}
	return p
}

func claudeRecord(key string, at time.Time, percent int, resetAt int64, output int64) usageRecord {
	headers := http.Header{}
	headers.Set("Anthropic-Ratelimit-Unified-7d-Utilization", strconv.FormatFloat(float64(percent)/100, 'f', 2, 64))
	headers.Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(resetAt, 10))
	return usageRecord{
		Provider:        "claude",
		Model:           "claude-haiku-5-5",
		APIKey:          key,
		AuthID:          "claude-account",
		RequestedAt:     at,
		Latency:         10 * time.Second,
		Detail:          usageDetail{InputTokens: 1000, OutputTokens: output},
		ResponseHeaders: headers,
	}
}

func pickFor(p *plugin, key string) schedulerPickResponse {
	return p.pick(schedulerPickRequest{
		Model:      "claude-haiku-5-5",
		Options:    schedulerOptions{Metadata: map[string]any{"caller_scope": callerScope(key)}},
		Candidates: []schedulerCandidate{{ID: "claude-account"}},
	})
}

func TestPluginBlocksTheKeyAtItsCapAndNobodyElse(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	p := testPlugin(t, &now)
	resetAt := now.Add(7 * 24 * time.Hour).Unix()
	// Every request costs the same (1000 input and 1800 output tokens) and uses 0.1% of the
	// window; upstream reports whole percents.
	used := 0.0
	run := func(key string) {
		reported := int(used)
		p.handleUsage(claudeRecord(key, now, reported, resetAt, 1800))
		used += 0.1
		now = now.Add(time.Minute)
	}
	for i := 0; i < 200; i++ {
		run("sk-richard")
	}
	if resp := pickFor(p, "sk-her"); resp.Reject || len(resp.ExcludeCandidates) > 0 {
		t.Fatalf("blocked before any use: %+v", resp)
	}
	blockedAfter := -1
	for i := 0; i < 100; i++ {
		if resp := pickFor(p, "sk-her"); resp.Reject {
			if resp.RejectCode != RejectCode || !resp.Handled || resp.RejectStatusCode != http.StatusTooManyRequests {
				t.Fatalf("reject response = %+v", resp)
			}
			if wait := time.Duration(resp.RejectRetryAfterSeconds) * time.Second; wait <= 0 || wait > 7*24*time.Hour {
				t.Fatalf("retry after %v, want until the weekly reset", wait)
			}
			blockedAfter = i
			break
		}
		run("sk-her")
	}
	// Each of her requests uses 0.1%, so a 5% cap allows about 50 requests.
	if blockedAfter < 45 || blockedAfter > 50 {
		t.Fatalf("blocked after %d requests, want about 50", blockedAfter)
	}
	if resp := pickFor(p, "sk-richard"); resp.Reject || len(resp.ExcludeCandidates) > 0 {
		t.Fatalf("an unlimited key was blocked: %+v", resp)
	}
}

func TestPluginPersistsItsState(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	p := testPlugin(t, &now)
	resetAt := now.Add(7 * 24 * time.Hour).Unix()
	for i := 0; i < 100; i++ {
		p.handleUsage(claudeRecord("sk-her", now, i/10, resetAt, 1800))
		now = now.Add(time.Minute)
	}
	p.flush()
	if _, err := os.Stat(p.cfg.StatusFile); err != nil {
		t.Fatalf("status file: %v", err)
	}
	reloaded := newPlugin()
	reloaded.now = p.now
	config := "state_file: " + p.cfg.StateFile + "\nstatus_file: " + p.cfg.StatusFile + "\n" +
		"keys:\n  - name: her\n    key: sk-her\n    max_percent: 5\n"
	if err := reloaded.configure([]byte(config)); err != nil {
		t.Fatal(err)
	}
	before, after := p.status().Keys[0].Shares, reloaded.status().Keys[0].Shares
	if len(after) != 1 || after[0].Percent != before[0].Percent || after[0].Percent == 0 {
		t.Fatalf("shares before %+v, after reload %+v", before, after)
	}
}

func TestConfigRejectsKeysWithoutNames(t *testing.T) {
	if _, err := parseConfig([]byte("keys:\n  - key: sk-x\n")); err == nil {
		t.Fatal("want an error for a key without a name")
	}
}
