"use strict";
// SearchHub admin UI — plain JS, no build step.

// ---------- utilities ----------
const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);
const fmtN = (n) => (n ?? 0).toLocaleString();
const pct = (a, b) => (b ? Math.round((a / b) * 100) : 0);
const ORIGIN = () => S.me?.public_url || location.origin;
const PROVIDERS = ["tavily", "exa", "parallel", "brave", "firecrawl", "jina"];
const TITLES = { tavily: "Tavily", exa: "Exa", parallel: "Parallel", brave: "Brave", firecrawl: "Firecrawl", jina: "Jina" };
// Only known names reach CSS: provider names in logs can come from requests.
const color = (p) => (PROVIDERS.includes(p) ? `var(--c-${p}, var(--accent))` : "var(--accent)");
const STATUS_LABEL = { active: "Active", rate_limited: "Rate limited", exhausted: "Out of credits", invalid: "Invalid", disabled: "Disabled", daily_cap: "Daily cap", monthly_cap: "Monthly cap" };
const STATUS_COLOR = { active: "var(--ok)", rate_limited: "var(--warn)", exhausted: "#ea580c", invalid: "var(--bad)", disabled: "var(--text-3)", daily_cap: "#ca8a04", monthly_cap: "#a16207" };

function ago(t) {
  if (!t || t.startsWith("0001")) return "never";
  const s = Math.round((Date.now() - new Date(t)) / 1000);
  if (s < 5) return "just now";
  if (s < 60) return s + "s ago";
  if (s < 3600) return Math.floor(s / 60) + "m ago";
  if (s < 86400) return Math.floor(s / 3600) + "h ago";
  return Math.floor(s / 86400) + "d ago";
}
function dur(sec) {
  if (sec <= 0) return "";
  if (sec < 60) return sec + "s";
  if (sec < 3600) return Math.round(sec / 60) + "m";
  if (sec < 86400) return (sec / 3600).toFixed(1).replace(/\.0$/, "") + "h";
  return (sec / 86400).toFixed(1).replace(/\.0$/, "") + "d";
}
function time(t) {
  const d = new Date(t);
  const today = new Date().toDateString() === d.toDateString();
  return today ? d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" }) : d.toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
}
function cost(v, unit) {
  if (!v) return "—";
  if (unit === "USD") return "$" + v.toFixed(v < 1 ? 3 : 2);
  return fmtN(Math.round(v * 10) / 10) + " " + unit;
}
const icon = (name) => {
  const p = {
    dash: '<path d="M3 13h8V3H3zm10 8h8V11h-8zM3 21h8v-6H3zm10-18v6h8V3z"/>',
    key: '<circle cx="8" cy="15" r="4"/><path d="M11 12l9-9m-3 3l3 3m-6 0l2 2"/>',
    route: '<circle cx="6" cy="19" r="2"/><circle cx="18" cy="5" r="2"/><path d="M8 19h7a3 3 0 000-6H9a3 3 0 010-6h7"/>',
    play: '<circle cx="11" cy="11" r="7"/><path d="M20 20l-4-4"/>',
    list: '<path d="M8 6h13M8 12h13M8 18h13M3 6h.01M3 12h.01M3 18h.01"/>',
    plug: '<path d="M9 2v6m6-6v6M6 8h12v3a6 6 0 01-12 0zm6 9v5"/>',
    plus: '<path d="M12 5v14M5 12h14"/>',
    refresh: '<path d="M21 12a9 9 0 11-3-6.7L21 8M21 3v5h-5"/>',
    test: '<path d="M9 12l2 2 4-4"/><circle cx="12" cy="12" r="9"/>',
    trash: '<path d="M3 6h18M8 6V4h8v2m-9 0l1 14h8l1-14"/>',
    edit: '<path d="M4 20h4L19 9l-4-4L4 16z"/>',
    undo: '<path d="M9 14L4 9l5-5"/><path d="M4 9h11a5 5 0 010 10h-3"/>',
    copy: '<rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15V5a2 2 0 012-2h8"/>',
    up: '<path d="M18 15l-6-6-6 6"/>', down: '<path d="M6 9l6 6 6-6"/>',
    moon: '<path d="M21 13A9 9 0 1111 3a7 7 0 0010 10z"/>', x: '<path d="M18 6L6 18M6 6l12 12"/>',
    out: '<path d="M15 3h4a2 2 0 012 2v14a2 2 0 01-2 2h-4M10 17l5-5-5-5M15 12H3"/>',
  }[name];
  return `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">${p}</svg>`;
};

// ---------- API ----------
async function api(method, path, body) {
  const opt = { method, headers: { "X-Requested-With": "searchhub" }, credentials: "same-origin" };
  if (body !== undefined) { opt.headers["Content-Type"] = "application/json"; opt.body = JSON.stringify(body); }
  const r = await fetch(path, opt);
  let data = null;
  try { data = await r.json(); } catch { /* empty */ }
  if (r.status === 401 && path !== "/api/login") { S.authed = false; render(); throw new Error("login required"); }
  if (!r.ok) throw new Error((data && data.error) || r.statusText);
  return data;
}

function toast(msg, kind = "") {
  const el = document.createElement("div");
  el.className = "toast " + kind;
  el.textContent = msg;
  $("#toasts").appendChild(el);
  setTimeout(() => el.remove(), kind === "err" ? 6000 : 3200);
}

async function copy(text) {
  try { await navigator.clipboard.writeText(text); toast("Copied", "ok"); }
  catch { toast("Copy failed — select and copy manually", "err"); }
}

// ---------- state ----------
const S = {
  authed: null, me: null, overview: null, keys: [], settings: null, draft: null, dirty: false,
  keyTab: "all", keyFilter: "", keyStatus: "", usage: [], requests: [], reqQuery: "", expanded: new Set(),
  play: { tab: "search", strategy: "", providers: [], depth: "", topic: "", time_range: "", max_results: 8, include_answer: false, no_cache: true, agentView: false, busy: false, out: null, ext: null },
  clients: [], snippet: "claude",
};

// ---------- modal ----------
function modal({ title, body, foot, onMount, wide }) {
  closeModal();
  const ov = document.createElement("div");
  ov.className = "overlay";
  ov.id = "modal";
  ov.innerHTML = `<div class="modal" style="${wide ? "width:min(760px,100%)" : ""}"><div class="modal-head"><h2>${esc(title)}</h2><button class="ghost" data-act="close-modal">${icon("x")}</button></div>
    <div class="modal-body">${body}</div>${foot ? `<div class="modal-foot">${foot}</div>` : ""}</div>`;
  ov.addEventListener("mousedown", (e) => { if (e.target === ov) closeModal(); });
  document.body.appendChild(ov);
  onMount && onMount(ov);
  const f = $("input,textarea,select", ov);
  f && f.focus();
}
function closeModal() { $("#modal")?.remove(); }
document.addEventListener("keydown", (e) => { if (e.key === "Escape") closeModal(); });

function confirmBox(title, text, okLabel, danger) {
  return new Promise((res) => {
    modal({ title, body: `<p style="margin:0">${text}</p>`,
      foot: `<button data-act="close-modal">Cancel</button><button class="${danger ? "danger" : "primary"}" id="cf-ok">${esc(okLabel)}</button>`,
      onMount: (ov) => { $("#cf-ok", ov).onclick = () => { closeModal(); res(true); }; } });
  });
}

