# fastgateway

A single-binary, single-admin LLM API gateway in Go. Built as a fast, minimal
alternative to OmniRoute/new-api: the database is **never on the request
path**, and routing is a first-class object — combos that select providers,
API keys, and a strategy. The original v2 design is in [DESIGN.md](DESIGN.md).

## Features

- **Providers** — any OpenAI-compatible or Anthropic-compatible endpoint.
  Bulk key pools (one row per key: weight, RPM/TPM limits, cooldowns),
  AES-256-GCM encryption at rest.
- **Models (provider catalog)** — auto-discovery via the provider's
  `/v1/models` or manual add; per-provider uniqueness, so the same model name
  can exist on two providers (failover requires it); optional $/1M-token
  prices for cost stats and the `cost` strategy.
- **Combos** expose a public model name or glob. Each step selects a provider,
  an upstream model, a key subset, a weight and a fallback tier. Lower tiers
  run first. Steps in one tier use the combo strategy (`failover`,
  `fill_first`, `round_robin`, `weighted`, `random`, `least_used`,
  `latency`, `cost` or `sticky`). Within a step, `weighted` rotates keys by
  weight and `ordered` uses the first eligible key. Explicit key lists keep
  their configured order. The whole provider pool uses key ID order.
- **Example combo**. Put A and B in tier 0 with weights 70 and 30 under
  `weighted`. Put C in tier 1. Set A's key selection to `ordered` to use A1
  before A2. The attempt budget applies across both tiers and all keys.
- **Recovery**. A key's 401/403/429 immediately updates its cooldown. A 429
  honors Retry-After. Providers have an optional concurrency cap. Five
  consecutive transport/server failures pause the provider for ten seconds,
  then a single probe checks recovery. Streaming failover buffers the
  preamble until content or a terminal event. Once output is committed an
  interrupted stream ends with a protocol error.
- **Endpoint keys**. Client-facing keys support per-minute request/token limits,
  a lifetime token quota, model allowlists, and a default combo.
- **Inference formats**. Native requests preserve model-specific fields,
  images, reasoning, tools and SSE events. The gateway rewrites the model to
  the selected upstream name. Provider base URLs accept an optional `/v1`.
  OpenAI routes include Chat Completions, Responses creation and embeddings.
  Anthropic routes include Messages and token counting. `GET /v1/models`
  lists the gateway's publicly served names.
- **Cross-format chat**. Chat Completions and Messages translate text,
  system instructions, common generation options, images, function tools,
  tool results and incremental tool calls in both directions. Options that
  require a native format select a compatible step. The gateway returns a
  client error if the combo has none. Responses, embeddings and Anthropic
  token counting require their native upstream format.
- **Accounting**. Completed calls update minute buckets in memory; SQLite
  commits batches every second and at graceful shutdown. Failed batches are
  retried. A process or machine crash can lose the uncommitted batch.
  Native usage is taken from JSON or SSE when supplied. Token figures are
  estimates when the upstream omits usage. Lifetime quota totals survive
  history retention.
- **Admin UI** — embedded SPA (no build step), monochrome theme, with a
  login gate. Dashboard: six KPI cards (requests, failed, success rate,
  in/out tokens, cost), a Requests/Tokens/Errors chart, breakdown tables by
  provider and by API key (requests, failures, tokens, quota), per-upstream
  key attempt/error statistics with cooldowns, top models, and a recent
  request log with an errors-only filter. Providers (card grid → detail
  with single/bulk key import, live cooldown timers, model catalog with
  fetch + prices), Combos (builder with strategy cards, step rows for
  provider/model/key multi-select, ordering, dry-run test), API Keys
  (copy key, request examples, limits, quota bars).

## Quick start

```sh
go build -o fastgateway .
./fastgateway -config config.yaml
```

Minimal `config.yaml`:

```yaml
listen: :8080
db_path: fastgateway.db
# master_key: <base64 32 bytes>  # or set FASTGATEWAY_MASTER_KEY; otherwise generated into master.key
# admin_password: <change on first boot>  # or FASTGATEWAY_ADMIN_PASSWORD; generated+printed if unset
# body_limit_mb: 16
# first_token_timeout_ms: 30000  # streaming attempt; 0 disables this separate timer
# max_inflight: 2000
# endpoint_max_inflight: 256
# usage_retention_days: 90
# recent_log_size: 1000
```

On first boot the admin password is generated and printed once. Then:

1. Open `http://localhost:8080/admin`, sign in.
2. Add a provider (base URL + OpenAI/Anthropic format), paste API keys
   (one per line).
3. "Fetch models" or add models manually; set prices if you want cost stats.
4. Create a combo: pick the public name clients will use (exact or `*`
   pattern), then add steps — provider → model → keys (all or a subset) —
   and a strategy. Test the plan.
   Combo timeout covers the full upstream operation, including retries and streaming.
5. Open **API Keys**, create a key, and save it. Under **Request examples**,
   choose the key, model, API format, and language, then click **Copy code**.
   The examples use the gateway address in your browser. To copy the key itself
   later, click **Copy key** in its table row. Fastgateway encrypts new keys
   using the gateway master key. For keys created before this upgrade, choose
   **Save original key** and enter the original value once. If that value is
   lost, its stored hash cannot recover it.

Databases from fastgateway v1 are migrated automatically on boot: models
become per-provider catalog entries (upstream names kept), combinations and
their members become combos with steps (all-keys pools).

## Verification

Run `go test -race ./...` and `go vet ./...`. The HTTP integration tests
use local stub providers and temporary databases. They exercise native and
cross-format chat, stream framing, tool calls, cooldowns, quota persistence,
and failover before and after the first content event.

For routing microbenchmarks run
`go test ./internal/route -run '^$' -bench . -benchmem`.
Use `cmd/stub-upstream` for end-to-end JSON throughput measurements.
