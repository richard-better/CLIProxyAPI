# quota-share

A CLIProxyAPI plugin that caps how much of each subscription window (Claude's 5-hour and
weekly limits, Codex's windows) a client key may use. Use it to share a subscription
without letting the other person use all of it.

## How it charges a key

Claude and Codex report each window's total utilization on every response, in whole
percent. The plugin charges keys with the growth those readings show, not with estimates
from token counts.

- **Gaps.** Consecutive readings cut a window cycle into gaps. A request runs from the
  last reading taken before it started to the first reading taken `settle_seconds` after
  it finished: upstream counted it somewhere in between.
- **Measured.** Runs of gaps where proxy requests kept running form measured intervals.
  Each interval's growth is split between its requests by cost. Readings are rounded, so a
  share is off by at most one percent per interval, and long busy stretches make one
  interval.
- **Outside.** A gap no proxy request runs through grew from use outside the proxy, such
  as the Claude app. Nobody is charged for it.
- **Estimated.** A gap with an idle stretch longer than `max_idle_seconds` may hold
  outside use too. That happens after the last request of a session, when the next reading
  comes hours later. The requests in such a gap are charged their cost times the window's
  rate, at most the gap's growth together. The rate is the measured growth per cost unit,
  over this cycle and the last `lookback_days`. Requests no reading covers yet are charged
  at the rate too.
- **Cost.** Each request's tokens are weighted at list-price ratios: cached reads 0.1,
  cache writes 1.25 and output 5 (Claude) or 8 (others) input tokens. Then they are
  scaled by a model weight (`model_weights`, default opus 5, sonnet 3, haiku 1, others 1).
  Costs only split growth between requests in the same interval, and set the rate.

When a key's share reaches its cap on every account that could serve a request, the
request fails with `429` and a `Retry-After` until the window resets. While another
account still has room, the plugin only steers the key away from the exhausted one.

**Send your own use through the proxy too.** The plugin can only split growth between
the requests it sees. Use from clients that bypass the proxy lands in intervals with
limited keys' requests whenever the two overlap, and is charged to them.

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
      # max_idle_seconds: 300
      # model_weights: { opus: 5, sonnet: 3, haiku: 1 }
      # debug: false # log a summary of every usage record, without keys
```

The state and status files default to `$XDG_STATE_HOME/cli-proxy-api-quota-share/`. Keep
them out of the proxy's auth directory, which treats every JSON file there as a credential.
`status.json` shows each key's share per account window: measured, estimated, the cap,\nand the growth from use outside the proxy.

## Quota endpoint

`GET /v0/resource/plugins/quota-share/quota` with `Authorization: Bearer <key>` shows a
limited key its own quota, so it can see when it will be stopped. Only the keys under
`keys` are accepted; any other token gets `401`. The response is T3 Code's HTTP quota
source format, so the key's owner can add the URL in T3 Code under Usage, Add HTTP source,
with the key as the bearer token:

```json
{
  "version": 1,
  "accounts": [
    {
      "id": "account-63defd47665b",
      "label": "Claude",
      "windows": [
        { "id": "7d", "kind": "weekly", "label": "Weekly", "usedPercent": 12.5, "resetsAt": "2026-12-08T01:00:00Z" }
      ]
    }
  ]
}
```

`usedPercent` is how much of the key's allowance in the window is gone. The allowance is the
rest of its cap, or the rest of the whole window when other use leaves less than that. A
window without a cap reports the window's utilization. Account IDs are hashes of the auth
IDs, which carry account emails.

## Build

```bash
nix build .#quota-share # from the repository root
# or
cd contrib/quota-share && go build -buildmode=c-shared -o quota-share.so .
```

The plugin is its own Go module and speaks the plugin JSON contract through the types in
`abi.go`. It does not import the proxy module, so proxy changes do not change its
`vendorHash`.
