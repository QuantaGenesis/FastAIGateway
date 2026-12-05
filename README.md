# Fast AI gateway

A lightweight Go gateway for OpenAI and Anthropic APIs. It routes requests in
memory and ships with an admin UI in a single binary.

- **Routing** — use a combo to route a public model across providers, models,
  and API keys with strategies such as failover, weighted routing, and round robin.
- **API support** — OpenAI Chat Completions, Responses, and Embeddings.
  Anthropic Messages and token counting. Chat streams can bridge both formats.
- **Egress proxies** — send upstream traffic through HTTP/HTTPS/SOCKS5
  proxies. Multiple proxies per provider rotate round-robin and fail over
  automatically; credentials are encrypted at rest. See `PROXY_DESIGN.md`.
- **Admin** — discover models, manage encrypted keys and client quotas, track
  usage, copy ready-to-run cURL, Python, and Node.js requests, and test any
  combo end-to-end in a chat **Playground** that shows the raw upstream
  request, raw output, and latency per attempt.

## Quick start

Download a binary from GitHub **Releases** or build from source.

```sh
go build -o fastgateway .
./fastgateway
```

Open `http://localhost:8080/admin` using the password printed on first boot.
If you set `listen` in `config.yaml`, use that port.

1. Add a provider and its API keys, then fetch or add models.
2. Create a combo and set the model name clients will request.
3. Create a client key under **API Keys** and use **Request examples** to copy a request.

### Token usage and prices

The gateway uses upstream usage for quota, rate limits and cost. If a provider
omits a counter, recent requests show **estimated usage**. Text estimates use
an embedded tokenizer for recognized OpenAI models and a byte estimate for
other models or long tails. OpenAI and Anthropic clients receive the same
billable totals on translated routes. A retry counts as one client request
and includes the usage reported by each upstream attempt.

Set prices per million tokens on the provider's model list. Each model can
have separate input, output, cache read and cache write rates. Empty cache
rates inherit the input price. An explicit zero makes that cache operation free.

### Routing providers through proxies

Define proxies under **Proxies** as full URLs — `http://proxy.corp:8080`,
`socks5://user:pass@10.0.0.5:1080`, `socks4://host:1080` — or paste a whole
list with **Import list** (one URL per line; each line imports independently
with an automatic name, and duplicates or invalid lines are reported per
line). Then open a provider and assign one or more to its **Egress proxy
pool**. Every upstream call for that provider (inference, key checks, model
discovery) goes through the pool:

- members rotate round-robin per request;
- a proxy that fails to connect gets an escalating cooldown and is skipped;
- a pool never silently falls back to a direct connection — a configured
  egress path is honored even when every member is cooled (the soonest to
  recover is tried best-effort).

Proxy credentials are sealed with the gateway master key and are never
shown again after creation; edits can keep the stored URL. Use **Check** on
a proxy to verify the tunnel with one request, or **Test all** to check every
proxy with live per-row results and remove the failures in one click. Rows
are multi-selectable for bulk checks and deletion, **Clear all** empties the
registry, and the same multi-select delete is available for client API keys.
If the proxy intercepts TLS and re-presents the target with its own
certificate (the `curl -k` case), enable **Skip TLS verification** on that
proxy only.

## Releases

Push a tag on a commit containing the release workflow.

```sh
git tag -a v1.0.0 -m "Release v1.0.0"
git push origin v1.0.0
```

GitHub Actions runs the tests and attaches Linux, macOS, and Windows binaries
for AMD64 and ARM64, plus SHA-256 checksums. On Linux and macOS, use `chmod +x`
on the downloaded binary before running it.
