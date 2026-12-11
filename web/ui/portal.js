// SearchHub client portal: people sign in with their own SearchHub key to see
// their limits, usage and setup instructions. Plain JS, no build step.
"use strict";

const $ = (s, el = document) => el.querySelector(s);
const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);
const fmtN = (n) => (n ?? 0).toLocaleString();
const TITLES = { tavily: "Tavily", exa: "Exa", parallel: "Parallel", brave: "Brave", firecrawl: "Firecrawl", jina: "Jina" };
const AUTH = { tavily: "Authorization: Bearer", exa: "x-api-key", firecrawl: "Authorization: Bearer", parallel: "x-api-key", brave: "X-Subscription-Token", jina: "Authorization: Bearer" };
const P = { me: null, tab: "claude", newKey: null };

async function api(method, path, body) {
  const opt = { method, headers: { "X-Requested-With": "searchhub" }, credentials: "same-origin" };
  if (body !== undefined) { opt.headers["Content-Type"] = "application/json"; opt.body = JSON.stringify(body); }
  const r = await fetch(path, opt);
  let data = null;
  try { data = await r.json(); } catch { /* empty */ }
  if (!r.ok) throw Object.assign(new Error((data && data.error) || r.statusText), { status: r.status });
  return data;
}

function toast(msg, kind = "") {
  const el = document.createElement("div");
  el.className = "toast " + kind;
  el.textContent = msg;
  $("#toasts").appendChild(el);
  setTimeout(() => el.remove(), kind === "err" ? 6000 : 3200);
}

const copyBtn = (text, label = "Copy") => `<button data-copy="${esc(text)}">${label}</button>`;

function meter(used, limit) {
  if (!limit) return `<div class="stat"><b>${fmtN(used)}</b><span class="muted small"> no limit</span></div>`;
  const p = Math.min(100, Math.round((used / limit) * 100));
  return `<div><div><b style="font-size:22px">${fmtN(used)}</b> <span class="muted">/ ${fmtN(limit)}</span></div>
    <div class="meter ${p >= 100 ? "bad" : p >= 80 ? "warn" : ""}" style="margin-top:6px"><i style="width:${p}%"></i></div></div>`;
}

function snippets(c) {
  const o = location.origin, tok = P.newKey || "<YOUR_SEARCHHUB_KEY>";
  const out = {};
  if (c.allow_mcp) {
    out.claude = { label: "Claude Code", text: `claude mcp add --transport http searchhub ${o}/mcp \\\n  --header "Authorization: Bearer ${tok}"` };
    out.skill = { label: "Agent skill", text: `# Installs a SKILL.md + helper script for skills-aware agents\n# (default: ~/.claude/skills; pass another folder, e.g. ~/.codex/skills)\ncurl -fsSL ${o}/skill/install.sh | sh\nexport SEARCHHUB_API_KEY=${tok}\n\n# Or call the search API directly:\ncurl -s ${o}/v1/search -H "Authorization: Bearer ${tok}" \\\n  -H "Content-Type: application/json" -d '{"query": "latest Go release", "max_results": 5}'` };
    out.json = { label: "MCP JSON", text: JSON.stringify({ mcpServers: { searchhub: { type: "http", url: o + "/mcp", headers: { Authorization: `Bearer ${tok}` } } } }, null, 2) };
  }
  if (c.allow_proxy) {
    out.curl = { label: "REST (curl)", text: `curl ${o}/tavily/search \\\n  -H "Authorization: Bearer ${tok}" -H "Content-Type: application/json" \\\n  -d '{"query": "latest Go release", "max_results": 3}'\n\ncurl ${o}/exa/search \\\n  -H "x-api-key: ${tok}" -H "Content-Type: application/json" \\\n  -d '{"query": "latest Go release", "numResults": 3}'` };
    out.python = { label: "Python SDKs", text: `KEY = "${tok}"\n\nfrom tavily import TavilyClient\ntavily = TavilyClient(api_key=KEY, api_base_url="${o}/tavily")\n\nfrom exa_py import Exa\nexa = Exa(api_key=KEY, base_url="${o}/exa")\n\nfrom firecrawl import Firecrawl\nfirecrawl = Firecrawl(api_key=KEY, api_url="${o}/firecrawl")\n\nfrom parallel import Parallel\nparallel = Parallel(api_key=KEY, base_url="${o}/parallel")` };
  }
  return out;
}

