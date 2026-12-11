# SearchHub

SearchHub is a single Go binary that pools many API keys for web search providers (Tavily, Exa, Parallel, Brave, Firecrawl, Jina) and shares them with people and AI agents. It has four front doors:

1. **MCP server** at `/mcp` (Streamable HTTP, stateless) and over stdio, with three tools: `web_search`, `web_extract` and `search_status`.
2. **REST search API** at `/v1/search`, `/v1/extract` and `/v1/status`. It does the same work as the MCP tools, for agents that use plain HTTP (see the agent skill in `web/skill/`).
3. **Provider-compatible proxy** at `/tavily/…`, `/exa/…`, `/firecrawl/…`, `/parallel/…`, `/brave/…` and `/jina/…`. Callers use the real provider API with a SearchHub client key, and the proxy swaps in a pooled provider key.
4. **Web UIs:** the admin console at `/` and the client self-service portal at `/portal`.

It was designed after comparing three open-source projects (aggregate-search-mcp, websearch-mcpserver, unified-search-mcp); no code was copied from them.

If `DEPLOY.local.md` exists, read it: it holds notes about the machine this checkout is deployed on (it is git-ignored).

## Build, test, run

```bash
make build                            # -> bin/searchhub (Go 1.26; use GOTOOLCHAIN=go1.26.0 with an older local Go)
go test -race ./...
go vet ./...
./bin/searchhub serve -config searchhub.yaml
```

- **Listen address:** `127.0.0.1:8790` by default. Keep `data_dir` out of synced folders: the database holds provider keys.
- **Deployment examples:** `deploy/` (systemd unit, nginx and Caddy reverse-proxy configs). Behind a proxy, set `public_url`.
- **Other CLI commands:**
  - `search`, `extract`: run a query from the terminal.
  - `keys list|add|test`: manage pooled provider keys.
  - `client add NAME`: create a client key.
  - `admin-token`: print the admin token.
  - `stdio`: serve MCP over stdio.

There is no build step for the UI: it is plain HTML, CSS and JS, embedded with `go:embed`. UI changes need a Go rebuild.

## Layout

| Path | What it does |
|---|---|
| `cmd/searchhub/main.go` | CLI entry point. It wires config, store, key pool, engine, access manager and admin server; imports keys from config and environment at start; refreshes quotas every 6 h. |
| `internal/config` | YAML config, environment overrides (`SEARCHHUB_LISTEN`, `SEARCHHUB_DATA_DIR`, `SEARCHHUB_ADMIN_TOKEN`, `SEARCHHUB_PUBLIC_URL`, `<PROVIDER>_API_KEYS`), runtime `Settings` held in `Live` (RWMutex). |
| `internal/store` | SQLite (modernc, pure Go, WAL mode, file mode 0600). Tables: `keys` (with persisted cooldown state), `usage_daily`, `requests` (activity log), `clients` (hashed keys plus limits), `client_usage`, `job_keys`, `settings`. |
| `internal/apierr` | Error kinds: invalid, quota, rate, transient, bad_request, canceled. `Classify(status, body)` and `Retry-After` parsing. |
| `internal/keypool` | Leases provider keys, with three strategies (round_robin, fill_first, least_used). Cooldowns are persisted and only ever extended; repeated 429s back off exponentially up to ×16. Optional per-key daily and monthly caps, a per provider\|op circuit breaker, quota tracking, and `AcquireID` for job affinity. |
| `internal/providers` | One adapter per provider behind the `Provider` interface (Info, Search, Extract, Check). The shared `do()` sets timeouts, blocks redirects, caps bodies at 16 MB, classifies errors and redacts keys. |
| `internal/search` | `Engine`. `callProvider` rotates keys: a key problem moves to the next key; a transient error is retried once with another key; anything else stops. Strategies are fallback (by provider order or rotation) and fanout (weighted reciprocal-rank fusion with a consensus boost and URL normalisation). TTL caches; extract falls back across providers, pages long results and has a dead-domain DNS check. `Allowed` limits a client to certain providers. |
| `internal/mcpserver` | MCP tools. `SearchIn.Validate` / `RunSearch` (and the extract equivalents) are shared with the REST API. Output is sanitised and wrapped in `<untrusted_web_content>`. A `Guard` hook enforces client limits on each tool call. |
| `internal/access` | Client authentication and limits: a token bucket for requests per minute, in-memory day and month counters loaded from `client_usage`, a provider allow-list, MCP and proxy switches, expiry. `Check` applies the static rules; `Allow` also counts the request. |
| `internal/proxy` | Provider-compatible reverse proxy. It finds the client key wherever the provider's SDK puts it (Bearer header, `x-api-key`, `X-Subscription-Token` or a Tavily `api_key` body field), strips it, and forwards with a pooled key. On invalid, quota or rate errors it retries with another key; 4xx request errors pass through unchanged. Async job IDs are saved so polls use the key that created the job. |
| `internal/admin` | HTTP mux: `/mcp` auth, `/v1/*`, proxy routes, `/skill/*` (templated with the base URL), the admin JSON API under `/api/*`, the portal API under `/api/portal/*`, and the SPA. |
| `web/ui` | `index.html`/`app.js`: the admin SPA, with hash routes dashboard, keys, routing, playground, activity and agents (Clients & access). `portal.html`/`portal.js`: the client portal. |
| `web/skill` | The agent skill (`SKILL.md`, `searchhub.py`, `install.sh`). `{{BASE_URL}}` is filled in when served from `/skill/<file>`. |

