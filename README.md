# multi-search-mcp (SearchHub) · v0.1

**English** · [简体中文](#简体中文)

One server that gives your AI agents web search and page reading, backed by a pool of API keys for **Tavily, Exa, Parallel, Brave, Firecrawl and Jina**. It rotates keys, skips the ones that are rate-limited or out of credits, fails over between providers, and lets you share access with other people through their own keys and limits.

- **Single Go binary** (about 13 MB), no runtime dependencies. The web UI is built in.
- **Four ways in:** MCP, a simple REST API, drop-in replacements for the provider APIs, and an installable agent skill.
- **Admin console** for keys, routing, testing, activity and client access, plus a **self-service portal** for the people you share with.

```
agents ── MCP /mcp ───────┐
scripts ─ REST /v1/search ┤
SDKs ──── /tavily /exa … ─┼─▶ router ─▶ key pool ─▶ Tavily · Exa · Parallel · Brave · Firecrawl · Jina
skills ── SKILL.md ───────┘        SQLite: keys, key state, usage, clients, activity
admin ─── /  ·  clients ── /portal
```

## Contents

[Quick start](#quick-start) · [Connect agents](#connect-agents) · [Share with others](#share-with-others) · [How keys are handled](#how-keys-are-handled) · [Routing](#routing) · [Admin console](#admin-console) · [Configuration](#configuration) · [Deploy publicly](#deploy-publicly) · [Security](#security) · [CLI](#cli) · [Development](#development)

## Quick start

Download a binary from [Releases](https://github.com/joejoe168168/multi-search-mcp/releases), or build it (Go 1.26):

```bash
go install github.com/joejoe168168/multi-search-mcp/cmd/searchhub@latest
# or
git clone https://github.com/joejoe168168/multi-search-mcp && cd multi-search-mcp && make build
```

```bash
cp searchhub.example.yaml searchhub.yaml
./bin/searchhub serve
```

1. The first start prints an **admin token**. Show it again any time with `searchhub admin-token`.
2. Open `http://127.0.0.1:8790/` and sign in.
3. On **API keys**, click **Add keys** and paste your provider keys, one per line.
4. Try a search on the **Playground** page.

Keys can also come from environment variables (`TAVILY_API_KEYS`, `EXA_API_KEYS`, `PARALLEL_API_KEYS`, `BRAVE_API_KEYS`, `FIRECRAWL_API_KEYS`, `JINA_API_KEYS`; separate several keys with commas or newlines) or from `keys:` in the config file. These are imported on every start.

Docker:

```bash
docker build -t searchhub .
docker run -d --name searchhub -p 8790:8790 -v searchhub-data:/data -e TAVILY_API_KEYS=tvly-... searchhub
docker logs searchhub                         # admin token
docker exec searchhub /searchhub client add me   # client key (required: the container listens on all interfaces)
```

## Connect agents

**MCP (Claude Code, Codex, Cursor, …):**

```bash
claude mcp add --transport http searchhub http://127.0.0.1:8790/mcp
```

On a fresh local install with no client keys, local programs can connect without a key. Once you create a client key, or expose the server, every request needs one: add `--header "Authorization: Bearer shub_…"`.

Tools:

| Tool | What it does |
|---|---|
| `web_search` | Search the web. Options: `max_results`, `strategy` (`fallback` / `fanout`), `providers`, `depth` (`fast` / `basic` / `advanced`), `topic` (`general` / `news` / `finance`), `time_range`, `start_date` / `end_date`, `include_domains` / `exclude_domains`, `include_answer`, `objective`, `format` (`markdown` / `json`). |
| `web_extract` | Read up to 10 URLs as markdown. Long pages are split; continue with `start_index`. Falls back to another provider when a page fails. |
| `search_status` | Which providers and keys are usable, and why the others are not. |

Results are wrapped in `<untrusted_web_content>` with control characters stripped, and end with provider notes (for example `tavily: key 2/5 error (quota)`), so an agent can tell "nothing found" from "keys exhausted".

**REST API** (same options and output as the MCP tools):

```bash
curl -s http://127.0.0.1:8790/v1/search -H "Authorization: Bearer shub_…" \
  -H "Content-Type: application/json" -d '{"query": "latest Go release", "max_results": 5}'
curl -s "http://127.0.0.1:8790/v1/search?q=latest+Go+release" -H "Authorization: Bearer shub_…"
curl -s http://127.0.0.1:8790/v1/extract -H "Authorization: Bearer shub_…" \
  -H "Content-Type: application/json" -d '{"urls": ["https://go.dev/blog"]}'
```

Responses are markdown; send `"format": "json"` for JSON. `GET /v1/status` is free.

**Agent skill.** The server publishes a `SKILL.md` and a dependency-free Python helper, with its own address filled in. Any skills-aware agent can use it:

```bash
curl -fsSL http://YOUR_SERVER/skill/install.sh | sh                   # -> ~/.claude/skills/searchhub-web-search
curl -fsSL http://YOUR_SERVER/skill/install.sh | sh -s -- ~/.codex/skills
export SEARCHHUB_API_KEY=shub_…
```

## Share with others

Create a **client key** (`shub_…`) for each person or agent on **Clients & access**. People never see your provider keys. Per key you can set:

- requests per minute, per day and per month;
- which providers it may use;
- whether it may use MCP / REST / skill, the provider-compatible APIs, or both;
- an expiry date.

You can switch a key off, issue a new one or delete it, and see each key's usage. Over a limit, callers get HTTP 429 with `Retry-After` (on MCP, a tool error saying when to retry). Each search, page read or proxied call counts as one request; status checks are free.

**Provider-compatible APIs.** Callers use the real provider API (same paths, bodies and responses), changing only the base URL and the key:

| Provider | Base URL | Key goes in |
|---|---|---|
| Tavily | `<server>/tavily` | `Authorization: Bearer` (or `api_key` in the body) |
| Exa | `<server>/exa` | `x-api-key` |
| Firecrawl | `<server>/firecrawl` | `Authorization: Bearer` |
| Parallel | `<server>/parallel` | `x-api-key` |
| Brave | `<server>/brave` | `X-Subscription-Token` |
| Jina | `<server>/jina` (reader), `<server>/jina/s/…` (search) | `Authorization: Bearer` |

```python
# Base-URL parameter names differ by SDK and version; check yours.
TavilyClient(api_key="shub_…", api_base_url="https://YOUR_SERVER/tavily")
Exa(api_key="shub_…", base_url="https://YOUR_SERVER/exa")
Firecrawl(api_key="shub_…", api_url="https://YOUR_SERVER/firecrawl")
Parallel(api_key="shub_…", base_url="https://YOUR_SERVER/parallel")
```

Each call goes out with one of your pooled keys. A rate limit, an out-of-credits error or an invalid key moves the call to the next key; request errors (HTTP 400 and similar) are returned unchanged. Async jobs (Firecrawl crawls, research tasks) are polled with the key that created them.

**Portal.** People sign in at `<server>/portal` with their key to see their limits, 30 days of usage, endpoints and setup snippets, and can issue themselves a new key.

## How keys are handled

| Provider response | Treated as | What happens |
|---|---|---|
| 401, Exa `INVALID_API_KEY`, 403 with auth wording | **invalid** | Key paused 7 days; next key tried at once |
| 402, Tavily 432/433, Exa `NO_MORE_CREDITS` / budget tags | **out of credits** | Key paused 24 h, or re-enabled earlier when the usage API shows credits |
| 429, Exa `RATE_LIMIT_EXCEEDED` | **rate limited** | Key paused 60 s or per `Retry-After`; repeated 429s back off ×2 up to ×16 |
| 5xx, timeouts, network errors | **transient** | Key not paused; retried once with another key, then the next provider. 3 failures in a row pause the provider for 2 minutes |
| 400 / 422 | **bad request** | No retry |

- **Key choice per provider:** `round_robin` (default; least busy first), `fill_first` (one key until it fails) or `least_used` (fewest calls today).
- **Caps:** optional per-key daily and monthly request caps, useful for free tiers without a usage API.
- **Credits:** Tavily and Firecrawl report remaining credits; they are refreshed every 6 hours and on demand, and empty keys are skipped.
- **Persistence:** pauses, counters and credits are stored in SQLite and survive restarts.
- **Secrets:** keys are never logged or returned, upstream errors are scrubbed, redirects are never followed, and the database file is `0600`.

## Routing

- **Fallback** (default, cheapest): try providers in order, stop at the first that returns results.
- **Fan-out:** query several providers at once and merge with weighted reciprocal-rank fusion. Pages found by several providers rank higher; URLs are de-duplicated after removing tracking parameters.
- **Who goes first:** `priority` (fixed order), `round_robin` (rotate to spread spending) or `weighted` (weight × usable keys, so load moves away from providers running out).
- **Caching:** search results 10 minutes, pages 30 minutes; only successful responses.
- **Dead links:** URLs on domains that don't exist are rejected without calling any provider.

All of this can be changed live on the **Routing** page.

## Admin console

| Page | What you can do |
|---|---|
| Overview | Health per provider: key states, calls today, success rate, latency, credits, 14-day chart, recent requests |
| API keys | Add keys in bulk and test them; filter; see each key's status and cooldown; test, reset, pause, cap or delete |
| Routing | Strategy, rotation, provider order, per-provider settings, cooldowns, logging |
| Playground | Run a search or page read exactly as an agent would, with a trace of each provider and key tried |
| Activity | Every call, searchable, with each attempt |
| Clients & access | Client keys, limits, usage and copy-paste setup for Claude Code, MCP JSON, Codex, skills, curl and SDKs |

## Configuration

See [`searchhub.example.yaml`](searchhub.example.yaml). Main settings:

| Setting | Default | Meaning |
|---|---|---|
| `listen` | `127.0.0.1:8790` | Address for MCP, APIs and UI |
| `data_dir` | `./data` | SQLite database. It holds your provider keys: keep it private and out of synced folders |
| `admin_token` | generated | Admin password (or `SEARCHHUB_ADMIN_TOKEN`) |
| `public_url` | — | Your public HTTPS address when behind a reverse proxy (or `SEARCHHUB_PUBLIC_URL`) |
| `public_mcp` | `false` | Allow requests without a key even when exposed. Not recommended |

Environment overrides: `SEARCHHUB_CONFIG`, `SEARCHHUB_LISTEN`, `SEARCHHUB_DATA_DIR`, `SEARCHHUB_ADMIN_TOKEN`, `SEARCHHUB_PUBLIC_URL`.

## Deploy publicly

1. Run it as a service: [`deploy/searchhub.service`](deploy/searchhub.service) (systemd user unit).
2. Put HTTPS in front: [`deploy/Caddyfile.example`](deploy/Caddyfile.example) or [`deploy/nginx.conf.example`](deploy/nginx.conf.example). Keep SearchHub itself on `127.0.0.1`.
3. Set `public_url: https://search.example.com` and restart.
4. Create client keys for everyone, including your own agents.

If you only need access from your own devices, a private network such as Tailscale is simpler and safer than the public internet.

## Security

- **Access:** requests without a key are accepted only on a fresh local install (no client keys, listening on localhost, no `public_url`, not via a proxy). Otherwise every request needs a client key.
- **Client keys** are random, stored as SHA-256 hashes and shown once. They are never sent to providers.
- **Admin console:** constant-time token check, signed HttpOnly SameSite=Strict cookies (Secure over HTTPS), CSRF header check, strict CSP.
- **Sign-in throttling:** 10 failures per IP and 100 overall per 15 minutes.
- **Host check:** only localhost and the `public_url` host are accepted (DNS-rebinding protection).
- **Web content** is marked as untrusted for agents, and invisible control characters are removed.

## CLI

```
searchhub serve   [-config FILE]                 MCP over HTTP, APIs and the web UI
searchhub stdio   [-config FILE] [-admin ADDR]   MCP over stdio (optionally also the UI)
searchhub search  [-providers a,b] [-strategy fanout] [-n 5] QUERY
searchhub extract [-providers jina] [-max 4000] URL...
searchhub keys    list | add PROVIDER KEY... | test
searchhub client  add NAME                       create a client key
searchhub admin-token
searchhub version
```

Run one long-lived `serve` that every agent connects to, so they share one key pool. `stdio` works too, but balancing and circuit breakers are then tracked per process.

## Development

```bash
make build      # bin/searchhub
make test       # go test -race ./...
make release    # cross-compiled binaries in bin/
```

| Path | Contents |
|---|---|
| `cmd/searchhub` | CLI entry point |
| `internal/keypool` | Key rotation, cooldowns, caps, circuit breaker |
| `internal/providers` | One adapter per provider |
| `internal/search` | Routing, merging, caching |
| `internal/mcpserver` | MCP tools and output format |
| `internal/access` | Client keys, rate limits, quotas |
| `internal/proxy` | Provider-compatible proxy |
| `internal/admin` | HTTP routes, auth, admin and portal APIs |
| `internal/store` | SQLite |
| `web/ui`, `web/skill` | Admin UI and portal (plain HTML/CSS/JS, embedded); agent skill templates |

To add a provider, implement `providers.Provider` (`Info`, `Search`, `Extract`, `Check`) and register it in `providers.Registry`. [`CLAUDE.md`](CLAUDE.md) is a guide for AI agents reviewing or changing the code.

License: [MIT](LICENSE).

---

## 简体中文

[English](#multi-search-mcp-searchhub--v01) · **简体中文**

一个服务器，为你的 AI 智能体提供网页搜索和网页读取能力，背后是 **Tavily、Exa、Parallel、Brave、Firecrawl、Jina** 的 API 密钥池。它会自动轮换密钥，跳过被限流或额度用完的密钥，在不同服务商之间自动切换，还可以为其他人单独发放密钥并设置用量限制，与他们共享。

- **单个 Go 可执行文件**（约 13 MB），无运行时依赖，网页界面已内置。
- **四种接入方式：** MCP、简单的 REST API、可直接替换各服务商官方 API 的兼容接口，以及可安装的智能体技能（Skill）。
- **管理后台** 用于管理密钥、路由、测试、请求记录和客户端权限；另有供共享用户使用的 **自助门户**。

### 快速开始

从 [Releases](https://github.com/joejoe168168/multi-search-mcp/releases) 下载可执行文件，或自行编译（需要 Go 1.26）：

```bash
go install github.com/joejoe168168/multi-search-mcp/cmd/searchhub@latest
# 或
git clone https://github.com/joejoe168168/multi-search-mcp && cd multi-search-mcp && make build
```

```bash
cp searchhub.example.yaml searchhub.yaml
./bin/searchhub serve
```

1. 首次启动会打印 **管理员令牌**，之后可随时用 `searchhub admin-token` 查看。
2. 打开 `http://127.0.0.1:8790/` 并登录。
3. 在 **API keys** 页面点击 **Add keys**，每行粘贴一个服务商密钥。
4. 在 **Playground** 页面试一次搜索。

密钥也可以来自环境变量（`TAVILY_API_KEYS`、`EXA_API_KEYS`、`PARALLEL_API_KEYS`、`BRAVE_API_KEYS`、`FIRECRAWL_API_KEYS`、`JINA_API_KEYS`，多个密钥用逗号或换行分隔），或配置文件中的 `keys:`，每次启动时都会导入。

Docker：

```bash
docker build -t searchhub .
docker run -d --name searchhub -p 8790:8790 -v searchhub-data:/data -e TAVILY_API_KEYS=tvly-... searchhub
docker logs searchhub                         # 管理员令牌
docker exec searchhub /searchhub client add me   # 客户端密钥（必需：容器监听所有网卡）
```

### 接入智能体

**MCP（Claude Code、Codex、Cursor 等）：**

```bash
claude mcp add --transport http searchhub http://127.0.0.1:8790/mcp
```

在全新的本地安装中（还没有任何客户端密钥），本机程序无需密钥即可连接。一旦创建了客户端密钥，或把服务器公开到外网，每个请求都需要密钥：加上 `--header "Authorization: Bearer shub_…"`。

工具：

| 工具 | 作用 |
|---|---|
| `web_search` | 搜索网页。可选参数：`max_results`、`strategy`（`fallback` / `fanout`）、`providers`、`depth`（`fast` / `basic` / `advanced`）、`topic`（`general` / `news` / `finance`）、`time_range`、`start_date` / `end_date`、`include_domains` / `exclude_domains`、`include_answer`、`objective`、`format`（`markdown` / `json`）。 |
| `web_extract` | 以 markdown 读取最多 10 个网址。长页面会分段，用 `start_index` 继续读取。某个服务商失败时自动换下一个。 |
| `search_status` | 显示哪些服务商和密钥可用，以及其他的为什么不可用。 |

结果包在 `<untrusted_web_content>` 标签中并去除控制字符，末尾附有服务商说明（例如 `tavily: key 2/5 error (quota)`），让智能体能区分"没搜到"和"密钥用完了"。

**REST API**（参数和输出与 MCP 工具相同）：

```bash
curl -s http://127.0.0.1:8790/v1/search -H "Authorization: Bearer shub_…" \
  -H "Content-Type: application/json" -d '{"query": "latest Go release", "max_results": 5}'
curl -s "http://127.0.0.1:8790/v1/search?q=latest+Go+release" -H "Authorization: Bearer shub_…"
curl -s http://127.0.0.1:8790/v1/extract -H "Authorization: Bearer shub_…" \
  -H "Content-Type: application/json" -d '{"urls": ["https://go.dev/blog"]}'
```

默认返回 markdown，传 `"format": "json"` 则返回 JSON。`GET /v1/status` 不计入用量。

**智能体技能（Skill）。** 服务器会发布一个 `SKILL.md` 和一个无依赖的 Python 辅助脚本，其中已填好服务器地址。任何支持技能的智能体都能使用：

```bash
curl -fsSL http://YOUR_SERVER/skill/install.sh | sh                   # 安装到 ~/.claude/skills/searchhub-web-search
curl -fsSL http://YOUR_SERVER/skill/install.sh | sh -s -- ~/.codex/skills
export SEARCHHUB_API_KEY=shub_…
```

### 与他人共享

在 **Clients & access** 页面为每个人或每个智能体创建 **客户端密钥**（`shub_…`）。对方永远看不到你的服务商密钥。每个密钥可以设置：

- 每分钟、每天、每月的请求上限；
- 允许使用的服务商；
- 可使用 MCP / REST / 技能、服务商兼容接口，或两者都可以；
- 到期日期。

你可以随时停用、重新签发或删除密钥，并查看每个密钥的用量。超出限制时返回 HTTP 429 和 `Retry-After`（MCP 中则返回一条说明何时重试的工具错误）。每次搜索、网页读取或代理调用计为一次请求，状态查询不计入。

**服务商兼容接口。** 调用方照常使用官方 API（路径、请求体、响应完全相同），只需更换基础地址和密钥：

| 服务商 | 基础地址 | 密钥放在 |
|---|---|---|
| Tavily | `<server>/tavily` | `Authorization: Bearer`（或请求体中的 `api_key`） |
| Exa | `<server>/exa` | `x-api-key` |
| Firecrawl | `<server>/firecrawl` | `Authorization: Bearer` |
| Parallel | `<server>/parallel` | `x-api-key` |
| Brave | `<server>/brave` | `X-Subscription-Token` |
| Jina | `<server>/jina`（读取），`<server>/jina/s/…`（搜索） | `Authorization: Bearer` |

每次调用都会使用密钥池中的一个密钥。遇到限流、额度用完或密钥失效时自动换下一个密钥；请求本身的错误（HTTP 400 等）原样返回。异步任务（如 Firecrawl 爬取、研究任务）会用创建它的同一个密钥查询结果。

**门户。** 用户用自己的密钥登录 `<server>/portal`，可查看限额、近 30 天用量、接口地址和配置示例，也可以自行重新签发密钥。

### 密钥处理方式

| 服务商返回 | 判定为 | 处理 |
|---|---|---|
| 401、Exa `INVALID_API_KEY`、带认证字样的 403 | **无效** | 密钥暂停 7 天，立即换下一个密钥 |
| 402、Tavily 432/433、Exa `NO_MORE_CREDITS` 等 | **额度用完** | 暂停 24 小时；若用量接口显示有额度则提前恢复 |
| 429、Exa `RATE_LIMIT_EXCEEDED` | **限流** | 暂停 60 秒或按 `Retry-After`；连续 429 时按 ×2 递增，最多 ×16 |
| 5xx、超时、网络错误 | **临时错误** | 不暂停密钥；换一个密钥重试一次，再换服务商；连续 3 次失败则该服务商暂停 2 分钟 |
| 400 / 422 | **请求错误** | 不重试 |

- **密钥选择策略：** `round_robin`（默认，最空闲的优先）、`fill_first`（用一个直到失败）、`least_used`（今天调用最少的）。
- **上限：** 可为每个密钥设置每日、每月请求上限，适合没有用量接口的免费额度。
- **额度跟踪：** Tavily 和 Firecrawl 会报告剩余额度，每 6 小时及手动刷新，额度为零的密钥会被跳过。
- **持久化：** 暂停状态、计数和额度保存在 SQLite 中，重启后保留。
- **密钥安全：** 密钥不会写入日志或返回给调用方，上游错误信息会被脱敏，从不跟随重定向，数据库文件权限为 `0600`。

### 路由

- **Fallback**（默认，最省钱）：按顺序尝试服务商，第一个有结果的即停止。
- **Fan-out**：同时查询多个服务商，用加权倒数排名融合合并结果；多个服务商都找到的页面排名更高，去除跟踪参数后去重。
- **优先顺序：** `priority`（固定顺序）、`round_robin`（轮流，分摊费用）、`weighted`（按权重 × 可用密钥数随机）。
- **缓存：** 搜索结果 10 分钟，网页 30 分钟，只缓存成功的结果。
- **无效链接：** 域名不存在的网址直接拒绝，不调用任何服务商。

以上都可以在 **Routing** 页面实时修改。

### 配置

参见 [`searchhub.example.yaml`](searchhub.example.yaml)。主要设置：

| 设置 | 默认值 | 说明 |
|---|---|---|
| `listen` | `127.0.0.1:8790` | MCP、API 和网页界面的地址 |
| `data_dir` | `./data` | SQLite 数据库，内含你的服务商密钥：请妥善保管，不要放在云同步文件夹中 |
| `admin_token` | 自动生成 | 管理员密码（或 `SEARCHHUB_ADMIN_TOKEN`） |
| `public_url` | — | 在反向代理后面时的公网 HTTPS 地址（或 `SEARCHHUB_PUBLIC_URL`） |
| `public_mcp` | `false` | 公开时也允许无密钥访问，不推荐 |

### 公网部署

1. 作为服务运行：[`deploy/searchhub.service`](deploy/searchhub.service)（systemd 用户单元）。
2. 在前面加 HTTPS：[`deploy/Caddyfile.example`](deploy/Caddyfile.example) 或 [`deploy/nginx.conf.example`](deploy/nginx.conf.example)。SearchHub 本身保持监听 `127.0.0.1`。
3. 设置 `public_url: https://search.example.com` 并重启。
4. 为每个人（包括你自己的智能体）创建客户端密钥。

如果只需要从自己的设备访问，用 Tailscale 等私有网络比公开到互联网更简单、更安全。

### 安全

- **访问控制：** 只有全新的本地安装（无客户端密钥、监听 localhost、未设置 `public_url`、不经过代理）才接受无密钥请求，其他情况一律需要客户端密钥。
- **客户端密钥** 随机生成，以 SHA-256 哈希保存，只显示一次，永远不会发送给服务商。
- **管理后台：** 常量时间比对令牌，签名的 HttpOnly、SameSite=Strict Cookie（HTTPS 下为 Secure），CSRF 头检查，严格的 CSP。
- **登录限速：** 每个 IP 每 15 分钟最多失败 10 次，全局最多 100 次。
- **Host 检查：** 只接受 localhost 和 `public_url` 的主机名（防 DNS 重绑定）。
- **网页内容** 对智能体标记为不可信，并去除不可见的控制字符。

### 开发

```bash
make build      # 生成 bin/searchhub
make test       # go test -race ./...
make release    # 交叉编译各平台可执行文件到 bin/
```

新增服务商：实现 `providers.Provider`（`Info`、`Search`、`Extract`、`Check`）并在 `providers.Registry` 中注册。[`CLAUDE.md`](CLAUDE.md) 是给 AI 智能体审阅或修改代码用的项目说明。

许可证：[MIT](LICENSE)。
