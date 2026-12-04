# Fast AI gateway

A lightweight Go gateway for OpenAI and Anthropic APIs. It routes requests in
memory and ships with an admin UI in a single binary.

- **Routing** — use a combo to route a public model across providers, models,
  and API keys with strategies such as failover, weighted routing, and round robin.
- **API support** — OpenAI Chat Completions, Responses, and Embeddings.
  Anthropic Messages and token counting. Chat streams can bridge both formats.
- **Admin** — discover models, manage encrypted keys and client quotas, track
  usage, and copy ready-to-run cURL, Python, and Node.js requests.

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

## Releases

Push a tag on a commit containing the release workflow.

```sh
git tag -a v1.0.0 -m "Release v1.0.0"
git push origin v1.0.0
```

GitHub Actions runs the tests and attaches Linux, macOS, and Windows binaries
for AMD64 and ARM64, plus SHA-256 checksums. On Linux and macOS, use `chmod +x`
on the downloaded binary before running it.