// ---------- layout ----------
const NAV = [
  ["dashboard", "Overview", "dash"], ["keys", "API keys", "key"], ["routing", "Routing", "route"],
  ["playground", "Playground", "play"], ["activity", "Activity", "list"], ["agents", "Clients & access", "plug"],
];
const page = () => (location.hash.replace(/^#\/?/, "").split("?")[0] || "dashboard");

function shell(content) {
  const cur = page();
  return `<div class="app">
  <aside class="side">
    <div class="brand"><div class="logo">${icon("play").replace('stroke="currentColor"', 'stroke="white"')}</div><div>SearchHub<small>v${esc(S.me?.version || "")}</small></div></div>
    <nav class="nav">${NAV.map(([id, label, ic]) => `<a href="#/${id}" class="${cur === id ? "active" : ""}">${icon(ic)}${label}</a>`).join("")}</nav>
    <div class="spacer"></div>
    <div class="foot">
      <button class="ghost sm" data-act="theme">${icon("moon")} Theme</button>
      <button class="ghost sm" data-act="logout">${icon("out")} Sign out</button>
    </div>
  </aside>
  <main class="main" id="page">${content}</main></div>`;
}

// ---------- pages ----------
function statusPill(s, extra) {
  return `<span class="pill s-${esc(s)}">${esc(STATUS_LABEL[s] || s)}${extra ? ` · ${esc(extra)}` : ""}</span>`;
}

function provHealth(p) {
  if (p.settings.disabled) return ["Disabled", "disabled"];
  if (!p.keys) return p.extract_keyless || p.search_keyless ? ["Keyless", "skipped"] : ["No keys", "disabled"];
  if (Object.keys(p.breaker_secs || {}).length) return ["Paused", "error"];
  if (p.usable === 0) return ["Unavailable", "error"];
  if (p.usable < p.keys) return ["Degraded", "rate_limited"];
  return ["Healthy", "active"];
}

function keyBar(p) {
  if (!p.keys) return `<div class="keybar"></div>`;
  return `<div class="keybar">${Object.entries(p.by_status).map(([s, n]) => `<i style="width:${(n / p.keys) * 100}%;background:${STATUS_COLOR[s] || "var(--text-3)"}" title="${esc(STATUS_LABEL[s] || s)}: ${n}"></i>`).join("")}</div>`;
}

function renderDashboard() {
  const o = S.overview;
  if (!o) return `<div class="empty"><span class="spin"></span></div>`;
  const ps = o.providers;
  const tot = ps.reduce((a, p) => ({ keys: a.keys + p.keys, usable: a.usable + p.usable, calls: a.calls + p.today.calls, ok: a.ok + p.today.ok, lat: a.lat + p.today.avg_latency_ms * p.today.calls }), { keys: 0, usable: 0, calls: 0, ok: 0, lat: 0 });
  const mcpURL = ORIGIN() + "/mcp";
  const noKeys = tot.keys === 0;
  return `
  <div class="page-head"><div><h1>Overview</h1><p>MCP endpoint <code>${esc(mcpURL)}</code> <button class="ghost sm" data-act="copy" data-text="${esc(mcpURL)}">${icon("copy")}</button></p></div>
    <div class="row"><button data-act="refresh-quota">${icon("refresh")} Refresh credits</button><button class="primary" data-act="add-keys">${icon("plus")} Add keys</button></div></div>
  ${noKeys ? `<div class="card" style="margin-bottom:16px"><div class="empty"><b>Add your first API keys</b>Paste one or many Tavily, Exa or Parallel keys. SearchHub rotates them and fails over automatically.<div style="margin-top:14px"><button class="primary" data-act="add-keys">${icon("plus")} Add keys</button></div></div></div>` : ""}
  <div class="grid g4" style="margin-bottom:16px">
    <div class="card stat"><div class="label">Usable keys</div><div class="value">${tot.usable}<span class="muted" style="font-size:16px"> / ${tot.keys}</span></div><div class="sub">${tot.keys - tot.usable ? `${tot.keys - tot.usable} benched or disabled` : "all keys healthy"}</div></div>
    <div class="card stat"><div class="label">Provider calls today</div><div class="value">${fmtN(tot.calls)}</div><div class="sub">${fmtN(ps.reduce((a, p) => a + p.week.calls, 0))} in the last 7 days</div></div>
    <div class="card stat"><div class="label">Success rate today</div><div class="value">${tot.calls ? pct(tot.ok, tot.calls) + "%" : "—"}</div><div class="sub">${fmtN(tot.calls - tot.ok)} failed calls</div></div>
    <div class="card stat"><div class="label">Avg provider latency</div><div class="value">${tot.calls ? (tot.lat / tot.calls / 1000).toFixed(2) + "s" : "—"}</div><div class="sub">strategy: ${esc(o.settings.search.strategy)} · ${esc(o.settings.search.rotation)}</div></div>
  </div>
  <div class="grid g3" style="margin-bottom:16px">${ps.map(provCard).join("")}</div>
  <div class="grid g2">
    <div class="card"><div class="row" style="justify-content:space-between;margin-bottom:8px"><h2 style="margin:0">Provider calls · last 14 days</h2>
      <div class="legend">${PROVIDERS.map((p) => `<span><i class="dot" style="background:${color(p)}"></i>${TITLES[p]}</span>`).join("")}</div></div>
      <div id="chart">${chartSVG(S.usage)}</div></div>
    <div class="card flush"><div class="card-head"><h2>Recent requests</h2><a href="#/activity">View all →</a></div>${reqTable(o.recent || [], true)}</div>
  </div>`;
}

function provCard(p) {
  const [h, hs] = provHealth(p);
  const caps = [p.search && "search", p.extract && "extract"].filter(Boolean).join(" · ");
  const q = p.quota_limit > 0 ? `<div><div class="row small" style="justify-content:space-between"><span class="muted">Credits used (keys with credit API)</span><span>${fmtN(Math.round(p.quota_used))} / ${fmtN(Math.round(p.quota_limit))}</span></div>
    <div class="meter ${pct(p.quota_used, p.quota_limit) > 90 ? "bad" : pct(p.quota_used, p.quota_limit) > 70 ? "warn" : ""}"><i style="width:${Math.min(100, pct(p.quota_used, p.quota_limit))}%"></i></div></div>` : "";
  const brk = Object.entries(p.breaker_secs || {}).map(([op, s]) => `<div class="notice warn small">${esc(op)} paused for ${dur(s)} after repeated errors</div>`).join("");
  return `<div class="card prov">
    <div class="prov-top"><div class="prov-icon" style="background:${color(p.name)}">${esc(p.title[0])}</div>
      <div class="grow"><div class="prov-name">${esc(p.title)}</div><div class="prov-caps">${caps}${p.search_rank >= 0 ? ` · #${p.search_rank + 1} in search order` : ""}</div></div>
      <span class="pill s-${hs}">${h}</span></div>
    <div>${keyBar(p)}<div class="legend" style="margin-top:6px">${p.keys ? Object.entries(p.by_status).map(([s, n]) => `<span><i class="dot" style="background:${STATUS_COLOR[s]}"></i>${n} ${esc((STATUS_LABEL[s] || s).toLowerCase())}</span>`).join("") : `<span>no keys yet</span>`}</div></div>
    <div class="prov-stats"><div><b>${fmtN(p.today.calls)}</b><span>calls today</span></div><div><b>${p.today.calls ? pct(p.today.ok, p.today.calls) + "%" : "—"}</b><span>success</span></div><div><b>${p.today.calls ? (p.today.avg_latency_ms / 1000).toFixed(1) + "s" : "—"}</b><span>avg latency</span></div></div>
    ${q}${brk}
    <div class="row small muted"><span>Spend 7d: ${cost(p.week.cost, p.cost_unit)}</span><span class="grow"></span>
      <button class="sm" data-act="goto-keys" data-p="${p.name}">${icon("key")} Keys</button>
      ${p.keys ? `<button class="sm" data-act="test-provider" data-p="${p.name}">${icon("test")} Test</button>` : ""}
      ${p.keys && p.usable < p.keys ? `<button class="sm" data-act="reset-provider" data-p="${p.name}">${icon("undo")} Reset</button>` : ""}</div>
  </div>`;
}

function chartSVG(rows) {
  const days = [];
  for (let i = 13; i >= 0; i--) { const d = new Date(Date.now() - i * 864e5); days.push(d.toISOString().slice(0, 10)); }
  // Usage rows use local dates; build them the same way.
  const local = (d) => { const x = new Date(d); return `${x.getFullYear()}-${String(x.getMonth() + 1).padStart(2, "0")}-${String(x.getDate()).padStart(2, "0")}`; };
  const dayKeys = days.map((_, i) => local(Date.now() - (13 - i) * 864e5));
  const by = {};
  for (const r of rows) { by[r.day] ??= {}; by[r.day][r.provider] = (by[r.day][r.provider] || 0) + r.calls; }
  const totals = dayKeys.map((d) => PROVIDERS.reduce((a, p) => a + (by[d]?.[p] || 0), 0));
  const maxV = Math.max(4, ...totals);
  const W = 640, H = 220, L = 34, B = 24, T = 8, bw = (W - L) / 14;
  const y = (v) => H - B - (v / maxV) * (H - B - T);
  let g = `<g class="grid">`;
  for (let i = 0; i <= 4; i++) { const v = Math.round((maxV / 4) * i); g += `<line x1="${L}" x2="${W}" y1="${y(v)}" y2="${y(v)}"/><text x="${L - 6}" y="${y(v) + 4}" text-anchor="end">${v}</text>`; }
  g += `</g>`;
  let bars = "";
  dayKeys.forEach((d, i) => {
    let acc = 0;
    const x = L + i * bw + bw * 0.18, w = bw * 0.64;
    const tip = PROVIDERS.filter((p) => by[d]?.[p]).map((p) => `${TITLES[p]}: ${by[d][p]}`).join(" · ") || "no calls";
    bars += `<g data-tip="${esc(d + " — " + tip)}"><rect x="${L + i * bw}" y="${T}" width="${bw}" height="${H - B - T}" fill="transparent"/>`;
    for (const p of PROVIDERS) {
      const v = by[d]?.[p] || 0;
      if (!v) continue;
      const y0 = y(acc), y1 = y(acc + v);
      bars += `<rect x="${x}" y="${y1}" width="${w}" height="${Math.max(1, y0 - y1)}" rx="2" fill="${color(p)}"/>`;
      acc += v;
    }
    bars += `</g>`;
    if (i % 2 === 1 || i === 13) bars += `<text x="${x + w / 2}" y="${H - 6}" text-anchor="middle">${d.slice(5)}</text>`;
  });
  return `<svg class="chart" viewBox="0 0 ${W} ${H}" preserveAspectRatio="none">${g}${bars}</svg>`;
}

function reqTable(rows, compact) {
  if (!rows.length) return `<div class="empty"><b>No requests yet</b>Run a search in the Playground or connect an agent.</div>`;
  return `<table><thead><tr><th>Time</th>${compact ? "" : "<th>Client</th><th>Tool</th>"}<th>Query</th><th>Providers</th><th>Status</th><th class="num">Results</th><th class="num">Latency</th></tr></thead><tbody>
  ${rows.map((r) => {
    const open = S.expanded.has(r.id);
    let detail = "";
    if (!compact && open) {
      let atts = [];
      try { atts = JSON.parse(r.detail || "[]") || []; } catch { /* ignore */ }
      detail = `<tr><td colspan="8" style="background:var(--panel-2)"><div class="timeline">${atts.length ? atts.map(attemptRow).join("") : '<span class="muted">served from cache</span>'}</div></td></tr>`;
    }
    return `<tr ${compact ? "" : `data-act="toggle-req" data-id="${r.id}" style="cursor:pointer"`}>
      <td class="muted small" style="white-space:nowrap">${time(r.ts)}</td>
      ${compact ? "" : `<td class="small">${esc(r.client)}</td><td><span class="tag">${esc(r.tool)}</span></td>`}
      <td class="trunc" title="${esc(r.query)}">${esc(r.query) || '<span class="muted">(not logged)</span>'}</td>
      <td class="small">${r.cached ? '<span class="tag">cache</span>' : esc(r.providers || "—")}</td>
      <td>${statusPill(r.status)}</td><td class="num">${r.results}</td><td class="num muted">${(r.latency_ms / 1000).toFixed(2)}s</td></tr>${detail}`;
  }).join("")}</tbody></table>`;
}

function attemptRow(a) {
  return `<div class="step"><span class="prov-icon" style="width:22px;height:22px;font-size:11px;border-radius:6px;background:${color(a.provider)}">${esc((a.provider || "?")[0].toUpperCase())}</span>
    <b style="min-width:80px">${esc(TITLES[a.provider] || a.provider)}</b><span class="muted small" style="min-width:110px">${esc(a.key || "")}</span>
    ${statusPill(a.status, a.kind && a.status !== "ok" ? a.kind : "")}<span class="small grow">${a.status === "ok" || a.status === "empty" ? `${a.results || 0} results` : esc(a.message || "")}</span>
    <span class="muted small">${a.latency_ms ? (a.latency_ms / 1000).toFixed(2) + "s" : ""}</span></div>`;
}

// ---------- keys page ----------
function renderKeys() {
  const ks = S.keys;
  const counts = { all: ks.length };
  for (const k of ks) counts[k.provider] = (counts[k.provider] || 0) + 1;
  let rows = ks.filter((k) => S.keyTab === "all" || k.provider === S.keyTab);
  if (S.keyStatus) rows = rows.filter((k) => k.status === S.keyStatus);
  if (S.keyFilter) { const f = S.keyFilter.toLowerCase(); rows = rows.filter((k) => (k.label + " " + k.masked + " " + k.provider).toLowerCase().includes(f)); }
  const info = S.overview?.providers.find((p) => p.name === S.keyTab);
  return `
  <div class="page-head"><div><h1>API keys</h1><p>Keys rotate automatically. Rate-limited, exhausted and invalid keys are benched and come back on their own.</p></div>
    <div class="row">${S.keyTab !== "all" && counts[S.keyTab] ? `<button data-act="test-provider" data-p="${S.keyTab}">${icon("test")} Test all</button>` : ""}<button class="primary" data-act="add-keys" data-p="${S.keyTab === "all" ? "" : S.keyTab}">${icon("plus")} Add keys</button></div></div>
  <div class="tabs">${["all", ...PROVIDERS].map((t) => `<button class="${S.keyTab === t ? "on" : ""}" data-act="key-tab" data-t="${t}">${t === "all" ? "All" : TITLES[t]} <span class="count">${counts[t] || 0}</span></button>`).join("")}</div>
  ${info ? `<div class="notice small" style="margin-bottom:12px">${esc(info.notes)} <a href="${esc(info.signup_url)}" target="_blank" rel="noopener">Get keys →</a></div>` : ""}
  <div class="row" style="margin-bottom:12px"><input placeholder="Filter by label or key…" value="${esc(S.keyFilter)}" data-input="key-filter" style="width:260px">
    <select data-change="key-status"><option value="">All statuses</option>${Object.entries(STATUS_LABEL).map(([s, l]) => `<option value="${s}" ${S.keyStatus === s ? "selected" : ""}>${l}</option>`).join("")}</select>
    <span class="grow"></span><span class="muted small">${rows.length} key${rows.length === 1 ? "" : "s"}</span></div>
  <div class="card flush">${rows.length ? `<table><thead><tr><th>Status</th><th>Key</th>${S.keyTab === "all" ? "<th>Provider</th>" : ""}<th class="num">Today</th><th class="num">Month</th><th>Credits</th><th>Last used</th><th></th></tr></thead><tbody>
    ${rows.map(keyRow).join("")}</tbody></table>`
    : `<div class="empty"><b>${ks.length ? "No keys match" : "No keys yet"}</b>${ks.length ? "Try another filter." : "Add keys to start searching."}</div>`}</div>`;
}

function keyRow(k) {
  const cool = k.cooldown_secs > 0 ? dur(k.cooldown_secs) : "";
  const cap = (n, lim) => `${fmtN(n)}${lim ? `<span class="muted"> / ${fmtN(lim)}</span>` : ""}`;
  let credits = '<span class="muted">—</span>';
  if (k.quota_limit > 0 && k.quota_used != null) {
    const pc = pct(k.quota_used, k.quota_limit);
    credits = `<div style="min-width:110px"><div class="small">${fmtN(Math.round(k.quota_used))} / ${fmtN(Math.round(k.quota_limit))}</div><div class="meter ${pc > 90 ? "bad" : pc > 70 ? "warn" : ""}"><i style="width:${Math.min(100, pc)}%"></i></div></div>`;
  }
  return `<tr>
    <td>${statusPill(k.status, cool)}${k.reason ? `<div class="muted small trunc" style="max-width:220px;margin-top:3px" title="${esc(k.reason)}">${esc(k.reason)}</div>` : ""}</td>
    <td><div style="font-weight:600">${esc(k.label) || '<span class="muted" style="font-weight:400">no label</span>'}</div><div class="mono muted">${esc(k.masked)} <span class="tag">${esc(k.source)}</span></div></td>
    ${S.keyTab === "all" ? `<td><span class="row" style="gap:6px"><i class="dot" style="width:8px;height:8px;border-radius:99px;background:${color(k.provider)}"></i>${esc(TITLES[k.provider] || k.provider)}</span></td>` : ""}
    <td class="num">${cap(k.today, k.daily_limit)}</td><td class="num">${cap(k.month, k.monthly_limit)}</td>
    <td>${credits}</td>
    <td class="small"><div>${ago(k.last_used_at)}</div>${k.last_error ? `<div class="muted trunc" style="max-width:200px" title="${esc(k.last_error)}">⚠ ${esc(k.last_error)}</div>` : ""}</td>
    <td><div class="actions">
      <label class="switch" title="${k.enabled ? "Enabled" : "Disabled"}"><input type="checkbox" ${k.enabled ? "checked" : ""} data-change="key-enable" data-id="${k.id}"><span></span></label>
      <button class="ghost sm" title="Test this key" data-act="test-key" data-id="${k.id}">${icon("test")}</button>
      ${k.status !== "active" && k.status !== "disabled" ? `<button class="ghost sm" title="Clear cooldown" data-act="reset-key" data-id="${k.id}">${icon("undo")}</button>` : ""}
      <button class="ghost sm" title="Edit" data-act="edit-key" data-id="${k.id}">${icon("edit")}</button>
      <button class="ghost sm danger" title="Delete" data-act="del-key" data-id="${k.id}">${icon("trash")}</button></div></td></tr>`;
}

function addKeysModal(pre) {
  const provs = S.overview?.providers || [];
  const cur = pre || (S.keyTab !== "all" ? S.keyTab : "tavily");
  const info = (n) => provs.find((p) => p.name === n);
  const hint = (n) => { const i = info(n); return i ? `${esc(i.notes)} Key format: <code>${esc(i.key_hint)}</code>. <a href="${esc(i.signup_url)}" target="_blank" rel="noopener">Get keys →</a>` : ""; };
  modal({
    title: "Add API keys",
    body: `<label class="field">Provider<select id="ak-p">${PROVIDERS.map((p) => `<option value="${p}" ${p === cur ? "selected" : ""}>${TITLES[p]}</option>`).join("")}</select></label>
      <div class="notice small" id="ak-hint">${hint(cur)}</div>
      <label class="field">Keys <span class="hint">One per line, or separated by commas. Duplicates are ignored.</span><textarea id="ak-k" rows="6" placeholder="tvly-xxxxxxxx&#10;tvly-yyyyyyyy" spellcheck="false" autocomplete="off"></textarea></label>
      <label class="field">Label <span class="hint">Optional, e.g. the account or owner. Applied to every key above.</span><input id="ak-l" placeholder="personal, team-a, free tier…"></label>
      <label class="check"><input type="checkbox" id="ak-t" checked> Test keys after adding (uses a free or very cheap call)</label>`,
    foot: `<button data-act="close-modal">Cancel</button><button class="primary" id="ak-go">${icon("plus")} Add keys</button>`,
    onMount: (ov) => {
      $("#ak-p", ov).onchange = (e) => { $("#ak-hint", ov).innerHTML = hint(e.target.value); };
      $("#ak-go", ov).onclick = async (e) => {
        const btn = e.currentTarget;
        btn.disabled = true; btn.innerHTML = `<span class="spin"></span> Adding…`;
        try {
          const r = await api("POST", "/api/keys", { provider: $("#ak-p", ov).value, keys: $("#ak-k", ov).value, label: $("#ak-l", ov).value, test: $("#ak-t", ov).checked });
          closeModal();
          const bad = (r.tests || []).filter((t) => !t.ok);
          let msg = `Added ${r.added} key${r.added === 1 ? "" : "s"}${r.duplicates ? ` (${r.duplicates} already present)` : ""}.`;
          if (r.tests?.length) msg += bad.length ? ` ${bad.length} failed the test — see the key list.` : " All passed the test.";
          toast(msg, bad.length ? "err" : "ok");
          S.keyTab = $("#ak-p", ov)?.value || S.keyTab;
          await refresh();
        } catch (err) { toast(err.message, "err"); btn.disabled = false; btn.innerHTML = `${icon("plus")} Add keys`; }
      };
    },
  });
}

function editKeyModal(k) {
  modal({
    title: `Edit ${TITLES[k.provider]} key ${k.masked}`,
    body: `<label class="field">Label<input id="ek-l" value="${esc(k.label)}"></label>
      <div class="grid g2"><label class="field">Daily request cap <span class="hint">0 = provider default (${fmtN(S.settings?.providers?.[k.provider]?.daily_limit || 0) || "unlimited"})</span><input id="ek-d" type="number" min="0" value="${k.key_daily_limit}"></label>
      <label class="field">Monthly request cap <span class="hint">0 = provider default (${fmtN(S.settings?.providers?.[k.provider]?.monthly_limit || 0) || "unlimited"})</span><input id="ek-m" type="number" min="0" value="${k.key_monthly_limit}"></label></div>
      <label class="check"><input type="checkbox" id="ek-e" ${k.enabled ? "checked" : ""}> Enabled</label>
      <div class="small muted">Fingerprint <code>${esc(k.fingerprint)}</code> · added ${ago(k.created_at)} · source ${esc(k.source)}</div>`,
    foot: `<button data-act="close-modal">Cancel</button><button class="primary" id="ek-go">Save</button>`,
    onMount: (ov) => {
      $("#ek-go", ov).onclick = async () => {
        try {
          await api("PATCH", `/api/keys/${k.id}`, { label: $("#ek-l", ov).value, enabled: $("#ek-e", ov).checked, daily_limit: +$("#ek-d", ov).value || 0, monthly_limit: +$("#ek-m", ov).value || 0 });
          closeModal(); toast("Saved", "ok"); await refresh();
        } catch (e) { toast(e.message, "err"); }
      };
    },
  });
}

// ---------- routing page ----------
function renderRouting() {
  const d = S.draft;
  if (!d) return `<div class="empty"><span class="spin"></span></div>`;
  const provs = S.overview?.providers || [];
  const pinfo = (n) => provs.find((p) => p.name === n) || { keys: 0, title: TITLES[n] };
  const seg = (path, opts) => `<div class="seg">${opts.map(([v, l]) => `<button class="${get(d, path) === v ? "on" : ""}" data-act="set" data-path="${path}" data-v="${v}">${l}</button>`).join("")}</div>`;
  const num = (path, label, hint, attrs = "") => `<label class="field">${label}${hint ? ` <span class="hint">${hint}</span>` : ""}<input type="number" ${attrs} value="${esc(get(d, path))}" data-set="${path}" data-type="num"></label>`;
  const txt = (path, label, hint, ph = "") => `<label class="field">${label}${hint ? ` <span class="hint">${hint}</span>` : ""}<input value="${esc(get(d, path))}" placeholder="${esc(ph)}" data-set="${path}"></label>`;
  const orderList = (key, op) => {
    const list = get(d, key);
    const rest = PROVIDERS.filter((p) => !list.includes(p) && pinfo(p)[op]);
    return `<div class="order">${list.map((n, i) => {
      const p = pinfo(n);
      const off = d.providers[n]?.disabled;
      return `<div class="item ${off ? "off" : ""}"><span class="rank">${i + 1}</span><span class="prov-icon" style="width:24px;height:24px;font-size:12px;border-radius:6px;background:${color(n)}">${esc(p.title[0])}</span>
        <b class="grow">${esc(p.title)}</b><span class="muted small">${p.keys ? `${p.usable}/${p.keys} keys` : (p[op + "_keyless"] ? "keyless" : "no keys")}</span>
        <button class="ghost sm" data-act="order-move" data-key="${key}" data-i="${i}" data-d="-1" ${i === 0 ? "disabled" : ""}>${icon("up")}</button>
        <button class="ghost sm" data-act="order-move" data-key="${key}" data-i="${i}" data-d="1" ${i === list.length - 1 ? "disabled" : ""}>${icon("down")}</button>
        <button class="ghost sm" title="Remove from this list" data-act="order-remove" data-key="${key}" data-i="${i}">${icon("x")}</button></div>`;
    }).join("")}</div>${rest.length ? `<div class="row small" style="margin-top:8px"><span class="muted">Add:</span>${rest.map((n) => `<button class="sm" data-act="order-add" data-key="${key}" data-n="${n}">${icon("plus")} ${TITLES[n]}</button>`).join("")}</div>` : ""}`;
  };
  return `
  <div class="page-head"><div><h1>Routing</h1><p>How searches are spread across providers and keys. Changes apply immediately to new requests.</p></div>
    <div class="row"><button data-act="reset-settings">${icon("undo")} Reset to file defaults</button><button data-act="clear-cache">Clear cache</button></div></div>
  ${S.dirty ? `<div class="card row" style="position:sticky;top:10px;z-index:5;margin-bottom:16px;border-color:var(--accent)"><b class="grow">You have unsaved changes</b><button data-act="discard">Discard</button><button class="primary" data-act="save-settings">Save changes</button></div>` : ""}
  <div class="grid g2" style="margin-bottom:16px">
    <div class="card"><h2>Search strategy</h2>
      <div class="row" style="margin-bottom:6px">${seg("search.strategy", [["fallback", "Fallback"], ["fanout", "Fan-out"]])}</div>
      <p class="muted small" style="margin:0 0 14px">${d.search.strategy === "fanout" ? "Queries several providers in parallel and merges results (reciprocal-rank fusion, consensus boost, URL de-duplication). Better recall; spends more credits." : "Tries providers in order and stops at the first that returns results. Cheapest. Agents can still ask for fan-out per call."}</p>
      <h3>Which provider goes first</h3>
      <div class="row" style="margin-bottom:6px">${seg("search.rotation", [["priority", "Priority"], ["round_robin", "Round robin"], ["weighted", "Weighted"]])}</div>
      <p class="muted small" style="margin:0 0 14px">${{ priority: "Always start with #1 in the order below; others are fallbacks.", round_robin: "Rotate the starting provider on each request to spread spend evenly.", weighted: "Pick the starting provider at random, weighted by provider weight × usable keys. Load drains away from providers whose keys run out." }[d.search.rotation]}</p>
      <div class="kv">${num("search.fanout_count", "Fan-out providers", "", 'min="1" max="6"')}${num("search.max_results", "Default results", "", 'min="1" max="30"')}${num("search.snippet_chars", "Snippet chars", "per result")}${num("search.max_key_attempts", "Key attempts", "per provider")}${txt("search.total_timeout", "Total timeout", "", "45s")}${txt("search.cache_ttl", "Cache TTL", "0 = off", "10m")}</div>
    </div>
    <div class="card"><h2>Search order</h2>${orderList("search.order", "search")}
      <h2 style="margin-top:20px">Extract (page reading) order</h2>${orderList("extract.order", "extract")}
      <div class="kv" style="margin-top:12px">${num("extract.max_chars", "Max chars per page", "default")}${txt("extract.cache_ttl", "Page cache TTL", "", "30m")}</div></div>
  </div>
  <div class="card flush" style="margin-bottom:16px"><div class="card-head"><h2>Providers</h2><span class="muted small">Per-key caps apply to every key of the provider unless the key overrides them.</span></div>
    <table><thead><tr><th>Provider</th><th>Enabled</th><th>Key rotation</th><th>Default depth</th><th>Timeout</th><th>Daily cap / key</th><th>Monthly cap / key</th><th>Weight</th><th>Base URL</th></tr></thead><tbody>
    ${PROVIDERS.map((n) => { const ps = d.providers[n] || {}; const b = `providers.${n}`; return `<tr>
      <td style="white-space:nowrap"><span class="row" style="gap:8px;flex-wrap:nowrap"><span class="prov-icon" style="width:24px;height:24px;font-size:12px;border-radius:6px;background:${color(n)}">${TITLES[n][0]}</span><b>${TITLES[n]}</b></span></td>
      <td><label class="switch"><input type="checkbox" ${ps.disabled ? "" : "checked"} data-set="${b}.disabled" data-type="notbool"><span></span></label></td>
      <td><select data-set="${b}.key_strategy">${[["round_robin", "Round robin"], ["fill_first", "Fill first"], ["least_used", "Least used today"]].map(([v, l]) => `<option value="${v}" ${ps.key_strategy === v ? "selected" : ""}>${l}</option>`).join("")}</select></td>
      <td><select data-set="${b}.default_depth">${["fast", "basic", "advanced"].map((v) => `<option ${ps.default_depth === v ? "selected" : ""}>${v}</option>`).join("")}</select></td>
      <td><input style="width:70px" value="${esc(ps.timeout)}" data-set="${b}.timeout"></td>
      <td><input style="width:90px" type="number" min="0" value="${ps.daily_limit || 0}" data-set="${b}.daily_limit" data-type="num"></td>
      <td><input style="width:90px" type="number" min="0" value="${ps.monthly_limit || 0}" data-set="${b}.monthly_limit" data-type="num"></td>
      <td><input style="width:64px" type="number" step="0.1" min="0" value="${ps.weight}" data-set="${b}.weight" data-type="num"></td>
      <td><input style="width:170px" value="${esc(ps.base_url || "")}" placeholder="default" data-set="${b}.base_url"></td></tr>`; }).join("")}
    </tbody></table></div>
  <div class="grid g2">
    <div class="card"><h2>Key cooldowns</h2><p class="muted small" style="margin-top:-6px">How long a key is benched after each kind of failure. A provider's Retry-After header wins when longer. Repeated rate limits back off exponentially.</p>
      <div class="kv">${txt("key_policy.rate_limit_cooldown", "Rate limited (429)", "", "60s")}${txt("key_policy.quota_cooldown", "Out of credits", "re-checked after", "24h")}${txt("key_policy.invalid_cooldown", "Invalid key (401)", "", "168h")}${num("key_policy.breaker_threshold", "Pause provider after", "transient errors in a row")}${txt("key_policy.breaker_cooldown", "Pause duration", "", "2m")}</div></div>
    <div class="card"><h2>Logging</h2>
      <label class="check" style="margin-bottom:12px"><input type="checkbox" ${d.log_queries ? "checked" : ""} data-set="log_queries" data-type="bool"> Store query text in the activity log</label>
      <div class="kv">${num("log_retention_days", "Keep activity for", "days")}</div></div>
  </div>`;
}

function get(o, path) { return path.split(".").reduce((a, k) => (a == null ? a : a[k]), o); }
function set(o, path, v) { const ks = path.split("."); const last = ks.pop(); const t = ks.reduce((a, k) => (a[k] ??= {}), o); t[last] = v; }

// ---------- playground ----------
function renderPlayground() {
  const P = S.play;
  const chips = (sel, list) => `<div class="chips">${list.map((n) => `<span class="chip ${sel.includes(n) ? "on" : ""}" data-act="play-chip" data-n="${n}">${TITLES[n]}</span>`).join("")}</div>`;
  const sel = (k, opts) => `<select data-play="${k}">${opts.map(([v, l]) => `<option value="${v}" ${P[k] === v ? "selected" : ""}>${l}</option>`).join("")}</select>`;
  let outHTML = "";
  if (P.busy) outHTML = `<div class="empty"><span class="spin"></span><div style="margin-top:8px">Searching…</div></div>`;
  else if (P.tab === "search" && P.out) {
    const o = P.out.outcome;
    const res = o?.results || [];
    outHTML = `<div class="grid g2" style="grid-template-columns:3fr 2fr">
      <div class="card"><div class="row" style="justify-content:space-between;margin-bottom:10px"><h2 style="margin:0">${res.length} results ${o?.cached ? '<span class="tag">cached</span>' : ""}</h2>
        <div class="seg"><button class="${P.agentView ? "" : "on"}" data-act="agent-view" data-v="0">Results</button><button class="${P.agentView ? "on" : ""}" data-act="agent-view" data-v="1">What the agent sees</button></div></div>
        ${P.agentView ? `<pre class="agent">${esc(P.out.text || "")}</pre>` : `${o?.answer ? `<div class="notice" style="margin-bottom:10px"><b>Answer (${esc(o.answer_from)}):</b> ${esc(o.answer)}</div>` : ""}
        <div class="results">${res.map((r, i) => `<div class="result"><div class="t">${i + 1}. <a href="${esc(r.url)}" target="_blank" rel="noopener noreferrer">${esc(r.title || r.url)}</a></div><div class="u">${esc(r.url)}</div>
          <div class="row small" style="margin-top:4px">${(r.providers || []).map((p) => `<span class="tag" style="border-color:${color(p)};color:${color(p)}">${TITLES[p] || p}</span>`).join("")}${r.published ? `<span class="muted">${esc(r.published)}</span>` : ""}</div>
          <div class="s">${esc(r.snippet)}</div></div>`).join("") || `<div class="empty">${esc(P.out.error || "No results")}</div>`}</div>`}</div>
      <div class="card"><h2>Routing trace · ${((o?.elapsed_ms || 0) / 1000).toFixed(2)}s</h2><div class="timeline">${(o?.attempts || []).map(attemptRow).join("") || '<span class="muted">served from cache</span>'}</div>
        ${P.out.error ? `<div class="notice warn" style="margin-top:10px">${esc(P.out.error)}</div>` : ""}</div></div>`;
  } else if (P.tab === "extract" && P.ext) {
    const o = P.ext.outcome;
    outHTML = `<div class="grid g2" style="grid-template-columns:3fr 2fr"><div class="card"><h2>Agent view</h2><pre class="agent">${esc(P.ext.text || P.ext.error || "")}</pre></div>
      <div class="card"><h2>Routing trace · ${((o?.elapsed_ms || 0) / 1000).toFixed(2)}s</h2><div class="timeline">${(o?.attempts || []).map(attemptRow).join("") || '<span class="muted">served from cache</span>'}</div></div></div>`;
  }
  const searchForm = `<div class="card" style="margin-bottom:16px">
      <form class="row" data-form="play-search" style="margin-bottom:14px"><input id="pq" class="grow" style="font-size:15px;padding:10px 14px" placeholder="Search the web through your key pool…" value="${esc(P.query || "")}" autocomplete="off">
        <button class="primary" type="submit" style="padding:10px 18px" ${P.busy ? "disabled" : ""}>${icon("play")} Search</button></form>
      <div class="row" style="gap:16px;align-items:flex-start">
        <label class="field">Strategy ${sel("strategy", [["", "Default"], ["fallback", "Fallback"], ["fanout", "Fan-out"]])}</label>
        <label class="field">Depth ${sel("depth", [["", "Provider default"], ["fast", "Fast"], ["basic", "Basic"], ["advanced", "Advanced"]])}</label>
        <label class="field">Topic ${sel("topic", [["", "General"], ["news", "News"], ["finance", "Finance"]])}</label>
        <label class="field">Time range ${sel("time_range", [["", "Any time"], ["day", "Past day"], ["week", "Past week"], ["month", "Past month"], ["year", "Past year"]])}</label>
        <label class="field">Results<input type="number" min="1" max="30" value="${P.max_results}" data-play="max_results" style="width:80px"></label>
        <label class="field">Providers <span class="hint">none selected = configured order</span>${chips(P.providers, PROVIDERS)}</label>
        <div class="field" style="gap:6px;padding-top:4px"><label class="check"><input type="checkbox" ${P.include_answer ? "checked" : ""} data-play="include_answer"> Include answer (Tavily)</label>
        <label class="check"><input type="checkbox" ${P.no_cache ? "checked" : ""} data-play="no_cache"> Bypass cache</label></div>
      </div></div>`;
  const extractForm = `<div class="card" style="margin-bottom:16px"><form data-form="play-extract" class="grid" style="gap:12px">
      <label class="field">URLs <span class="hint">one per line, up to 10</span><textarea id="pu" rows="3" placeholder="https://example.com/article">${esc(P.urls || "")}</textarea></label>
      <div class="row" style="align-items:flex-end"><label class="field grow">Focus (optional)<input id="pf" value="${esc(P.focus || "")}" placeholder="what to look for on the page"></label>
        <label class="field">Max chars<input id="pm" type="number" value="${P.max_chars || 4000}" style="width:110px"></label>
        <label class="field">Providers ${chips(P.providers, ["tavily", "exa", "parallel", "jina", "firecrawl"])}</label>
        <button class="primary" type="submit" ${P.busy ? "disabled" : ""}>${icon("play")} Fetch</button></div></form></div>`;
  return `<div class="page-head"><div><h1>Playground</h1><p>Run the exact tools your agents call, and see which provider and key served each request.</p></div></div>
    <div class="tabs"><button class="${P.tab === "search" ? "on" : ""}" data-act="play-tab" data-t="search">web_search</button><button class="${P.tab === "extract" ? "on" : ""}" data-act="play-tab" data-t="extract">web_extract</button></div>
    ${P.tab === "search" ? searchForm : extractForm}${outHTML}`;
}

// ---------- activity ----------
function renderActivity() {
  return `<div class="page-head"><div><h1>Activity</h1><p>Every tool call from agents, the CLI and the playground. Click a row to see each provider and key attempt.</p></div>
    <div class="row"><input placeholder="Search queries, clients, providers…" value="${esc(S.reqQuery)}" data-input="req-q" style="width:280px"><button data-act="reload-req">${icon("refresh")} Refresh</button></div></div>
    <div class="card flush">${reqTable(S.requests, false)}</div>
    ${S.requests.length >= 100 ? `<div class="row" style="justify-content:center;margin-top:12px"><button data-act="more-req">Load more</button></div>` : ""}`;
}

// ---------- clients & access ----------
const PROXIED = ["tavily", "exa", "firecrawl", "parallel", "brave", "jina"];

function snippets(token) {
  const url = ORIGIN() + "/mcp";
  const tok = token || "<YOUR_SEARCHHUB_KEY>";
  const needTok = !S.me?.mcp_open || token;
  const hdr = needTok ? ` \\\n  --header "Authorization: Bearer ${tok}"` : "";
  return {
    claude: { label: "Claude Code", lang: "bash", text: `claude mcp add --transport http searchhub ${url}${hdr}` },
    skill: { label: "Agent skill", lang: "bash", text: skillSnippet(tok) },
    json: { label: "MCP JSON", lang: "json", text: JSON.stringify({ mcpServers: { searchhub: needTok ? { type: "http", url, headers: { Authorization: `Bearer ${tok}` } } : { type: "http", url } } }, null, 2) },
    codex: { label: "Codex", lang: "toml", text: `# ~/.codex/config.toml\n[mcp_servers.searchhub]\nurl = "${url}"${needTok ? `\nbearer_token_env_var = "SEARCHHUB_TOKEN"   # export SEARCHHUB_TOKEN=${tok}` : ""}` },
    curl: { label: "REST (curl)", lang: "bash", text: apiExamples(tok) },
    python: { label: "Python SDKs", lang: "python", text: sdkExamples(tok) },
  };
}

function skillSnippet(tok) {
  const o = ORIGIN();
  return `# Installs a SKILL.md + helper script that any skills-aware agent can use
# (default: ~/.claude/skills; pass another folder, e.g. ~/.codex/skills)
curl -fsSL ${o}/skill/install.sh | sh
export SEARCHHUB_API_KEY=${tok}

# Or call the search API directly:
curl -s ${o}/v1/search -H "Authorization: Bearer ${tok}" \\
  -H "Content-Type: application/json" -d '{"query": "latest Go release", "max_results": 5}'`;
}

function apiExamples(tok) {
  const o = ORIGIN();
  return `# Same request bodies and responses as the real APIs.
# Only the base URL and the key change.

curl ${o}/tavily/search \\
  -H "Authorization: Bearer ${tok}" -H "Content-Type: application/json" \\
  -d '{"query": "latest Go release", "max_results": 3}'

curl ${o}/exa/search \\
  -H "x-api-key: ${tok}" -H "Content-Type: application/json" \\
  -d '{"query": "latest Go release", "numResults": 3}'

curl ${o}/firecrawl/v2/scrape \\
  -H "Authorization: Bearer ${tok}" -H "Content-Type: application/json" \\
  -d '{"url": "https://go.dev/blog", "formats": ["markdown"]}'

curl ${o}/parallel/v1/search \\
  -H "x-api-key: ${tok}" -H "Content-Type: application/json" \\
  -d '{"objective": "latest Go release", "search_queries": ["Go release"]}'`;
}

function sdkExamples(tok) {
  const o = ORIGIN();
  return `KEY = "${tok}"

from tavily import TavilyClient
tavily = TavilyClient(api_key=KEY, api_base_url="${o}/tavily")

from exa_py import Exa
exa = Exa(api_key=KEY, base_url="${o}/exa")

from firecrawl import Firecrawl
firecrawl = Firecrawl(api_key=KEY, api_url="${o}/firecrawl")

from parallel import Parallel
parallel = Parallel(api_key=KEY, base_url="${o}/parallel")`;
}

function limitText(c) {
  const parts = [];
  if (c.rpm_limit) parts.push(`${fmtN(c.rpm_limit)}/min`);
  if (c.daily_limit) parts.push(`${fmtN(c.daily_limit)}/day`);
  if (c.monthly_limit) parts.push(`${fmtN(c.monthly_limit)}/month`);
  return parts.length ? parts.join(" · ") : '<span class="muted">Unlimited</span>';
}

function usageCell(used, limit) {
  if (!limit) return `<span>${fmtN(used)}</span>`;
  const p = Math.min(100, pct(used, limit));
  const col = p >= 100 ? "var(--bad)" : p >= 80 ? "var(--warn)" : "var(--ok)";
  return `<div style="min-width:90px"><div class="small">${fmtN(used)} / ${fmtN(limit)}</div><div class="meter"><i style="width:${p}%;background:${col}"></i></div></div>`;
}

function clientStatus(c) {
  if (c.disabled) return statusPill("disabled");
  if (c.expires_at && !c.expires_at.startsWith("0001") && new Date(c.expires_at) < new Date()) return `<span class="pill" style="color:var(--bad)">Expired</span>`;
  if (c.daily_limit && c.today >= c.daily_limit) return `<span class="pill" style="color:#ca8a04">Daily limit hit</span>`;
  if (c.monthly_limit && c.month >= c.monthly_limit) return `<span class="pill" style="color:#a16207">Monthly limit hit</span>`;
  return statusPill("active");
}

function renderAgents() {
  const sn = snippets();
  const cur = sn[S.snippet] || sn.claude;
  const o = ORIGIN();
  const open = S.me?.mcp_open;
  const local = !S.me?.public_url && S.me?.listen && /^(127\.|localhost|\[::1\])/.test(S.me.listen) && /^(127\.|localhost|\[::1\])/.test(location.hostname);
  return `<div class="page-head"><div><h1>Clients &amp; access</h1><p>Give each person or agent their own SearchHub key. They use it with the MCP endpoint or as a drop-in for their Tavily, Exa, Firecrawl or Parallel key. Your provider keys are never shared.</p></div>
    <button class="primary" data-act="new-client">${icon("plus")} New client key</button></div>
  ${S.me?.public_url ? `<div class="notice small" style="margin-bottom:16px">Public address: <code>${esc(S.me.public_url)}</code>. Keyless access is off; every request needs a client key.</div>` : ""}
  ${local ? `<div class="notice small" style="margin-bottom:16px">The server listens on <code>${esc(S.me.listen)}</code>, so only programs on this machine can reach it. To let others in, change <code>listen</code> in the config (for example to your Tailscale address) and restart.</div>` : ""}
  <div class="grid g2" style="margin-bottom:16px">
    <div class="card"><h2>Endpoints</h2>
      <table class="kv-table"><tbody>
        <tr><td class="small muted">MCP</td><td><div class="copybox"><code>${esc(o)}/mcp</code><button data-act="copy" data-text="${esc(o)}/mcp">${icon("copy")}</button></div></td></tr>
        <tr><td class="small muted">Search API</td><td><div class="copybox"><code>${esc(o)}/v1/search</code><button data-act="copy" data-text="${esc(o)}/v1/search">${icon("copy")}</button></div></td></tr>
        <tr><td class="small muted">Agent skill</td><td><div class="copybox"><code>${esc(o)}/skill/SKILL.md</code><button data-act="copy" data-text="${esc(o)}/skill/SKILL.md">${icon("copy")}</button></div></td></tr>
        ${PROXIED.map((p) => `<tr><td class="small muted">${TITLES[p]} API</td><td><div class="copybox"><code>${esc(o)}/${p}</code><button data-act="copy" data-text="${esc(o)}/${p}">${icon("copy")}</button></div></td></tr>`).join("")}
        <tr><td class="small muted">Client portal</td><td><div class="copybox"><code>${esc(o)}/portal</code><button data-act="copy" data-text="${esc(o)}/portal">${icon("copy")}</button></div></td></tr>
      </tbody></table>
      <div class="notice ${open ? "warn" : ""} small" style="margin-top:12px">${open ? "Open: no client keys exist and the server only listens on localhost, so local programs can connect without a key. Creating a key makes keys required." : S.me?.public_mcp ? "public_mcp is on: keys are optional. Anyone who can reach this server can use your provider keys." : "Protected: every request needs a SearchHub client key."}</div>
      <p class="small muted" style="margin-bottom:0">Provider-compatible endpoints accept the client key wherever the provider's own key goes (<code>Authorization: Bearer</code>, <code>x-api-key</code>, or Tavily's <code>api_key</code> field). Calls rotate across your pooled keys and move to another key on rate limits or empty credits.</p></div>
    <div class="card"><div class="row" style="justify-content:space-between;margin-bottom:10px;gap:8px"><h2 style="margin:0">Setup snippet</h2>
      <div class="seg">${Object.entries(sn).map(([k, v]) => `<button class="${S.snippet === k ? "on" : ""}" data-act="snippet" data-k="${k}">${v.label}</button>`).join("")}</div></div>
      <div class="copybox"><pre class="mono">${esc(cur.text)}</pre><button data-act="copy" data-text="${esc(cur.text)}">${icon("copy")}</button></div></div>
  </div>
  <div class="card flush"><div class="card-head"><h2>Client keys</h2><span class="muted small">Keys are stored hashed and shown only once. Requests count against the limits below; searches and page reads count, status checks don't.</span></div>
    ${S.clients.length ? `<table><thead><tr><th>Client</th><th>Key</th><th>Status</th><th>Limits</th><th>Today</th><th>This month</th><th>Can use</th><th>On</th><th></th></tr></thead><tbody>
    ${S.clients.map((c) => `<tr><td><b>${esc(c.name)}</b>${c.note ? `<div class="small muted trunc" style="max-width:200px">${esc(c.note)}</div>` : ""}<div class="small muted">${ago(c.last_used_at) === "never" ? "never used" : "last used " + ago(c.last_used_at)}</div></td>
      <td class="mono muted small" style="white-space:nowrap">${esc(c.token_hint)}</td>
      <td>${clientStatus(c)}</td>
      <td class="small" style="white-space:nowrap">${limitText(c)}</td>
      <td>${usageCell(c.today, c.daily_limit)}</td>
      <td>${usageCell(c.month, c.monthly_limit)}</td>
      <td class="small" style="white-space:nowrap">${[c.allow_mcp ? "MCP/skill" : "", c.allow_proxy ? "Provider APIs" : ""].filter(Boolean).join(" + ")}<div class="muted">${c.providers.length ? c.providers.map((p) => TITLES[p]).join(", ") : "all providers"}</div>
        ${c.expires_at && !c.expires_at.startsWith("0001") ? `<div class="muted">until ${esc(c.expires_at.slice(0, 10))}</div>` : ""}</td>
      <td><label class="switch"><input type="checkbox" ${c.disabled ? "" : "checked"} data-change="client-enable" data-id="${c.id}"><span></span></label></td>
      <td><div class="actions">
        <button class="ghost sm" title="Edit limits" data-act="edit-client" data-id="${c.id}">${icon("edit")}</button>
        <button class="ghost sm" title="Issue a new key" data-act="rotate-client" data-id="${c.id}">${icon("refresh")}</button>
        <button class="ghost sm danger" title="Delete" data-act="del-client" data-id="${c.id}">${icon("trash")}</button></div></td></tr>`).join("")}</tbody></table>`
    : `<div class="empty"><b>No client keys</b>${open ? "Local programs can connect without one." : "Create a key for each person or agent that should use this server."}</div>`}</div>`;
}

function clientBody(c) {
  const v = c || { name: "", note: "", rpm_limit: 60, daily_limit: 1000, monthly_limit: 0, providers: [], allow_mcp: true, allow_proxy: true, expires_at: "" };
  const exp = v.expires_at && !v.expires_at.startsWith("0001") ? v.expires_at.slice(0, 10) : "";
  return `<div class="grid g2">
      <label class="field">Name <span class="hint">A person or agent, e.g. alice, research-bot</span><input id="cf-name" value="${esc(v.name)}"></label>
      <label class="field">Note <span class="hint">Optional, only you see it</span><input id="cf-note" value="${esc(v.note)}"></label>
    </div>
    <h3 style="margin:16px 0 6px">Rate limit and quotas <span class="hint small muted" style="font-weight:400">0 = no limit</span></h3>
    <div class="grid g3">
      <label class="field">Requests per minute<input id="cf-rpm" type="number" min="0" value="${v.rpm_limit}"></label>
      <label class="field">Requests per day<input id="cf-day" type="number" min="0" value="${v.daily_limit}"></label>
      <label class="field">Requests per month<input id="cf-mon" type="number" min="0" value="${v.monthly_limit}"></label>
    </div>
    <h3 style="margin:16px 0 6px">What this key may use</h3>
    <div class="row" style="gap:18px;margin-bottom:10px">
      <label class="check"><input type="checkbox" id="cf-mcp" ${v.allow_mcp ? "checked" : ""}> MCP, search API and agent skill</label>
      <label class="check"><input type="checkbox" id="cf-proxy" ${v.allow_proxy ? "checked" : ""}> Provider-compatible APIs</label>
    </div>
    <label class="field">Providers <span class="hint">None selected = all providers</span>
      <div class="chips" id="cf-provs">${PROVIDERS.map((p) => `<span class="chip ${v.providers.includes(p) ? "on" : ""}" data-n="${p}">${TITLES[p]}</span>`).join("")}</div></label>
    <label class="field" style="margin-top:12px;max-width:240px">Expires <span class="hint">Optional; the key stops working after this day</span><input id="cf-exp" type="date" value="${exp}"></label>`;
}

function readClientForm(ov, c) {
  return {
    name: $("#cf-name", ov).value.trim(), note: $("#cf-note", ov).value,
    rpm_limit: +$("#cf-rpm", ov).value || 0, daily_limit: +$("#cf-day", ov).value || 0, monthly_limit: +$("#cf-mon", ov).value || 0,
    allow_mcp: $("#cf-mcp", ov).checked, allow_proxy: $("#cf-proxy", ov).checked,
    providers: $$("#cf-provs .chip.on", ov).map((x) => x.dataset.n), expires: $("#cf-exp", ov).value,
    disabled: c ? c.disabled : false,
  };
}

function clientModal(c) {
  modal({
    title: c ? `Edit ${c.name}` : "New client key", wide: true,
    body: clientBody(c),
    foot: `<button data-act="close-modal">Cancel</button><button class="primary" id="cf-go">${c ? "Save" : "Create key"}</button>`,
    onMount: (ov) => {
      $$("#cf-provs .chip", ov).forEach((ch) => (ch.onclick = () => ch.classList.toggle("on")));
      $("#cf-go", ov).onclick = async () => {
        try {
          const body = readClientForm(ov, c);
          if (c) { await api("PATCH", `/api/clients/${c.id}`, body); closeModal(); toast("Saved", "ok"); }
          else { const r = await api("POST", "/api/clients", body); showToken(body.name, r.token, "Key created"); }
          await loadClients(); await loadMe(); render();
        } catch (e) { toast(e.message, "err"); }
      };
    },
  });
}

function showToken(name, token, title) {
  const sn = snippets(token);
  modal({ title: `${title}: ${name}`, wide: true,
    body: `<div class="notice warn small">Copy this key now and send it to ${esc(name)} privately. It will not be shown again.</div>
      <div class="copybox"><code>${esc(token)}</code><button data-act="copy" data-text="${esc(token)}">${icon("copy")} Copy</button></div>
      <p class="small muted">They can sign in at <code>${esc(ORIGIN())}/portal</code> with this key to see their usage and setup instructions.</p>
      ${["claude", "skill", "json", "curl"].map((k) => `<div><h3>${esc(sn[k].label)}</h3><div class="copybox"><pre class="mono">${esc(sn[k].text)}</pre><button data-act="copy" data-text="${esc(sn[k].text)}">${icon("copy")}</button></div></div>`).join("")}`,
    foot: `<button class="primary" data-act="close-modal">Done</button>` });
}

// ---------- login ----------
function renderLogin() {
  return `<div class="login"><form class="card" data-form="login">
    <div class="brand" style="padding:0"><div class="logo">${icon("play").replace('stroke="currentColor"', 'stroke="white"')}</div><div>SearchHub<small>Admin console</small></div></div>
    <label class="field">Admin token <span class="hint">Printed when the server first starts. Run <code>searchhub admin-token</code> to see it again.</span><input type="password" id="lt" autocomplete="current-password" autofocus></label>
    <button class="primary" type="submit" style="justify-content:center">Sign in</button></form></div>`;
}

// ---------- data loading ----------
async function loadMe() { S.me = await api("GET", "/api/me"); }
async function loadOverview() { S.overview = await api("GET", "/api/overview"); S.settings = S.overview.settings; }
async function loadKeys() { S.keys = await api("GET", "/api/keys"); }
async function loadUsage() { S.usage = await api("GET", "/api/usage?days=14"); }
async function loadRequests(more) {
  const before = more && S.requests.length ? S.requests[S.requests.length - 1].id : 0;
  const rows = await api("GET", `/api/requests?limit=100&before=${before}&q=${encodeURIComponent(S.reqQuery)}`);
  S.requests = more ? S.requests.concat(rows) : rows;
}
async function loadClients() { S.clients = await api("GET", "/api/clients"); }

async function refresh() {
  const p = page();
  const jobs = [loadOverview()];
  if (p === "dashboard") jobs.push(loadUsage());
  if (p === "keys") jobs.push(loadKeys());
  if (p === "activity") jobs.push(loadRequests());
  if (p === "agents") jobs.push(loadClients(), loadMe());
  await Promise.all(jobs);
  if (p === "routing" && !S.dirty) S.draft = structuredClone(S.settings);
  render();
}

// ---------- render ----------
function render() {
  const root = $("#root");
  if (S.authed === false) { root.innerHTML = renderLogin(); return; }
  if (S.authed === null) { root.innerHTML = ""; return; }
  const p = page();
  const body = { dashboard: renderDashboard, keys: renderKeys, routing: renderRouting, playground: renderPlayground, activity: renderActivity, agents: renderAgents }[p] || renderDashboard;
  // Keep focus and caret in text inputs across re-renders.
  const ae = document.activeElement;
  const focusSel = ae && ae.dataset && (ae.dataset.input || ae.dataset.set || ae.id) ? (ae.dataset.input ? `[data-input="${ae.dataset.input}"]` : ae.dataset.set ? `[data-set="${ae.dataset.set}"]` : "#" + ae.id) : null;
  const caret = ae && "selectionStart" in ae ? ae.selectionStart : null;
  root.innerHTML = shell(body());
  if (focusSel) { const el = $(focusSel); if (el) { el.focus(); try { caret != null && el.setSelectionRange(caret, caret); } catch { /* ignore */ } } }
}

// ---------- events ----------
const actions = {
  "close-modal": closeModal,
  copy: (el) => copy(el.dataset.text),
  theme: () => { const t = document.documentElement.dataset.theme === "dark" ? "light" : "dark"; document.documentElement.dataset.theme = t; localStorage.setItem("theme", t); },
  logout: async () => { await api("POST", "/api/logout"); S.authed = false; render(); },
  "add-keys": (el) => addKeysModal(el.dataset.p),
  "goto-keys": (el) => { S.keyTab = el.dataset.p; location.hash = "#/keys"; },
  "key-tab": (el) => { S.keyTab = el.dataset.t; render(); },
  "test-key": async (el) => {
    el.innerHTML = '<span class="spin"></span>';
    try {
      const r = await api("POST", `/api/keys/${el.dataset.id}/test`);
      if (r.ok) toast(`Key works${r.note ? " — " + r.note : ""}${r.quota_limit ? ` (${Math.round(r.quota_used)}/${Math.round(r.quota_limit)} credits used)` : ""}`, "ok");
      else toast("Key test failed: " + r.error, "err");
    } catch (e) { toast(e.message, "err"); }
    await refresh();
  },
  "reset-key": async (el) => { await api("POST", `/api/keys/${el.dataset.id}/reset`); toast("Cooldown cleared", "ok"); await refresh(); },
  "edit-key": (el) => editKeyModal(S.keys.find((k) => k.id === +el.dataset.id)),
  "del-key": async (el) => {
    const k = S.keys.find((x) => x.id === +el.dataset.id);
    if (!(await confirmBox("Delete key?", `Delete ${esc(TITLES[k.provider])} key <code>${esc(k.masked)}</code>${k.label ? ` (${esc(k.label)})` : ""}? This cannot be undone.${k.source === "config" ? "<br><br>This key comes from the config file or environment and will be re-added on the next restart unless you remove it there." : ""}`, "Delete", true))) return;
    await api("DELETE", `/api/keys/${k.id}`); toast("Key deleted", "ok"); await refresh();
  },
  "test-provider": async (el) => {
    const p = el.dataset.p;
    el.disabled = true; el.innerHTML = '<span class="spin"></span> Testing…';
    try {
      const r = await api("POST", `/api/providers/${p}/test`);
      const bad = r.filter((x) => !x.ok).length;
      toast(`${TITLES[p]}: ${r.length - bad}/${r.length} keys work`, bad ? "err" : "ok");
    } catch (e) { toast(e.message, "err"); }
    await refresh();
  },
  "reset-provider": async (el) => { await api("POST", `/api/providers/${el.dataset.p}/reset`); toast("Cooldowns cleared", "ok"); await refresh(); },
  "refresh-quota": async (el) => { el.disabled = true; el.innerHTML = '<span class="spin"></span> Refreshing…'; await api("POST", "/api/quota/refresh"); toast("Credits refreshed", "ok"); await refresh(); },
  set: (el) => { set(S.draft, el.dataset.path, el.dataset.v); S.dirty = true; render(); },
  "order-move": (el) => { const l = get(S.draft, el.dataset.key); const i = +el.dataset.i, j = i + +el.dataset.d; [l[i], l[j]] = [l[j], l[i]]; S.dirty = true; render(); },
  "order-remove": (el) => { get(S.draft, el.dataset.key).splice(+el.dataset.i, 1); S.dirty = true; render(); },
  "order-add": (el) => { get(S.draft, el.dataset.key).push(el.dataset.n); S.dirty = true; render(); },
  discard: () => { S.draft = structuredClone(S.settings); S.dirty = false; render(); },
  "save-settings": async () => {
    try { S.settings = await api("PUT", "/api/settings", S.draft); S.draft = structuredClone(S.settings); S.dirty = false; toast("Routing saved", "ok"); await refresh(); }
    catch (e) { toast(e.message, "err"); }
  },
  "reset-settings": async () => {
    if (!(await confirmBox("Reset routing?", "Discard all routing changes made in this UI and go back to the config file defaults?", "Reset", true))) return;
    S.settings = await api("POST", "/api/settings/reset"); S.draft = structuredClone(S.settings); S.dirty = false; toast("Reset to defaults", "ok"); render();
  },
  "clear-cache": async () => { await api("POST", "/api/cache/clear"); toast("Cache cleared", "ok"); },
  "play-tab": (el) => { S.play.tab = el.dataset.t; render(); },
  "play-chip": (el) => { const l = S.play.providers; const n = el.dataset.n; const i = l.indexOf(n); i >= 0 ? l.splice(i, 1) : l.push(n); render(); },
  "agent-view": (el) => { S.play.agentView = el.dataset.v === "1"; render(); },
  "toggle-req": (el) => { const id = +el.dataset.id; S.expanded.has(id) ? S.expanded.delete(id) : S.expanded.add(id); render(); },
  "reload-req": async () => { await loadRequests(); render(); },
  "more-req": async () => { await loadRequests(true); render(); },
  "new-client": () => clientModal(null),
  "edit-client": (el) => clientModal(S.clients.find((x) => x.id === +el.dataset.id)),
  "rotate-client": async (el) => {
    const c = S.clients.find((x) => x.id === +el.dataset.id);
    if (!(await confirmBox("Issue a new key?", `The current key for <b>${esc(c.name)}</b> stops working immediately. Limits and usage history are kept.`, "Issue new key", true))) return;
    const r = await api("POST", `/api/clients/${c.id}/rotate`);
    await loadClients(); render(); showToken(c.name, r.token, "New key");
  },
  snippet: (el) => { S.snippet = el.dataset.k; render(); },
  "del-client": async (el) => {
    const c = S.clients.find((x) => x.id === +el.dataset.id);
    if (!(await confirmBox("Delete client?", `Delete <b>${esc(c.name)}</b>? Their key stops working immediately. This cannot be undone; to pause access, switch the key off instead.`, "Delete", true))) return;
    await api("DELETE", `/api/clients/${c.id}`); await loadClients(); await loadMe(); render();
  },
};

document.addEventListener("click", (e) => {
  const el = e.target.closest("[data-act]");
  if (!el || el.tagName === "INPUT") return;
  const fn = actions[el.dataset.act];
  if (fn) { e.preventDefault(); Promise.resolve(fn(el)).catch((err) => toast(err.message, "err")); }
});

document.addEventListener("change", async (e) => {
  const el = e.target;
  try {
    if (el.dataset.change === "key-enable") {
      const k = S.keys.find((x) => x.id === +el.dataset.id);
      await api("PATCH", `/api/keys/${k.id}`, { label: k.label, enabled: el.checked, daily_limit: k.key_daily_limit, monthly_limit: k.key_monthly_limit });
      toast(el.checked ? "Key enabled" : "Key disabled", "ok"); await refresh();
    } else if (el.dataset.change === "key-status") { S.keyStatus = el.value; render(); }
    else if (el.dataset.change === "client-enable") {
      const c = S.clients.find((x) => x.id === +el.dataset.id);
      await api("PATCH", `/api/clients/${c.id}`, { name: c.name, note: c.note, rpm_limit: c.rpm_limit, daily_limit: c.daily_limit, monthly_limit: c.monthly_limit,
        providers: c.providers, allow_mcp: c.allow_mcp, allow_proxy: c.allow_proxy, expires: c.expires_at && !c.expires_at.startsWith("0001") ? c.expires_at.slice(0, 10) : "", disabled: !el.checked });
      toast(el.checked ? "Key enabled" : "Key disabled", "ok"); await loadClients(); render();
    }
    else if (el.dataset.set) {
      let v = el.value;
      if (el.dataset.type === "num") v = el.value === "" ? 0 : +el.value;
      if (el.dataset.type === "bool") v = el.checked;
      if (el.dataset.type === "notbool") v = !el.checked;
      set(S.draft, el.dataset.set, v); S.dirty = true; render();
    } else if (el.dataset.play) {
      S.play[el.dataset.play] = el.type === "checkbox" ? el.checked : el.type === "number" ? +el.value : el.value;
    }
  } catch (err) { toast(err.message, "err"); }
});

let filterTimer;
document.addEventListener("input", (e) => {
  const el = e.target;
  if (el.dataset.input === "key-filter") { S.keyFilter = el.value; render(); }
  if (el.dataset.input === "req-q") { S.reqQuery = el.value; clearTimeout(filterTimer); filterTimer = setTimeout(async () => { await loadRequests(); render(); }, 300); }
  if (el.id === "pq") S.play.query = el.value;
  if (el.id === "pu") S.play.urls = el.value;
  if (el.id === "pf") S.play.focus = el.value;
  if (el.id === "pm") S.play.max_chars = +el.value;
});

document.addEventListener("submit", async (e) => {
  e.preventDefault();
  const f = e.target.dataset.form;
  if (f === "login") {
    try { await api("POST", "/api/login", { token: $("#lt").value }); S.authed = true; await loadMe(); await refresh(); }
    catch (err) { toast(err.message, "err"); }
  } else if (f === "play-search") {
    const P = S.play;
    P.query = $("#pq").value.trim();
    if (!P.query) return;
    P.busy = true; render();
    try {
      P.out = await api("POST", "/api/playground/search", { query: P.query, strategy: P.strategy, providers: P.providers, depth: P.depth, topic: P.topic, time_range: P.time_range, max_results: P.max_results, include_answer: P.include_answer, no_cache: P.no_cache });
    } catch (err) { P.out = { error: err.message, outcome: null }; }
    P.busy = false; render(); loadOverview().catch(() => {});
  } else if (f === "play-extract") {
    const P = S.play;
    const urls = $("#pu").value.split(/\s+/).filter(Boolean);
    if (!urls.length) return;
    P.busy = true; render();
    try {
      P.ext = await api("POST", "/api/playground/extract", { urls, query: $("#pf").value, max_chars: +$("#pm").value || 4000, providers: P.providers.filter((p) => p !== "brave"), no_cache: true });
    } catch (err) { P.ext = { error: err.message }; }
    P.busy = false; render();
  }
});

// chart tooltip
document.addEventListener("mousemove", (e) => {
  const g = e.target.closest && e.target.closest("[data-tip]");
  let tip = $("#tip");
  if (!g) { tip?.remove(); return; }
  if (!tip) { tip = document.createElement("div"); tip.id = "tip"; tip.className = "tooltip"; document.body.appendChild(tip); }
  tip.textContent = g.dataset.tip;
  tip.style.left = Math.min(e.clientX + 12, innerWidth - tip.offsetWidth - 8) + "px";
  tip.style.top = e.clientY + 14 + "px";
});

window.addEventListener("hashchange", () => { S.expanded.clear(); refresh().catch(() => {}); });

// auto-refresh live pages
setInterval(() => {
  if (!S.authed || document.hidden || $("#modal") || S.play.busy) return;
  const p = page();
  if (p === "dashboard" || p === "keys" || p === "agents") refresh().catch(() => {});
}, 10000);

// boot
(async function boot() {
  const t = localStorage.getItem("theme") || (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light");
  document.documentElement.dataset.theme = t;
  try { await loadMe(); S.authed = true; await refresh(); }
  catch { S.authed = false; render(); }
})();
