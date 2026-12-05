package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// quotaPath is served at /v0/resource/plugins/quota-share/quota. The host does not
// authenticate resource routes, so serveQuota accepts only the bearer key of a limited key
// and shows that key nothing but its own quota.
const quotaPath = "quota"

// quotaResponse is the HTTP quota source format T3 Code reads.
type quotaResponse struct {
	Version  int            `json:"version"`
	Accounts []quotaAccount `json:"accounts"`
}

type quotaAccount struct {
	ID      string        `json:"id"`
	Label   string        `json:"label"`
	Windows []quotaWindow `json:"windows"`
}

type quotaWindow struct {
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Label       string  `json:"label"`
	UsedPercent float64 `json:"usedPercent"`
	ResetsAt    string  `json:"resetsAt"`
}

func (p *plugin) serveQuota(req managementRequest) managementResponse {
	if !strings.EqualFold(req.Method, http.MethodGet) {
		return jsonResponse(http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
	}
	scheme, token, _ := strings.Cut(strings.TrimSpace(req.Headers.Get("Authorization")), " ")
	p.mu.Lock()
	defer p.mu.Unlock()
	key, ok := p.keyForToken(strings.TrimSpace(token))
	if !strings.EqualFold(scheme, "Bearer") || !ok || p.ledger == nil {
		response := jsonResponse(http.StatusUnauthorized, map[string]string{"error": "send a limited client key as the bearer token"})
		response.Headers.Set("WWW-Authenticate", `Bearer realm="quota-share"`)
		return response
	}
	return jsonResponse(http.StatusOK, p.quota(key))
}

// keyForToken compares the token with every limited key in constant time.
func (p *plugin) keyForToken(token string) (keyConfig, bool) {
	var found keyConfig
	matched := false
	for _, key := range p.cfg.Keys {
		if subtle.ConstantTimeCompare([]byte(token), []byte(key.Key)) == 1 {
			found, matched = key, true
		}
	}
	return found, matched && token != ""
}

// quota reports, for each account the key has shares on, how much of the key's allowance
// in each window is gone. The allowance is what is left before requests fail: the rest of
// the key's cap, or the rest of the whole window when other use leaves less than that.
func (p *plugin) quota(key keyConfig) quotaResponse {
	now := p.now()
	response := quotaResponse{Version: 1, Accounts: []quotaAccount{}}
	auths := append([]string(nil), p.ledger.Auths()...)
	sort.Strings(auths)
	perProvider := map[string]int{}
	for _, auth := range auths {
		perProvider[providerOf(auth)]++
	}
	seen := map[string]int{}
	for _, auth := range auths {
		shares := p.ledger.Shares(key.Name, auth, now)
		if len(shares) == 0 {
			continue
		}
		provider := providerOf(auth)
		seen[provider]++
		label := displayProvider(provider)
		if perProvider[provider] > 1 {
			label += " " + strconv.Itoa(seen[provider])
		}
		account := quotaAccount{ID: "account-" + shortHash(auth), Label: label, Windows: []quotaWindow{}}
		for _, share := range shares {
			kind, windowLabel := describeWindow(share.Window)
			account.Windows = append(account.Windows, quotaWindow{
				ID:          share.Window,
				Kind:        kind,
				Label:       windowLabel,
				UsedPercent: allowanceUsed(share.Percent, share.Total, key.capFor(share.Window)),
				ResetsAt:    share.ResetAt.UTC().Format(time.RFC3339),
			})
		}
		response.Accounts = append(response.Accounts, account)
	}
	return response
}

// allowanceUsed is the percentage of a key's allowance in a window that is gone. Without a
// cap the key may use the whole window, so it is the window's utilization.
func allowanceUsed(share, total, limit float64) float64 {
	var used float64
	switch {
	case limit < 0:
		used = total
	case limit == 0:
		used = 100
	default:
		left := math.Max(0, math.Min(limit-share, 100-total))
		used = 100 * (1 - left/limit)
	}
	return round2(math.Min(100, math.Max(0, used)))
}

// describeWindow maps a window name such as "5h", "7d" or "7d_oi" to T3 Code's kind and a label.
func describeWindow(name string) (kind, label string) {
	head, rest := name, ""
	if index := strings.IndexAny(name, "_-"); index > 0 {
		head, rest = name[:index], name[index+1:]
	}
	kind, label = "other", name
	if length, ok := windowLength(head); ok {
		switch {
		case length <= 24*time.Hour:
			kind, label = "session", "Session"
		case length == 7*24*time.Hour:
			kind, label = "weekly", "Weekly"
		case length >= 28*24*time.Hour && length <= 31*24*time.Hour:
			kind, label = "monthly", "Monthly"
		default:
			label = head
		}
		if rest != "" {
			label += " · " + rest
		}
	}
	return kind, label
}

func windowLength(head string) (time.Duration, bool) {
	if len(head) < 2 {
		return 0, false
	}
	count, err := strconv.Atoi(head[:len(head)-1])
	if err != nil || count <= 0 {
		return 0, false
	}
	switch head[len(head)-1] {
	case 'm':
		return time.Duration(count) * time.Minute, true
	case 'h':
		return time.Duration(count) * time.Hour, true
	case 'd':
		return time.Duration(count) * 24 * time.Hour, true
	}
	return 0, false
}

// providerOf reads the provider from an auth ID such as "claude-<id>-<email>.json".
func providerOf(auth string) string {
	provider, _, _ := strings.Cut(auth, "-")
	return strings.ToLower(provider)
}

func displayProvider(provider string) string {
	switch provider {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	case "":
		return "Subscription"
	}
	return strings.ToUpper(provider[:1]) + provider[1:]
}

// shortHash keeps auth file names, which carry account emails, out of the response.
func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:6])
}

func jsonResponse(status int, body any) managementResponse {
	raw, err := json.Marshal(body)
	if err != nil {
		status, raw = http.StatusInternalServerError, []byte(`{"error":"encode failed"}`)
	}
	return managementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}},
		Body:       raw,
	}
}
