package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func quotaFor(t *testing.T, p *plugin, authorization string) (int, quotaResponse) {
	t.Helper()
	request, err := json.Marshal(managementRequest{
		Method:  http.MethodGet,
		Path:    "/v0/resource/plugins/quota-share/quota",
		Headers: http.Header{"Authorization": {authorization}},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := handleMethodOn(p, methodManagementHandle, request)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Result managementResponse `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	var body quotaResponse
	if envelope.Result.StatusCode == http.StatusOK {
		if err := json.Unmarshal(envelope.Result.Body, &body); err != nil {
			t.Fatal(err)
		}
	}
	return envelope.Result.StatusCode, body
}

// handleMethodOn runs handleMethod against a test plugin instead of the global instance.
func handleMethodOn(p *plugin, method string, request []byte) ([]byte, error) {
	previous := instance
	instance = p
	defer func() { instance = previous }()
	return handleMethod(method, request)
}

func TestQuotaAnswersOnlyLimitedKeys(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	p := testPlugin(t, &now)
	for _, authorization := range []string{"", "Bearer ", "Bearer sk-other", "sk-her", "Basic sk-her"} {
		if status, _ := quotaFor(t, p, authorization); status != http.StatusUnauthorized {
			t.Errorf("Authorization %q: status %d, want 401", authorization, status)
		}
	}
	if status, body := quotaFor(t, p, "Bearer sk-her"); status != http.StatusOK || body.Version != 1 {
		t.Errorf("status %d, body %+v", status, body)
	}
}

func TestQuotaReportsTheKeysAllowance(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	p := testPlugin(t, &now) // sk-her is capped at 5%.
	resetAt := now.Add(7 * 24 * time.Hour).Unix()
	// Her two requests take the window from 0% to 2%.
	for _, percent := range []int{0, 1, 2} {
		p.handleUsage(claudeRecord("sk-her", now, percent, resetAt, 1800))
		now = now.Add(time.Minute)
	}
	now = now.Add(time.Minute)
	p.handleUsage(claudeRecord("sk-mine", now, 2, resetAt, 1800))

	_, body := quotaFor(t, p, "Bearer sk-her")
	if len(body.Accounts) != 1 || len(body.Accounts[0].Windows) != 1 {
		t.Fatalf("accounts %+v", body.Accounts)
	}
	account := body.Accounts[0]
	if account.Label != "Claude" || account.ID == "claude-account" {
		t.Errorf("account %q %q", account.ID, account.Label)
	}
	window := account.Windows[0]
	share := p.ledger.Shares("her", "claude-account", now)[0].Percent
	if want := allowanceUsed(share, 2, 5); window.UsedPercent != want || want <= 0 {
		t.Errorf("used %v, want %v", window.UsedPercent, want)
	}
	if window.ID != "7d" || window.Kind != "weekly" || window.Label != "Weekly" {
		t.Errorf("window %+v", window)
	}
	if window.ResetsAt != time.Unix(resetAt, 0).UTC().Format(time.RFC3339) {
		t.Errorf("resets at %s", window.ResetsAt)
	}
}

func TestAllowanceUsed(t *testing.T) {
	for _, tc := range []struct{ share, total, limit, want float64 }{
		{share: 0, total: 0, limit: 25, want: 0},
		{share: 10, total: 30, limit: 25, want: 40},
		// Other use leaves 10% of the window, less than the 15% left of her cap.
		{share: 10, total: 90, limit: 25, want: 60},
		{share: 30, total: 50, limit: 25, want: 100},
		{share: 0, total: 70, limit: -1, want: 70},
		{share: 0, total: 0, limit: 0, want: 100},
	} {
		if got := allowanceUsed(tc.share, tc.total, tc.limit); got != tc.want {
			t.Errorf("allowanceUsed(%v, %v, %v) = %v, want %v", tc.share, tc.total, tc.limit, got, tc.want)
		}
	}
}

func TestDescribeWindow(t *testing.T) {
	for name, want := range map[string][2]string{
		"5h":    {"session", "Session"},
		"7d":    {"weekly", "Weekly"},
		"7d_oi": {"weekly", "Weekly · oi"},
		"30d":   {"monthly", "Monthly"},
		"2d":    {"other", "2d"},
		"x":     {"other", "x"},
	} {
		if kind, label := describeWindow(name); kind != want[0] || label != want[1] {
			t.Errorf("describeWindow(%q) = %q, %q, want %v", name, kind, label, want)
		}
	}
}

func TestRegistersTheQuotaResource(t *testing.T) {
	raw, err := handleMethod(methodManagementRegister, nil)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Result struct {
			Resources []struct{ Path string } `json:"resources"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Result.Resources) != 1 || envelope.Result.Resources[0].Path != "quota" {
		t.Errorf("resources %+v", envelope.Result.Resources)
	}
}
