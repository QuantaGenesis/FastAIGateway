# Egress proxies: design and implementation

This document specifies per-provider egress proxy support (HTTP, HTTPS, SOCKS5)
with multi-proxy pools, derived from a survey of three production systems.

## 1. Goal

Operators must be able to route **upstream provider requests** (the gateway's
outbound calls to OpenAI/Anthropic-compatible providers) through configurable
network proxies:

- define any number of named proxies (HTTP, HTTPS, SOCKS5) with credentials,
- assign an **ordered pool of one or more proxies to a provider**; requests to
  that provider are sent through the pool,
- rotate across pool members without restart, and recover automatically when a
  member goes down,
- manage everything from the admin UI with the same confidentiality guarantees
  as API keys (encrypted at rest, never shown again).

Non-goals for this revision: a global default proxy scope, subscription
imports, per-combo / per-key proxy scopes, IPv4/IPv6 family pinning, and an
active health prober. The data model and pick path are chosen so these can be
added without another migration of the hot path (see §9).

## 2. Prior art survey

| Aspect | new-api (v2025+) | OmniRoute (3.8) | Bifrost (2.8) |
|---|---|---|---|
| Storage | `proxy` URL string on each channel row | central `proxy_registry` table + `proxy_assignments` (scope: global/provider/account/combo/key) | `proxy_config` object on each provider |
| Schemes | http, https, socks5, socks5h | http, https, socks5 (+ hosted relay types) | none, http, socks5, environment |
| Multiple proxies | no (one per channel) | yes — pools per scope with rotation strategies (round-robin, random, sticky, latency) | no |
| Health | none (per-channel test button) | passive verdicts + scheduled probes, blocked history | none |
| Client cache | `map[canonical URL]*http.Client`, invalidated on edit | per-request dial (Node) | per-provider client |
| Secret handling | plaintext string in DB | plaintext columns | env-var references |

Design choices taken from each:

- **From new-api**: strict URL validation (scheme whitelist, host required,
  port 1–65535, no path/query/fragment) and the transport split —
  `http(s)` proxies set `Transport.Proxy = http.ProxyURL(u)`, while
  `socks5(h)` proxies install a `golang.org/x/net/proxy` dialer as
  `Transport.DialContext` and leave `Transport.Proxy` nil.
- **From OmniRoute**: a central registry of named proxies, pools assigned to
  providers, round-robin rotation with a monotonic cursor, and failure-driven
  liveness (passive, not probed).
- **From Bifrost**: the provider as the assignment scope. FastAIGateway has no
  accounts or per-request scopes, and its snapshot already groups clients,
  keys, and models under providers — a provider-level pool is the natural
  seam.

## 3. Data model

Two migrations, both following the existing schema conventions
(`combo_steps.key_ids` for the JSON-ID-list pattern, `endpoint_keys`
for the plaintext-preview + encrypted-secret pattern):

```sql
CREATE TABLE IF NOT EXISTS proxies (
  id           INTEGER PRIMARY KEY,
  name         TEXT NOT NULL UNIQUE,
  scheme       TEXT NOT NULL CHECK(scheme IN ('http','https','socks5','socks5h')),
  host         TEXT NOT NULL,             -- display form host[:port], no credentials
  url_encrypted BLOB NOT NULL,            -- full URL incl. credentials, AES-GCM
  enabled      INTEGER NOT NULL DEFAULT 1,
  created_at   INTEGER NOT NULL
);

ALTER TABLE providers ADD COLUMN proxy_ids TEXT NOT NULL DEFAULT '[]';
-- JSON array of proxy ids; order defines pool order; empty = direct egress
```

- `url_encrypted` holds the complete proxy URL (including `user:pass@`) sealed
  with the existing master-key cipher, exactly like provider API keys. The
  `scheme` and `host` columns are non-secret denormalized copies so list views
  and the snapshot build never need to decrypt, mirroring
  `endpoint_keys.key_prefix`.
- `providers.proxy_ids` mirrors `combo_steps.key_ids`: a JSON array of ids,
  ordered. Unknown ids are ignored at snapshot build (delete-safety without a
  FK); deleting a proxy scrubs it from providers in the same admin request.
- `socks5h` (remote DNS resolution) is accepted as a scheme and stored as-is;
  `golang.org/x/net/proxy` performs proxy-side resolution for SOCKS5 either
  way, but the two spellings are kept distinct so operators can port existing
  curl/new-api configuration verbatim.

### TLS interception: skip_tls_verify

Some proxies (corporate MITM boxes, traffic filters) terminate TLS and
re-present the target's hostname with their own certificate. The gateway's
end-to-end verification then fails with `tls: failed to verify certificate`
— the same situation `curl -k` exists for. Each proxy therefore carries a
`skip_tls_verify` flag (default off):

- it sets `InsecureSkipVerify` on that proxy's transport only; the direct
  path and all other proxies are untouched;
- toggling it rebuilds the cached client for that proxy (the cache entry is
  keyed by URL **and** TLS mode);
- the admin check endpoint and the hot path use the same client, so both
  honor the flag.

Security meaning: with the flag set, the TLS channel through that proxy is
unauthenticated — anything that can intercept the tunnel can impersonate the
upstream and read the provider API key. It is an explicit per-proxy trust
decision, surfaced as a visible "TLS skip" badge in the UI. Equivalent to
new-api's global `TLSInsecureSkipVerify`, but scoped per proxy.

## 4. Snapshot and routing

`state.Proxy` joins the immutable snapshot:

```go
type Proxy struct {
    ID      int64
    Name    string
    Scheme  string
    Host    string          // display form
    URL     string          // decrypted; never serialized
    Enabled bool
    Breaker *ProxyBreaker   // shared across rebuilds (derived-state map)
    Client  *http.Client    // cached per proxy id (derived-state map)
}
```

