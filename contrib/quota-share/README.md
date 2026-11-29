# quota-share

A CLIProxyAPI plugin that caps how much of each subscription window (Claude's 5-hour and
weekly limits, Codex's windows) a client key may use. Use it to share a subscription
without letting the other person use all of it.

## How it charges a key

Claude and Codex report each window's total utilization on every response, in whole
percent. That total also moves with use outside the proxy, so the plugin never charges a
key with what the total did. It charges the key with its own tokens times a learned rate.

- **Cost.** Each request's tokens are weighted at list-price ratios: cached reads 0.1,
  cache writes 1.25 and output 5 (Claude) or 8 (others) input tokens. Then they are
  scaled by a model weight (`model_weights`, default opus 5, sonnet 3, haiku 1, others 1).
- **Rate.** For two readings A and B of a window, the requests that started after A
  finished and finished `settle_seconds` before B started are certainly in the change B-A.
  Outside use only adds to the change, and rounding adds at most one percent. So
  `(B - A + 1%) / cost` is an upper bound of the true percent per cost unit. The plugin
  keeps the smallest bound seen in the last `lookback_days`. That bound reaches the true
  rate whenever the proxy is the only user of the subscription for a while. Otherwise it
  overcharges the limited key rather than undercharging it.
- **Calibration.** A pair only counts once its change spans `min_calibration_steps`
  percent (default 5), so rounding inflates the rate by at most 20%. Until then, the
  window is uncalibrated and does not limit the key. The key's own use moves the window,
  so calibration finishes early in its use.
- **Share.** A key's share of a window cycle is its cost since the cycle started times
  the rate. When the share reaches the cap on every account that could serve a request,
  the request fails with `429` and a `Retry-After` until the window resets. While another
  account still has room, the plugin only steers the key away from the exhausted one.

Model weights are an approximation. If the limited key uses a model whose real price
ratio differs from its weight, its share is off by that ratio.

## Configuration

```yaml
plugins:
  enabled: true
  dir: /path/to/plugin/dir # holds quota-share.so
  configs:
    quota-share:
      enabled: true
      priority: 1
      keys:
        - name: guest
          key: sk-... # a client key from access.api-keys
          max_percent: 25 # of every window
          windows: { 5h: 40 } # optional per-window caps
      # Optional:
      # state_file: ~/.local/state/cli-proxy-api-quota-share/state.json
      # status_file: ~/.local/state/cli-proxy-api-quota-share/status.json
      # lookback_days: 14
      # settle_seconds: 30
      # min_calibration_steps: 5
      # model_weights: { opus: 5, sonnet: 3, haiku: 1 }
      # debug: false # log a summary of every usage record, without keys
```

The state and status files default to `$XDG_STATE_HOME/cli-proxy-api-quota-share/`. Keep
them out of the proxy's auth directory, which treats every JSON file there as a credential.
`status.json` shows each key's share, cap and calibration per account window.

## Build

```bash
nix build .#quota-share # from the repository root
# or
cd contrib/quota-share && go build -buildmode=c-shared -o quota-share.so .
```

The plugin is its own Go module and speaks the plugin JSON contract through the types in
`abi.go`. It does not import the proxy module, so proxy changes do not change its
`vendorHash`.
