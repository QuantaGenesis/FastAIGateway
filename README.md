# Fast AI gateway

A lightweight Go gateway for OpenAI and Anthropic APIs. It routes requests in
memory and ships with an admin UI in a single binary.

![Dashboard — recent requests, usage history, and token usage at a glance](images/Screenshot_1.png)

![Playground — test any combo end-to-end with the raw upstream request, raw output, latency, and the proxy used](images/Screenshot_2.png)

- **Routing** — use a combo to route a public model across providers, models,
  and API keys with strategies such as failover, weighted routing, and round robin.
- **API support** — OpenAI Chat Completions, Responses, and Embeddings.
  Anthropic Messages and token counting. Chat streams can bridge both formats.
- **Egress proxies** — send upstream traffic through HTTP/HTTPS/SOCKS5
  proxies. Multiple proxies per provider rotate round-robin and fail over
  automatically. Credentials are encrypted at rest.
- **Admin** — discover models, manage encrypted keys and client quotas, track
  usage, copy ready-to-run cURL, Python, and Node.js requests, and test any
  combo end-to-end in a chat **Playground** that shows the raw upstream
  request, raw output, latency, and the name of the proxy used for each
  proxied attempt.

## Quick start

### Install on Linux

Download and run the installer from the latest GitHub release.

```sh
curl -fL --retry 2 -o deploy.sh https://github.com/QuantaGenesis/FastAIGateway/releases/latest/download/deploy.sh &&
  sh deploy.sh
```

On first install, choose Docker or a native background process, the bind address
and port, then enter the admin password twice. Both entries are hidden.
With the defaults, open `http://127.0.0.1:8989/admin`.
If you press Enter at the first password prompt, find the generated password in `docker logs fastaigateway`
or at the log path printed by the native installer.

When the installer finds `./fastgateway.db`, imports data from `FASTGATEWAY_DATA_DIR`,
or adopts an existing container, sign in with the existing admin password. Upgrades
also reuse those credentials. On a fresh install, setting `FASTGATEWAY_ADMIN_PASSWORD`
supplies the password and skips the prompt.

To upgrade, run `sh deploy.sh` again when a brief interruption is acceptable.
The installer reuses your settings and migrates a copy of your SQLite data.

### Reset the admin password

On the deployment host, run the following command as the user who installed the gateway.
If you selected a custom installation with `FASTGATEWAY_HOME` or `FASTGATEWAY_CONTAINER`,
use the same setting here.

```sh
sh deploy.sh passwd
```

Enter the new password once. The reset works even if you have forgotten the old password.
It updates the admin credential in the active SQLite database while the gateway serves
API traffic. API keys and the master key keep working. Sign in to the admin UI again.

If your copy of `deploy.sh` predates this command, fetch the current installer and
run the password action directly.

```sh
curl -fL --retry 2 -o deploy.sh https://github.com/QuantaGenesis/FastAIGateway/releases/latest/download/deploy.sh &&
  sh deploy.sh passwd
```

For older gateways such as v1.0.5, the installer downloads a checksum-verified
helper. The installed gateway stays on its current version. On these older gateways,
sessions that were already signed in last until logout, expiry, or the next restart.
Gateways with built-in password-change support invalidate old sessions immediately.

If an imported service sets `admin_password` in its YAML or `FASTGATEWAY_ADMIN_PASSWORD`
in its startup environment, clear that setting first so it cannot restore the old
password on restart. A Docker container with a fixed password in its environment must
be recreated during a maintenance window. A default installation needs no config file.

### Run a binary or build from source

Download a binary from GitHub **Releases** or build from source.

```sh
go build -o fastgateway .
./fastgateway
```

Open `http://localhost:8080/admin` using the password printed on first boot.
If you set `listen` in `config.yaml`, use that port.

### Configure the gateway

1. Add a provider and its API keys, then fetch or add models.
2. Create a combo and set the model name clients will request.
3. Create a client key under **API Keys** and use **Request examples** to copy a request.

### Sync a provider's models

Under **Providers**, open a provider and choose **Fetch models**. Each fetch
syncs that provider's catalog with the models visible to its first available
API key. If keys have different model access, use separate providers for them.

- **Manual models are always kept during sync.** Use **Add model** for a
  promotional ID the provider omits, or **Mark manual** to keep an existing
  fetched model. The lock in the **Source** column marks protected models.
  They stay manual even if the provider lists the same ID later. Choose
  **Use provider list** to let future fetches remove the model again.
- New IDs are added as enabled **Fetched** models. Existing IDs keep their
  prices, manual token limits, enabled state and combo steps. Each successful
  fetch refreshes provider-reported limits even when the IDs stay the same.
- Only missing **Fetched** models and their combo steps are deleted. A combo
  with no steps stays editable and stops serving requests. Add a step to
  route to a replacement model.