- `Provider.Proxies []*Proxy` — the ordered pool (enabled members only).
- One `*http.Client` per proxy, cached in the manager's derived-state map
  keyed by proxy id and reused across snapshots and providers. A proxy
  client depends only on the proxy URL, so sharing across providers is safe
  and keeps connection pools warm. The direct client cache is unchanged.
- One rotation cursor per provider (`atomic.Uint64`, in the derived-state
  map, so rotation position survives snapshot rebuilds).

**Pick rule** (`Provider.PickProxy(nowMS)`), executed once per upstream
attempt on the hot path:

1. Empty pool → direct client (behavior unchanged; no environment fallback is
   introduced, preserving today's semantics for existing deployments).
2. Round-robin: `start = cursor.Add(1)-1 % n`, walk members from `start`,
   take the first not in cooldown.
3. All members cooled → take the member whose cooldown expires earliest.
   Cooldown is a heuristic, not a verdict; best-effort is preferred over
   failing a request that may well succeed.
4. **Never fall back to direct egress when a pool is configured.** A pool
   expresses an operator intent (geo/egress control, IP hygiene); silent
   direct fallback would violate it and leak the host's real address.

**Failure semantics.** A dead proxy produces a connect error, i.e. attempt
status 0 → `classStepErr` in `route.Run`, which already excludes the step and
fails over to the next combo step, and already drives the provider-level
circuit. Within one request the gateway therefore behaves exactly as it does
today for an unreachable provider. Across requests, the cursor has advanced,
so the next request goes to the next pool member. The proxy's own breaker
(`ProxyBreaker`: consecutive-failure counter, exponential cooldown 10 s →
cap 10 min, reset on success — the same recovery shape as `ProviderState`)
stops the dead member from costing a failed attempt on every rotation cycle.

`KeyHealth.Apply` is deliberately **not** reused: it cools only on 401/403/429,
which is correct attribution for keys but would never cool a proxy on connect
errors, and changing it would mis-attribute provider outages to keys.

## 5. Transport construction

`internal/egress` owns validation and client construction:

- `Parse(raw)` — trim, `url.Parse`, lowercase scheme, whitelist
  `http|https|socks5|socks5h`, require host, validate port range, reject
  path/query/fragment, then apply default ports (`http` 80, `https` 443,
  `socks5(h)` 1080, following new-api).
- `Client(u)` — builds the same tuned transport as the direct path
  (`MaxIdleConns` 200/100, `IdleConnTimeout` 90 s, `TLSHandshakeTimeout`
  10 s, `ForceAttemptHTTP2`, TLS ≥ 1.2, redirects suppressed), with:
  - `http/https`: `Transport.Proxy = http.ProxyURL(u)`;
  - `socks5/socks5h`: `Transport.Proxy = nil`,
    `Transport.DialContext = proxy.FromURL(u, &net.Dialer{Timeout: 10s,
    KeepAlive: 30s})` (context-capable dialer, so request cancellation and
    the first-token timer keep working mid-connect).

A 10 s dial timeout is set explicitly on the forward dialer for all proxied
transports; a bare `http.Transport` has no connect timeout of its own, and a
dead proxy must fail fast enough for the failover loop to be useful.

## 6. Admin surface

| Route | Purpose |
|---|---|
| `GET /admin/api/proxies` | list with health (calls, errors, cooldown) |
| `POST /admin/api/proxies` | create `{name, url, enabled?}` |
| `PUT /admin/api/proxies/{id}` | update; omitted `url` keeps the stored secret |
| `DELETE /admin/api/proxies/{id}` | delete + scrub from all `providers.proxy_ids` |
| `POST /admin/api/proxies/{id}/check` | connectivity test through the proxy |

- Provider create/update accepts `proxy_ids`; the provider detail page edits
  the pool. `handleCheckKey`, `handleFetchModels`, and the combo test inherit
  proxying automatically because they all use the provider's client — the
  pool pick lives in one place (`upstreamCall`), so egress is consistent
  across inference, key checks, and model discovery.
- The check endpoint issues a GET (default target `https://api.openai.com/v1/models`,
  overridable) through the proxy: any HTTP status proves the tunnel; a
  connect error fails it. Latency is reported. The decrypted URL never
  leaves the process.
- Proxies appear in `/admin/api/health` alongside keys.

## 7. Security properties

- Proxy credentials are sealed with the master key (AES-GCM) like provider
  keys; the admin JSON never contains them; edits can keep the stored secret.
- The proxy URL is only decrypted into snapshot memory at build time.
- No silent direct fallback (§4) — egress intent cannot be silently violated.
- Strict URL validation blocks injection of paths/query strings into the
  proxy target and rejects unknown schemes at the API boundary.

## 8. Testing

- `egress.Parse` table tests: schemes, defaults, credentials, rejects.
- End-to-end through stub proxies: a test HTTP forward proxy and a minimal
  SOCKS5 server (RFC 1928 no-auth + user/pass) assert the request reaches the
  stub upstream **through** the proxy, that rotation distributes across two
  proxies, that a dead proxy fails over, and that credentials reach the SOCKS
  handshake.
- Store migration: fresh DB, pre-existing DB upgrade, delete-scrub.
- Admin: CRUD round-trip, keep-secret edit, check endpoint, provider
  `proxy_ids` update, health view.

## 9. Future work (kept cheap by this design)

- Rotation strategies (random/sticky/latency) — swap the cursor pick; the
  snapshot shape does not change.
- Global default scope — resolve at build time, pool stays per provider.
- Active probing — the breaker is already the only writer of liveness.
- IPv4/IPv6 pinning — dialer-level change in `egress`.
