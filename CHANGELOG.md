# Changelog

## 0.1.0 (2026-12-11)

First release.

- MCP server (Streamable HTTP and stdio) with `web_search`, `web_extract` and `search_status`.
- Providers: Tavily, Exa, Parallel, Brave, Firecrawl, Jina.
- Key pool with rotation strategies, persisted cooldowns, `Retry-After`, exponential back-off, per-key caps, circuit breaker and credit tracking.
- Fallback and fan-out routing with rank fusion, caching and page pagination.
- Client keys with rate limits, daily and monthly quotas, provider allow-lists and expiry.
- Provider-compatible proxy (`/tavily`, `/exa`, `/firecrawl`, `/parallel`, `/brave`, `/jina`).
- REST API (`/v1/search`, `/v1/extract`, `/v1/status`) and an installable agent skill.
- Admin console and client portal.