- The gateway reads all pages before applying changes in one transaction.
  A failed request or invalid response leaves the catalog unchanged. An empty
  list requires separate confirmation before clearing fetched models.

The admin API uses `POST /admin/api/providers/{id}/models/fetch`. It returns
`total` (unique upstream IDs), `manual_kept` (manual IDs absent upstream),
`created`, `matched` (existing IDs in the upstream list),
`updated` (existing models whose reported metadata changed),
`deleted` and `removed_steps`. The final catalog size is
`total + manual_kept`. If an empty list would remove fetched models, the API
returns HTTP 412. Retry with `?allow_empty=true` to fetch again and allow an
empty result. To change a model's sync behavior, send
`PUT /admin/api/models/{id}/source` with `{"source":"manual"}` or
`{"source":"fetched"}`.

### Context windows, output limits and image input

After upgrading, open **Providers** and choose **Refresh metadata** for each
provider used by your combo. This updates existing IDs that the provider
still lists. It keeps all models, combo steps, prices and manual overrides
intact, even if the upstream key has limited access. The equivalent request
is `POST /admin/api/providers/{id}/models/refresh`. Its response includes
`total`, `matched` and `updated`. Use **Fetch models** for a full catalog sync.

Open **Combos** and expand the context line to see each step's contribution,
including fallback tiers. Follow the provider link to fix an unknown limit.
The admin API includes this breakdown with `GET /admin/api/combos?discovery=true`.
In Oh My Pi, run `omp models refresh` and check the public name with
`omp models find fpt-glm --json`, replacing `fpt-glm` with your alias.

The line below each model ID shows its effective context window and maximum
output in tokens. Click it to override either value. Clear a field and save
to follow the provider again. Overrides survive syncs and upgrades, including
context windows set in older versions. **Mark manual** controls whether a
model stays in the catalog independently of its token limits.

`GET /v1/models` publishes limits under each public name. For example, a
single-step combo pointing to a model with a 1,048,576-token context and a
128,000-token output limit returns an entry like this.

```json
{
  "id": "fpt-glm",
  "object": "model",
  "owned_by": "fastgateway",
  "context_length": 1048576,
  "max_completion_tokens": 128000,
  "input_modalities": ["text", "image"]
}
```

The gateway uses the smallest context and output limits independently across
all enabled steps of the resolved combo. If any step lacks a limit, the
gateway omits that field. The advertised output never exceeds a known
context window. Only input types reported by every step are advertised.
These values guide client planning. Prompts and generation parameters pass
through without truncation or adjustment for these limits.

A client key pinned to a combo receives that combo's metadata. A key with
an allowlist sees only its routable names, including concrete names served
by a wildcard. Without a key, discovery lists public exact names.

Discovery reads `context_length`, `context_window`, `max_model_len`,
`max_context_length`, `metadata.context_window` and `top_provider.context_length`
for context. When a provider supplies only split budgets, the gateway sums
`limits.max_input_tokens` and `limits.max_output_tokens`. Output comes from
`max_completion_tokens`, `max_output_tokens`, `limits.max_output_tokens` or
`top_provider.max_completion_tokens`, with `max_tokens` as a fallback.
Conflicting explicit limits use the smallest positive integer per field.
The gateway takes the intersection of `input_modalities` at the top level,
under `architecture` and under `metadata`, considering only valid arrays.
It falls back to an `input` array when these fields are unavailable.

For a matching ID, missing or invalid values become unknown after a
successful refresh. Failed requests leave saved metadata intact.
Changing the upstream model ID, provider, base URL or protocol clears the
previous report. Refresh metadata again to discover the new limits.

The admin API exposes the latest report in `provider_limits`. To change only
the overrides, send both fields to `PUT /admin/api/models/{id}/limits`.
For example, `{"context_window":0,"max_output_tokens":8192}` follows the
provider's context window and overrides the maximum output. Use zero for
both fields to reset both overrides.

### Test a combo in Playground

Select a combo and client API key. Turn on **Stream** to see the reply as it
arrives, or leave it off to receive a single JSON response. **Stop** cancels
the request. The report shows each provider attempt and the gateway exchange.
Raw stream previews are capped at 64 KiB each.

**Max output tokens** starts at 4,096 in Playground. Clear it to use the
provider default. If a provider rejects a non-streaming request because its
default exceeds the output limit, set a smaller value or turn on **Stream**.

If a provider returns HTTP 529 and failover cannot recover, the client
receives HTTP 503. The attempt report keeps the original status. Honor the
`Retry-After` header when present. If every eligible key is cooling down
after HTTP 429, the gateway returns HTTP 503 with the number of seconds
until the first key leaves cooldown.

### Logs and retention