## Security model (keep these invariants)

- **Client keys:**
  - `shub_` + 24 random bytes; only the SHA-256 hash is stored, and the key is shown once.
  - Never forwarded to providers.
  - Provider keys are never shown to clients.
  - Keys are redacted from upstream error bodies before those bodies are returned.
- **Host header check:** `admin.Server.allowedHost` rejects Host headers other than localhost or the `public_url` host when the server listens on loopback (DNS-rebinding protection). The MCP SDK's own check is turned off in `main.go` because it would reject the public hostname.
- **Keyless ("open") access is allowed only when all of these hold** (`admin.Server.open`):
  - no client keys exist;
  - the server listens on loopback;
  - `public_url` is unset;
  - the request carries no reverse-proxy headers.

  `public_mcp: true` overrides this and is not recommended.
- **Admin console:**
  - Signs in with the admin token, compared in constant time.
  - The session cookie is HMAC-signed, HttpOnly, SameSite=Strict, and Secure behind HTTPS.
  - Writes require the `X-Requested-With: searchhub` header (CSRF protection).
  - Pages are sent with a CSP header.
- **Failed sign-ins** (admin, admin bearer and portal) are throttled to 10 per IP and 100 overall per 15 minutes. Behind the local nginx, the client IP comes from `CF-Connecting-IP` or `X-Real-IP`, and only when the direct peer is loopback.
- **Outbound requests:** the HTTP clients never follow redirects, and the proxy only talks to fixed provider hosts. An admin-set `base_url` per provider overrides that host, which tests use.
- **Web content** reaching agents is wrapped in `<untrusted_web_content>`, with control and format characters stripped.

## Limits and counting

- One MCP `web_search`/`web_extract` call, one `/v1` search or extract, or one proxied request counts as one request against a client's per-minute, daily and monthly limits.
- `search_status` and `/v1/status` are free.
- Over a limit, HTTP surfaces get 429 with `Retry-After`; MCP gets a tool error that says when to retry.

## Tests

- **`internal/search/engine_test.go`:** a fake provider whose behaviour is chosen by the key suffix (`rate`, `quota`, `nocredit`, `bad`, `boom`). Covers key rotation, provider fallback, transient retry, fanout merging, caps and strategies, and state persisting across restarts.
- **`internal/proxy/proxy_test.go`:** auth required; rotation; the client key never reaching upstream (header and body); 400s passed through without rotation; path and query forwarding; rate, daily, provider and surface limits; job affinity with round-robin.
- **`internal/apierr/apierr_test.go`:** error classification.
- **`internal/admin/admin_test.go`:** open-access rules, client IP trust, the sign-in throttle, and the Host allow-list.

**Live-tested on 2026-12-11 (v0.1.0)** against the real APIs:
- all six adapters, except Jina search (no key);
- every proxy endpoint except Jina;
- MCP with client keys;
- the limits, which return 429 and 403.

The public path behind an HTTPS reverse proxy (MCP, `/v1`, proxy, portal, skill install, throttle, no-key 401s) was also tested.

The Python SDK base-URL parameter names shown in the UI snippets (Tavily `api_base_url`, Exa `base_url`, Firecrawl `api_url`, Parallel `base_url`) are not verified.

## Conventions

- Go standard library first. External dependencies are only the MCP go-sdk, modernc sqlite and yaml.v3.
- Vanilla JS in the UI: render functions return template strings, events are delegated through `data-act`, `data-change` and `data-input` attributes, and `esc()` is applied to every interpolated value.
- Provider settings use `Disabled` rather than `Enabled`, so a provider left out of the YAML stays on.
- Durations use `config.Duration` (YAML strings like `90s` or `24h`).

## Review hot spots

- **`proxy.ServeHTTP` retry loop:** key-lease bookkeeping (`lease.Done` must run exactly once per lease) and the path where the upstream error body has already been consumed.
- **`access.Manager`:** counters reset by date string, and the cache is invalidated on admin edits.
- **`admin.open` and `clientIP`:** these are the trust boundary for the reverse-proxy setup.
- **`search.Engine.Extract`:** per-URL fallback, keeping short content, pagination by runes.