function renderLogin() {
  return `<div class="login"><form class="card" id="login">
    <div class="brand" style="padding:0"><div class="logo"><svg viewBox="0 0 24 24" fill="none" stroke="white" stroke-width="2"><circle cx="11" cy="11" r="6"/><path d="M16 16l5 5"/></svg></div><div>SearchHub<small>My access</small></div></div>
    <label class="field">Your SearchHub key <span class="hint">Starts with <code>shub_</code>. Ask the administrator if you don't have one.</span><input type="password" id="k" autocomplete="current-password" autofocus></label>
    <button class="primary" type="submit" style="justify-content:center">Sign in</button></form></div>`;
}

function renderMe() {
  const m = P.me, c = m.client;
  const exp = c.expires_at && !c.expires_at.startsWith("0001") ? c.expires_at.slice(0, 10) : "";
  const days = [];
  for (let i = 29; i >= 0; i--) { const d = new Date(Date.now() - i * 864e5); days.push(d.toISOString().slice(0, 10)); }
  const vals = days.map((d) => m.daily[d] || 0), top = Math.max(1, ...vals);
  const sn = snippets(c);
  if (!sn[P.tab]) P.tab = Object.keys(sn)[0];
  const cur = sn[P.tab];
  let status = `<span class="pill s-active">Active</span>`;
  if (c.disabled) status = `<span class="pill s-disabled">Disabled by the administrator</span>`;
  else if (exp && new Date(c.expires_at) < new Date()) status = `<span class="pill s-invalid">Expired</span>`;
  const o = location.origin;
  return `<div class="portal">
  <div class="top"><div class="brand" style="padding:0"><div class="logo"><svg viewBox="0 0 24 24" fill="none" stroke="white" stroke-width="2"><circle cx="11" cy="11" r="6"/><path d="M16 16l5 5"/></svg></div><div>SearchHub<small>Signed in as ${esc(c.name)}</small></div></div>
    <div class="row"><button class="ghost sm" id="theme">Theme</button><button class="ghost sm" id="out">Sign out</button></div></div>
  ${P.newKey ? `<div class="card" style="margin-bottom:16px"><div class="notice warn small">Your new key. Copy it now: it will not be shown again, and your old key no longer works.</div>
    <div class="copybox" style="margin-top:10px"><code>${esc(P.newKey)}</code>${copyBtn(P.newKey)}</div></div>` : ""}
  <div class="grid g3" style="margin-bottom:16px">
    <div class="card"><h2>Status</h2>${status}<p class="small muted" style="margin-bottom:0">Key <code>${esc(c.token_hint)}</code>${exp ? `<br>Valid until ${esc(exp)}` : ""}</p></div>
    <div class="card"><h2>Today</h2>${meter(m.today, c.daily_limit)}</div>
    <div class="card"><h2>This month</h2>${meter(m.month, c.monthly_limit)}</div>
  </div>
  <div class="grid g2" style="margin-bottom:16px">
    <div class="card"><h2>Your limits</h2>
      <table class="kv-table"><tbody>
        <tr><td class="muted small">Rate limit</td><td>${c.rpm_limit ? fmtN(c.rpm_limit) + " requests per minute" : "None"}</td></tr>
        <tr><td class="muted small">Daily quota</td><td>${c.daily_limit ? fmtN(c.daily_limit) + " requests" : "None"}</td></tr>
        <tr><td class="muted small">Monthly quota</td><td>${c.monthly_limit ? fmtN(c.monthly_limit) + " requests" : "None"}</td></tr>
        <tr><td class="muted small">Can use</td><td>${[c.allow_mcp ? "MCP, search API, agent skill" : "", c.allow_proxy ? "Provider APIs" : ""].filter(Boolean).join(", ")}</td></tr>
        <tr><td class="muted small">Providers</td><td>${m.providers.map((p) => TITLES[p] || p).join(", ")}</td></tr>
      </tbody></table>
      <p class="small muted" style="margin-bottom:0">When a limit is reached, requests get HTTP 429 with a <code>Retry-After</code> header.</p></div>
    <div class="card"><h2>Last 30 days</h2>
      <div class="bars">${vals.map((v, i) => `<i class="${v ? "" : "zero"}" style="height:${Math.max(2, (v / top) * 100)}%" title="${days[i]}: ${v} requests"></i>`).join("")}</div>
      <div class="row small muted" style="justify-content:space-between;margin-top:4px"><span>${days[0]}</span><span>today</span></div></div>
  </div>
  <div class="card" style="margin-bottom:16px"><h2>Endpoints</h2>
    <table class="kv-table"><tbody>
      ${c.allow_mcp ? `<tr><td class="muted small">MCP</td><td><div class="copybox"><code>${esc(o)}/mcp</code>${copyBtn(o + "/mcp")}</div></td></tr>
        <tr><td class="muted small">Search API</td><td><div class="copybox"><code>${esc(o)}/v1/search</code>${copyBtn(o + "/v1/search")}</div></td><td class="small muted" style="padding-left:8px;white-space:nowrap">key in <code>Authorization: Bearer</code></td></tr>` : ""}
      ${c.allow_proxy ? m.providers.map((p) => `<tr><td class="muted small">${TITLES[p] || p}</td><td><div class="copybox"><code>${esc(o)}/${p}</code>${copyBtn(o + "/" + p)}</div></td><td class="small muted" style="padding-left:8px;white-space:nowrap">key in <code>${AUTH[p]}</code></td></tr>`).join("") : ""}
    </tbody></table>
    ${c.allow_proxy ? `<p class="small muted" style="margin-bottom:0">Use these exactly like the real APIs: same paths, request bodies and responses. Put your SearchHub key where the provider's key would go.</p>` : ""}</div>
  <div class="card"><div class="row" style="justify-content:space-between;margin-bottom:10px;gap:8px"><h2 style="margin:0">Setup</h2>
    <div class="seg">${Object.entries(sn).map(([k, v]) => `<button class="${P.tab === k ? "on" : ""}" data-tab="${k}">${v.label}</button>`).join("")}</div></div>
    <div class="copybox"><pre class="mono">${esc(cur.text)}</pre>${copyBtn(cur.text)}</div>
    <div class="row" style="justify-content:space-between;margin-top:16px"><span class="small muted">Key leaked or shared by mistake? Issue yourself a new one.</span><button id="rotate">Issue a new key</button></div></div>
  </div>`;
}

function render() {
  $("#root").innerHTML = P.me ? renderMe() : renderLogin();
}

async function load() {
  try { P.me = await api("GET", "/api/portal/me"); }
  catch (e) { P.me = null; if (e.status !== 401) toast(e.message, "err"); }
  render();
}

document.addEventListener("submit", async (e) => {
  e.preventDefault();
  try { await api("POST", "/api/portal/login", { token: $("#k").value.trim() }); P.newKey = null; await load(); }
  catch (err) { toast(err.message, "err"); }
});

document.addEventListener("click", async (e) => {
  const t = e.target.closest("button");
  if (!t) return;
  try {
    if (t.dataset.copy != null) { await navigator.clipboard.writeText(t.dataset.copy); toast("Copied", "ok"); }
    else if (t.dataset.tab) { P.tab = t.dataset.tab; render(); }
    else if (t.id === "out") { await api("POST", "/api/portal/logout"); P.me = null; P.newKey = null; render(); }
    else if (t.id === "theme") { const th = document.documentElement.dataset.theme === "dark" ? "light" : "dark"; document.documentElement.dataset.theme = th; localStorage.setItem("theme", th); }
    else if (t.id === "rotate") {
      if (!confirm("Issue a new key? Your current key stops working immediately, so update every place that uses it.")) return;
      const r = await api("POST", "/api/portal/rotate");
      P.newKey = r.token; await load(); scrollTo(0, 0);
    }
  } catch (err) { toast(err.message, "err"); }
});

(function boot() {
  document.documentElement.dataset.theme = localStorage.getItem("theme") || (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light");
  load();
})();
