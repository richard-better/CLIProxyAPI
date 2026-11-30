package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/richard-better/CLIProxyAPI/contrib/quota-share/ledger"
	"gopkg.in/yaml.v3"
)

// RejectCode is the scheduler rejection code for a key that used up its share.
const RejectCode = "quota_share_exhausted"

type keyConfig struct {
	Name string `yaml:"name"`
	Key  string `yaml:"key"`
	// MaxPercent caps the key's share of every subscription window, in percentage points.
	MaxPercent float64 `yaml:"max_percent"`
	// Windows overrides MaxPercent per window name, for example {"5h": 40}.
	Windows map[string]float64 `yaml:"windows"`
}

type pluginConfig struct {
	StateFile      string             `yaml:"state_file"`
	StatusFile     string             `yaml:"status_file"`
	LookbackDays   float64            `yaml:"lookback_days"`
	SettleSeconds  float64            `yaml:"settle_seconds"`
	MaxIdleSeconds float64            `yaml:"max_idle_seconds"`
	ModelWeights   map[string]float64 `yaml:"model_weights"`
	Keys           []keyConfig        `yaml:"keys"`
	// Debug logs a summary of every usage record, without client keys.
	Debug bool `yaml:"debug"`
}

func parseConfig(raw []byte) (pluginConfig, error) {
	cfg := pluginConfig{}
	if len(raw) > 0 {
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return pluginConfig{}, fmt.Errorf("quota-share config: %w", err)
		}
	}
	// The defaults stay out of the proxy's auth directory, which treats every JSON file
	// there as a credential.
	if cfg.StateFile == "" {
		cfg.StateFile = filepath.Join(stateDir(), "state.json")
	}
	if cfg.StatusFile == "" {
		cfg.StatusFile = filepath.Join(stateDir(), "status.json")
	}
	if cfg.LookbackDays <= 0 {
		cfg.LookbackDays = 14
	}
	if cfg.SettleSeconds < 0 {
		cfg.SettleSeconds = 0
	} else if cfg.SettleSeconds == 0 {
		cfg.SettleSeconds = 30
	}
	if cfg.MaxIdleSeconds <= 0 {
		cfg.MaxIdleSeconds = 300
	}
	if cfg.ModelWeights == nil {
		cfg.ModelWeights = ledger.DefaultModelWeights
	}
	seen := map[string]bool{}
	for index, key := range cfg.Keys {
		key.Name = strings.TrimSpace(key.Name)
		key.Key = strings.TrimSpace(key.Key)
		if key.Name == "" || key.Key == "" {
			return pluginConfig{}, fmt.Errorf("quota-share config: keys[%d] needs a name and a key", index)
		}
		if seen[key.Name] {
			return pluginConfig{}, fmt.Errorf("quota-share config: duplicate key name %q", key.Name)
		}
		seen[key.Name] = true
		cfg.Keys[index] = key
	}
	return cfg, nil
}

func stateDir() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "quota-share"
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "cli-proxy-api-quota-share")
}

func (k keyConfig) capFor(window string) float64 {
	if limit, ok := k.Windows[window]; ok {
		return limit
	}
	if k.MaxPercent > 0 {
		return k.MaxPercent
	}
	return -1
}

// callerScope mirrors the host's caller scope: an irreversible handle of a client key.
func callerScope(key string) string {
	sum := sha256.Sum256([]byte("cli-proxy-api:caller-scope:v1\x00" + strings.TrimSpace(key)))
	return hex.EncodeToString(sum[:])
}

// plugin holds the ledger and its configuration. All access goes through mu.
type plugin struct {
	mu      sync.Mutex
	cfg     pluginConfig
	byKey   map[string]keyConfig // client key -> config
	byScope map[string]keyConfig // caller scope -> config
	ledger  *ledger.Ledger
	dirty   bool
	now     func() time.Time
}

func newPlugin() *plugin {
	return &plugin{now: time.Now}
}