| Data | Default retention |
|---|---|
| **Dashboard → Recent requests** | The latest 1,000 requests in RAM, cleared at restart. Each entry contains metadata such as model, status and token counts. Endpoint and model labels are limited to 256 bytes each. |
| **Dashboard usage history** | Per-minute aggregates in SQLite for 90 days, pruned hourly. Lifetime token totals per API key are kept for quota accounting. SQLite can reuse the freed space. |
| **Docker service logs** | For the Docker Engine’s `json-file` and `local` drivers, the installer sets a 5 MiB rotation threshold and keeps two files per container. Other drivers follow the host’s logging policy. |
| **Native service logs** | Per release, the installer writes `gateway.log` and keeps one rotated file, `gateway.log.1`, up to 5 MiB each. |

Set `recent_log_size` in `config.yaml` to change the RAM history (maximum 10,000).
Set it to `0` to disable recent requests while continuing to track usage and quotas.
Set `usage_retention_days` to change the SQLite history window. Restart the
gateway to apply configuration changes. The new installer's service-log limits
apply when it starts a native process or creates a Docker container.

### Token usage and prices

The gateway uses upstream usage for quota, rate limits and cost. If a provider
omits a counter, recent requests show **estimated usage**. Text estimates use
an embedded tokenizer for recognized OpenAI models and a byte estimate for
other models or long tails. OpenAI and Anthropic clients receive the same
billable totals on translated routes. A retry counts as one client request
and includes the usage reported by each upstream attempt.

Under **Dashboard → Token usage**, the total is input plus output. The chart
separates reported cache reads and writes from the remaining input, so each
token appears once. The percentage is reported cache reads divided by all
input in the selected range. Older records and providers that omit cache
details contribute to **Other input**. A dash means no cache activity was
recorded in the range. Cache counters share the existing per-minute batch
write to SQLite.

Set prices per million tokens on the provider's model list. Each model can
have separate input, output, cache read and cache write rates. Empty cache
rates inherit the input price. An explicit zero makes that cache operation free.

### Routing providers through proxies

Define proxies under **Proxies** as full URLs — `http://proxy.corp:8080`,
`socks5://user:pass@10.0.0.5:1080`, `socks4://host:1080` — or paste a whole
list with **Import list** (one URL per line; each line imports independently
with an automatic name, and duplicates or invalid lines are reported per
line). On the provider detail page, open **Egress proxy pool → Add proxies**.
Choose individual proxies or **Select all**, then **Add selected** to append
them in list order. The picker offers enabled proxies outside the current pool.
Use **Remove all** in the same panel to detach every proxy from this provider.
Once you confirm, new requests to this provider connect directly. The proxies
remain available under **Proxies** and in any other provider pools that use them.

**Proxies → Auto-delete settings** enables a cleanup that runs once a minute,
even with the admin UI closed. It starts disabled. A proxy becomes eligible
after its 101st routed call when its connection success rate is strictly below
the configured percentage (default **60%**). A completed HTTP connection counts
as a success even if the upstream API returns an error. Manual proxy checks
are excluded. Calls and errors are counted across providers and reset on
gateway restart or when the proxy URL or TLS verification setting changes.

Auto-delete removes the proxy from every provider pool. If it removes a
provider’s last proxy, new connections through that provider are blocked,
including after restart. Open **Egress proxy pool** on the provider to add a
replacement or select **Use direct connection**.

Under **API keys**, **Check all** checks up to four keys concurrently, honoring
a lower concurrency setting on the provider. Each row shows its own verdict.
Every upstream call for that provider (inference, key checks, model
discovery) goes through the pool:

- members rotate round-robin per request;
- a proxy that fails to connect gets an escalating cooldown and is skipped;
- a pool never silently falls back to a direct connection — a configured
  egress path is honored even when every member is cooled (the soonest to
  recover is tried best-effort).

Proxy credentials are sealed with the gateway master key and are never
shown again after creation; edits can keep the stored URL. Use **Check** on
a proxy to verify the tunnel with one request, or **Test all** to check every
proxy. The gateway checks up to eight proxies concurrently and shows each result as
it arrives. **Stop** cancels the running batch. **Check target** accepts an HTTP or HTTPS URL
for individual, selected, and bulk checks. The default is `https://api.openai.com/v1/models`.
A connection error or HTTP 403 marks the check as failed. HTTP 401 from a target
requiring authentication counts as reachable. Rows
are multi-selectable for bulk checks and deletion, **Clear all** empties the
registry, and the same multi-select delete is available for client API keys.
If the proxy intercepts TLS and re-presents the target with its own
certificate (the `curl -k` case), enable **Skip TLS verification** on that
proxy only.

## License

Fast AI gateway is available under the [MIT License](LICENSE). You can use,
modify, and distribute it, including in commercial products. Keep the copyright
and license notices with copies or substantial portions of the software.
