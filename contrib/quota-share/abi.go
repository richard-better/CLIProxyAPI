package main

import (
	"net/http"
	"time"
)

// The plugin speaks CLIProxyAPI's plugin RPC, a JSON contract, through the types below.
// They mirror the subset of sdk/pluginapi and sdk/pluginabi it uses, so the plugin does
// not build against (and vendor a copy of) the proxy module.

const (
	abiVersion    = 1
	schemaVersion = 11

	methodPluginRegister     = "plugin.register"
	methodPluginReconfigure  = "plugin.reconfigure"
	methodPluginShutdown     = "plugin.shutdown"
	methodUsageHandle        = "usage.handle"
	methodSchedulerPick      = "scheduler.pick"
	methodManagementRegister = "management.register"
	methodManagementHandle   = "management.handle"
)

// usageRecord is pluginapi.UsageRecord.
type usageRecord struct {
	Provider        string
	Model           string
	APIKey          string
	AuthID          string
	RequestedAt     time.Time
	Latency         time.Duration
	Failed          bool
	Detail          usageDetail
	ResponseHeaders http.Header
}

// usageDetail is pluginapi.UsageDetail.
type usageDetail struct {
	InputTokens         int64
	OutputTokens        int64
	CachedTokens        int64
	CacheReadTokens     int64
	CacheCreationTokens int64
}

// schedulerPickRequest is pluginapi.SchedulerPickRequest.
type schedulerPickRequest struct {
	Model      string
	Options    schedulerOptions
	Candidates []schedulerCandidate
}

type schedulerOptions struct {
	Metadata map[string]any
}

type schedulerCandidate struct {
	ID string
}

// schedulerPickResponse is pluginapi.SchedulerPickResponse in its snake_case form.
type schedulerPickResponse struct {
	Handled                 bool     `json:"handled"`
	Reject                  bool     `json:"reject,omitempty"`
	RejectCode              string   `json:"reject_code,omitempty"`
	RejectReason            string   `json:"reject_reason,omitempty"`
	RejectStatusCode        int      `json:"reject_status_code,omitempty"`
	RejectRetryAfterSeconds int      `json:"reject_retry_after_seconds,omitempty"`
	ExcludeCandidates       []string `json:"exclude_candidates,omitempty"`
}

type registration struct {
	SchemaVersion uint32       `json:"schema_version"`
	Metadata      metadata     `json:"metadata"`
	Capabilities  capabilities `json:"capabilities"`
}

// metadata is pluginapi.Metadata.
type metadata struct {
	Name             string
	Version          string
	Author           string
	GitHubRepository string
}

type capabilities struct {
	Scheduler     bool `json:"scheduler"`
	UsagePlugin   bool `json:"usage_plugin"`
	ManagementAPI bool `json:"management_api"`
}

// managementRegistration is the plugin side of pluginapi.ManagementRegistrationResponse.
type managementRegistration struct {
	Resources []resourceRoute `json:"resources,omitempty"`
}

// resourceRoute is pluginapi.ResourceRoute. The host serves it without authentication.
type resourceRoute struct {
	Path string
}

// managementRequest is pluginapi.ManagementRequest.
type managementRequest struct {
	Method  string
	Path    string
	Headers http.Header
}

// managementResponse is pluginapi.ManagementResponse.
type managementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}