func (p *plugin) configure(raw []byte) error {
	cfg, err := parseConfig(raw)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	stateFileChanged := p.ledger == nil || p.cfg.StateFile != cfg.StateFile
	p.cfg = cfg
	p.byKey = map[string]keyConfig{}
	p.byScope = map[string]keyConfig{}
	for _, key := range cfg.Keys {
		p.byKey[key.Key] = key
		p.byScope[callerScope(key.Key)] = key
	}
	var state *ledger.State
	if stateFileChanged {
		loaded, errLoad := loadState(cfg.StateFile)
		switch {
		case errLoad != nil:
			log.Printf("quota-share: starting with an empty ledger: %v", errLoad)
		case loaded != nil && loaded.Version != ledger.StateVersion:
			log.Printf("quota-share: starting with an empty ledger: %s has state version %d, want %d",
				cfg.StateFile, loaded.Version, ledger.StateVersion)
		default:
			state = loaded
		}
	} else {
		state = p.ledger.State()
	}
	p.ledger = ledger.New(ledger.Settings{
		Lookback: time.Duration(cfg.LookbackDays * float64(24*time.Hour)),
		Settle:   time.Duration(cfg.SettleSeconds * float64(time.Second)),
		MaxIdle:  time.Duration(cfg.MaxIdleSeconds * float64(time.Second)),
	}, state)
	return nil
}

func (p *plugin) handleUsage(record usageRecord) {
	start := record.RequestedAt
	if start.IsZero() {
		start = p.now().Add(-record.Latency)
	}
	end := start.Add(record.Latency)
	tokens := ledger.Tokens{
		Input:         record.Detail.InputTokens,
		Output:        record.Detail.OutputTokens,
		CacheRead:     max(record.Detail.CacheReadTokens, record.Detail.CachedTokens),
		CacheCreation: record.Detail.CacheCreationTokens,
	}
	if strings.EqualFold(record.Provider, "claude") {
		tokens.CacheRead = record.Detail.CacheReadTokens
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ledger == nil {
		return
	}
	usage := ledger.Usage{
		Auth:    record.AuthID,
		Key:     p.byKey[strings.TrimSpace(record.APIKey)].Name,
		Start:   start,
		End:     end,
		Windows: ledger.ParseWindows(record.ResponseHeaders, end),
	}
	if !record.Failed {
		usage.Cost = ledger.Cost(record.Provider, record.Model, tokens, p.cfg.ModelWeights)
	}
	if p.cfg.Debug {
		log.Printf("quota-share: usage auth=%q provider=%q model=%q key=%q failed=%v tokens=%+v cost=%.0f windows=%+v",
			record.AuthID, record.Provider, record.Model, usage.Key, record.Failed, tokens, usage.Cost, usage.Windows)
	}
	if usage.Auth == "" {
		return
	}
	p.ledger.Record(usage)
	p.dirty = true
}

func (p *plugin) pick(req schedulerPickRequest) schedulerPickResponse {
	scope, _ := req.Options.Metadata["caller_scope"].(string)
	p.mu.Lock()
	defer p.mu.Unlock()
	key, limited := p.byScope[strings.TrimSpace(scope)]
	if !limited || p.ledger == nil {
		return schedulerPickResponse{}
	}
	now := p.now()
	var excluded []string
	var reasons []string
	var retryAt time.Time
	for _, candidate := range req.Candidates {
		exhausted := p.ledger.Exhausted(key.Name, candidate.ID, now, key.capFor)
		if len(exhausted) == 0 {
			continue
		}
		excluded = append(excluded, candidate.ID)
		// The candidate frees up once every exhausted window has reset.
		var freeAt time.Time
		for _, share := range exhausted {
			if share.ResetAt.After(freeAt) {
				freeAt = share.ResetAt
			}
			reasons = append(reasons, fmt.Sprintf("%.0f%% of the %s window (cap %.0f%%), resets %s",
				share.Percent, share.Window, key.capFor(share.Window), share.ResetAt.UTC().Format(time.RFC3339)))
		}
		if retryAt.IsZero() || freeAt.Before(retryAt) {
			retryAt = freeAt
		}
	}
	if len(excluded) == 0 {
		return schedulerPickResponse{}
	}
	if len(excluded) < len(req.Candidates) {
		return schedulerPickResponse{ExcludeCandidates: excluded}
	}
	reason := fmt.Sprintf("%s has used its share of this subscription: %s", key.Name, strings.Join(reasons, "; "))
	log.Printf("quota-share: rejected a %s request for %s: %s", key.Name, req.Model, reason)
	return schedulerPickResponse{
		Handled:                 true,
		Reject:                  true,
		RejectCode:              RejectCode,
		RejectReason:            reason,
		RejectStatusCode:        http.StatusTooManyRequests,
		RejectRetryAfterSeconds: max(1, int(math.Ceil(retryAt.Sub(now).Seconds()))),
	}
}

// Status is the human-readable view written next to the state.
type Status struct {
	GeneratedAt time.Time   `json:"generated_at"`
	Keys        []KeyStatus `json:"keys"`
}

// KeyStatus is one limited key's shares.
type KeyStatus struct {
	Name   string        `json:"name"`
	Shares []ShareStatus `json:"shares"`
}

// ShareStatus is one key's share of one account window.
type ShareStatus struct {
	Account    string    `json:"account"`
	Window     string    `json:"window"`
	Percent    float64   `json:"percent"`
	Cap        *float64  `json:"cap,omitempty"`
	Measured   float64   `json:"measured_percent"`
	Estimated  float64   `json:"estimated_percent"`
	Total      float64   `json:"window_total_percent"`
	Outside    float64   `json:"outside_proxy_percent"`
	Calibrated bool      `json:"calibrated"`
	ResetsAt   time.Time `json:"resets_at"`
}

func (p *plugin) status() Status {
	now := p.now()
	status := Status{GeneratedAt: now.UTC()}
	for _, key := range p.cfg.Keys {
		keyStatus := KeyStatus{Name: key.Name, Shares: []ShareStatus{}}
		for _, auth := range p.ledger.Auths() {
			for _, share := range p.ledger.Shares(key.Name, auth, now) {
				entry := ShareStatus{
					Account:    auth,
					Window:     share.Window,
					Percent:    round2(share.Percent),
					Measured:   round2(share.Measured),
					Estimated:  round2(share.Estimated),
					Total:      share.Total,
					Outside:    round2(share.Outside),
					Calibrated: share.Calibrated,
					ResetsAt:   share.ResetAt.UTC(),
				}
				if limit := key.capFor(share.Window); limit >= 0 {
					entry.Cap = &limit
				}
				keyStatus.Shares = append(keyStatus.Shares, entry)
			}
		}
		status.Keys = append(status.Keys, keyStatus)
	}
	return status
}

func round2(value float64) float64 { return math.Round(value*100) / 100 }

// flush writes the state and status files when the ledger changed.
func (p *plugin) flush() {
	p.mu.Lock()
	if !p.dirty || p.ledger == nil {
		p.mu.Unlock()
		return
	}
	state, errState := json.Marshal(p.ledger.State())
	status, errStatus := json.MarshalIndent(p.status(), "", "  ")
	stateFile, statusFile := p.cfg.StateFile, p.cfg.StatusFile
	p.dirty = false
	p.mu.Unlock()
	if errState != nil || errStatus != nil {
		log.Printf("quota-share: encode state: %v %v", errState, errStatus)
		return
	}
	for file, data := range map[string][]byte{stateFile: state, statusFile: status} {
		if err := writeAtomic(file, data); err != nil {
			log.Printf("quota-share: write %s: %v", file, err)
		}
	}
}

func loadState(file string) (*ledger.State, error) {
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var state ledger.State
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("decode %s: %w", file, err)
	}
	return &state, nil
}

func writeAtomic(file string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), filepath.Base(file)+".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), file)
}
