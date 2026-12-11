// Package admin serves the admin web UI and its JSON API, and guards the MCP endpoint.
package admin

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joejoe168168/multi-search-mcp/internal/access"
	"github.com/joejoe168168/multi-search-mcp/internal/config"
	"github.com/joejoe168168/multi-search-mcp/internal/mcpserver"
	"github.com/joejoe168168/multi-search-mcp/internal/providers"
	"github.com/joejoe168168/multi-search-mcp/internal/proxy"
	"github.com/joejoe168168/multi-search-mcp/internal/search"
	"github.com/joejoe168168/multi-search-mcp/internal/store"
)

type Server struct {
	Eng        *search.Engine
	Access     *access.Manager
	Store      *store.Store
	Cfg        *config.Config
	AdminToken string
	Version    string
	UI         fs.FS
	Skill      fs.FS // agent skill templates, served at /skill/
	secret     []byte
	started    time.Time
	logins     throttle
}

// RandomToken returns a URL-safe random string.
func RandomToken(prefix string, n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// EnsureAdminToken returns the admin token from config or the database,
// generating one on first run. created is true if it was just generated.
func EnsureAdminToken(cfg *config.Config, st *store.Store) (tok string, created bool, err error) {
	if cfg.AdminToken != "" {
		return cfg.AdminToken, false, nil
	}
	v, ok, err := st.GetSetting("admin_token")
	if err != nil {
		return "", false, err
	}
	if ok && v != "" {
		return v, false, nil
	}
	tok = RandomToken("", 18)
	return tok, true, st.SetSetting("admin_token", tok)
}

// LoadSettings applies settings saved from the UI over the file defaults.
func LoadSettings(cfg *config.Config, st *store.Store) (config.Settings, error) {
	s := cfg.Settings
	v, ok, err := st.GetSetting("runtime_settings")
	if err != nil || !ok {
		return s, err
	}
	var saved config.Settings
	if err := json.Unmarshal([]byte(v), &saved); err != nil {
		slog.Warn("ignoring unreadable saved settings", "err", err)
		return s, nil
	}
	saved.Normalize()
	return saved, nil
}

// Handler builds the whole HTTP handler: MCP at /mcp, API at /api, UI at /.
func (s *Server) Handler(mcpHandler http.Handler) (http.Handler, error) {
	s.started = time.Now()
	sec, ok, err := s.Store.GetSetting("session_secret")
	if err != nil {
		return nil, err
	}
	if !ok {
		sec = RandomToken("", 32)
		if err := s.Store.SetSetting("session_secret", sec); err != nil {
			return nil, err
		}
	}
	s.secret = []byte(sec)

	mux := http.NewServeMux()
	if mcpHandler != nil {
		mux.Handle("/mcp", s.mcpAuth(mcpHandler))
		mux.Handle("/mcp/", s.mcpAuth(mcpHandler))
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	px := &proxy.Handler{Live: s.Eng.Live, Pool: s.Eng.Pool, Store: s.Store, Access: s.Access, Open: s.open}
	mux.HandleFunc("POST /v1/search", s.restSearch)
	mux.HandleFunc("GET /v1/search", s.restSearch)
	mux.HandleFunc("POST /v1/extract", s.restExtract)
	mux.HandleFunc("GET /v1/extract", s.restExtract)
	mux.HandleFunc("GET /v1/status", s.restStatus)
	if s.Skill != nil {
		mux.HandleFunc("GET /skill/{file}", s.skillFile)
	}
	for name := range proxy.Upstreams {
		mux.Handle("/"+name+"/", px)
	}

	api := http.NewServeMux()
	api.HandleFunc("POST /api/login", s.login)
	api.HandleFunc("POST /api/logout", s.logout)
	api.HandleFunc("GET /api/me", s.authed(s.me))
	api.HandleFunc("GET /api/overview", s.authed(s.overview))
	api.HandleFunc("GET /api/keys", s.authed(s.listKeys))
	api.HandleFunc("POST /api/keys", s.authed(s.addKeys))
	api.HandleFunc("PATCH /api/keys/{id}", s.authed(s.updateKey))
	api.HandleFunc("DELETE /api/keys/{id}", s.authed(s.deleteKey))
	api.HandleFunc("POST /api/keys/{id}/test", s.authed(s.testKey))
	api.HandleFunc("POST /api/keys/{id}/reset", s.authed(s.resetKey))
	api.HandleFunc("POST /api/providers/{name}/reset", s.authed(s.resetProvider))
	api.HandleFunc("POST /api/providers/{name}/test", s.authed(s.testProvider))
	api.HandleFunc("POST /api/quota/refresh", s.authed(s.refreshQuota))
	api.HandleFunc("GET /api/settings", s.authed(s.getSettings))
	api.HandleFunc("PUT /api/settings", s.authed(s.putSettings))
	api.HandleFunc("POST /api/settings/reset", s.authed(s.resetSettings))
	api.HandleFunc("GET /api/usage", s.authed(s.usage))
	api.HandleFunc("GET /api/requests", s.authed(s.requests))
	api.HandleFunc("POST /api/playground/search", s.authed(s.playSearch))
	api.HandleFunc("POST /api/playground/extract", s.authed(s.playExtract))
	api.HandleFunc("GET /api/clients", s.authed(s.listClients))
	api.HandleFunc("POST /api/clients", s.authed(s.addClient))
	api.HandleFunc("PATCH /api/clients/{id}", s.authed(s.updateClient))
	api.HandleFunc("DELETE /api/clients/{id}", s.authed(s.deleteClient))
	api.HandleFunc("POST /api/clients/{id}/rotate", s.authed(s.rotateClient))
	api.HandleFunc("POST /api/portal/login", s.portalLogin)
	api.HandleFunc("POST /api/portal/logout", s.portalLogout)
	api.HandleFunc("GET /api/portal/me", s.portalMe)
	api.HandleFunc("POST /api/portal/rotate", s.portalRotate)
	api.HandleFunc("POST /api/cache/clear", s.authed(func(w http.ResponseWriter, r *http.Request) {
		s.Eng.ClearCache()
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.Handle("/api/", secHeaders(api))
	if s.UI != nil {
		mux.Handle("/", secHeaders(uiHandler(s.UI)))
	}
	// Check the Host header before any route, so every surface (the provider
	// proxy included) has the same DNS-rebinding protection.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.allowedHost(r) {
			http.Error(w, fmt.Sprintf("Forbidden: invalid Host header %q (set public_url)", r.Host), http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func uiHandler(ui fs.FS) http.Handler {
	files := http.FileServerFS(ui)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/portal" || r.URL.Path == "/portal/" {
			r.URL.Path = "/portal.html"
		}
		if r.URL.Path != "/" {
			if _, err := fs.Stat(ui, strings.TrimPrefix(r.URL.Path, "/")); err != nil {
				r.URL.Path = "/" // SPA fallback
			}
		}
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}

func secHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'")
		h.ServeHTTP(w, r)
	})
}

// ---------- MCP auth ----------

func bearer(r *http.Request) string {
	if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return strings.TrimSpace(r.Header.Get("X-API-Key"))
}

// forwarded reports whether the request came through a reverse proxy.
func forwarded(r *http.Request) bool {
	for _, h := range []string{"X-Forwarded-For", "X-Real-Ip", "Forwarded", "Cf-Connecting-Ip", "X-Forwarded-Proto"} {
		if r.Header.Get(h) != "" {
			return true
		}
	}
	return false
}

// open reports whether a request without a client key is allowed: only when
// no client keys exist (disabled ones count), the server listens on
// localhost, no public_url is set, and the request came straight from this
// machine rather than through a reverse proxy (or public_mcp is set, which
// is not recommended).
func (s *Server) open(r *http.Request) bool {
	if s.Cfg.PublicMCP {
		return true
	}
	if s.Cfg.PublicURL != "" || forwarded(r) || !config.IsLoopback(s.Cfg.Listen) || !loopbackPeer(r) {
		return false
	}
	n, err := s.Store.CountClients()
	return err == nil && n == 0
}

// loopbackPeer reports whether the direct peer is this machine.
func loopbackPeer(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// secure reports whether the browser reached us over HTTPS.
func (s *Server) secure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || strings.HasPrefix(s.Cfg.PublicURL, "https://")
}

// baseURL is the address clients use to reach this server.
func (s *Server) baseURL(r *http.Request) string {
	if s.Cfg.PublicURL != "" {
		return s.Cfg.PublicURL
	}
	scheme := "http"
	if s.secure(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// clientIP is the caller's address; behind a local reverse proxy it comes
// from the proxy's headers.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if loopbackPeer(r) {
		for _, h := range []string{"Cf-Connecting-Ip", "X-Real-Ip"} {
			if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
				return v
			}
		}
		if v := r.Header.Get("X-Forwarded-For"); v != "" {
			return strings.TrimSpace(strings.Split(v, ",")[0])
		}
	}
	return host
}

// throttle limits failed sign-in attempts per IP and overall.
type throttle struct {
	mu     sync.Mutex
	perIP  map[string][]time.Time
	global []time.Time
}

const (
	throttleWindow = 15 * time.Minute
	throttlePerIP  = 10
	throttleGlobal = 100
)

func recent(ts []time.Time, now time.Time) []time.Time {
	out := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < throttleWindow {
			out = append(out, t)
		}
	}
	return out
}

// blocked reports whether this IP must wait before trying again.
func (t *throttle) blocked(ip string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.perIP == nil {
		t.perIP = map[string][]time.Time{}
	}
	t.perIP[ip] = recent(t.perIP[ip], now)
	t.global = recent(t.global, now)
	return len(t.perIP[ip]) >= throttlePerIP || len(t.global) >= throttleGlobal
}

func (t *throttle) fail(ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.perIP == nil {
		t.perIP = map[string][]time.Time{}
	}
	t.perIP[ip] = append(t.perIP[ip], now)
	t.global = append(t.global, now)
	if len(t.perIP) > 10000 { // bound memory
		for k, v := range t.perIP {
			if len(recent(v, now)) == 0 {
				delete(t.perIP, k)
			}
		}
	}
}

// allowedHost guards against DNS rebinding: a request reaching a loopback
// listener must name localhost or the configured public host.
func (s *Server) allowedHost(r *http.Request) bool {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	if s.Cfg.PublicURL != "" {
		if u, err := url.Parse(s.Cfg.PublicURL); err == nil && strings.EqualFold(u.Hostname(), host) {
			return true
		}
	}
	// A non-loopback listener is reached by its own address; allow that.
	return !config.IsLoopback(s.Cfg.Listen)
}

func (s *Server) mcpAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(mcpserver.ClientHeader)
		r.Header.Del(mcpserver.ClientIDHeader)
		tok := bearer(r)
		if tok != "" {
			c, err := s.Access.Authenticate(tok)
			if err != nil {
				http.Error(w, "auth error", http.StatusInternalServerError)
				return
			}
			if c == nil {
				w.Header().Set("WWW-Authenticate", `Bearer realm="searchhub"`)
				access.WriteDenied(w, &access.Denied{Status: http.StatusUnauthorized, Reason: "invalid API key"})
				return
			}
			if err := access.Check(c, access.SurfaceMCP, ""); err != nil {
				access.WriteDenied(w, err)
				return
			}
			r.Header.Set(mcpserver.ClientHeader, c.Name)
			r.Header.Set(mcpserver.ClientIDHeader, strconv.FormatInt(c.ID, 10))
			next.ServeHTTP(w, r)
			return
		}
		if !s.open(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="searchhub"`)
			access.WriteDenied(w, &access.Denied{Status: http.StatusUnauthorized, Reason: "API key required: send Authorization: Bearer <your SearchHub key>"})
			return
		}
		r.Header.Set(mcpserver.ClientHeader, "anonymous")
		next.ServeHTTP(w, r)
	})
}

// Guard enforces per-client rate limits and quotas on each MCP tool call.
func (s *Server) Guard(h http.Header) ([]string, error) {
	id, _ := strconv.ParseInt(h.Get(mcpserver.ClientIDHeader), 10, 64)
	if id == 0 {
		return nil, nil
	}
	c, err := s.Access.Get(id)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, errors.New("API key was deleted")
	}
	if err := s.Access.Allow(c, access.SurfaceMCP, ""); err != nil {
		if d, ok := err.(*access.Denied); ok && d.RetryAfter > 0 {
			return nil, fmt.Errorf("%s; retry in %s", d.Reason, d.RetryAfter.Round(time.Second))
		}
		return nil, err
	}
	return c.Providers, nil
}

// ---------- admin session ----------

const cookieName = "searchhub_session"

func (s *Server) sign(exp int64) string {
	m := hmac.New(sha256.New, s.secret)
	fmt.Fprintf(m, "admin|%d", exp)
	return fmt.Sprintf("%d.%s", exp, hex.EncodeToString(m.Sum(nil)))
}

func (s *Server) validSession(r *http.Request) bool {
	if tok := bearer(r); tok != "" {
		ip := clientIP(r)
		if s.logins.blocked(ip) {
			return false
		}
		if subtle.ConstantTimeCompare([]byte(tok), []byte(s.AdminToken)) != 1 {
			s.logins.fail(ip)
			return false
		}
		return true
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	parts := strings.SplitN(c.Value, ".", 2)
	if len(parts) != 2 {
		return false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	return hmac.Equal([]byte(c.Value), []byte(s.sign(exp)))
}

func (s *Server) authed(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.validSession(r) {
			writeErr(w, http.StatusUnauthorized, "login required")
			return
		}
		// CSRF: state-changing requests must be JSON from our own page.
		if r.Method != http.MethodGet && r.Header.Get("X-Requested-With") != "searchhub" && bearer(r) == "" {
			writeErr(w, http.StatusForbidden, "missing X-Requested-With header")
			return
		}
		h(w, r)
	}
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	ip := clientIP(r)
	if s.logins.blocked(ip) {
		w.Header().Set("Retry-After", "900")
		writeErr(w, http.StatusTooManyRequests, "too many failed sign-ins; try again in 15 minutes")
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(in.Token)), []byte(s.AdminToken)) != 1 {
		s.logins.fail(ip)
		slog.Warn("failed admin sign-in", "ip", ip)
		time.Sleep(700 * time.Millisecond)
		writeErr(w, http.StatusUnauthorized, "wrong admin token")
		return
	}
	exp := time.Now().Add(14 * 24 * time.Hour).Unix()
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.sign(exp), Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: s.secure(r), Expires: time.Unix(exp, 0)})
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	writeJSON(w, map[string]bool{"ok": true})
}

// ---------- handlers ----------

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	n, _ := s.Store.CountClients()
	writeJSON(w, map[string]any{
		"version":        s.Version,
		"listen":         s.Cfg.Listen,
		"data_dir":       s.Cfg.DataDir,
		"loopback":       config.IsLoopback(s.Cfg.Listen),
		"public_mcp":     s.Cfg.PublicMCP,
		"clients":        n,
		"mcp_open":       s.open(r),
		"public_url":     s.Cfg.PublicURL,
		"base_url":       s.baseURL(r),
		"started_at":     s.started,
		"admin_from_env": s.Cfg.AdminToken != "",
	})
}

type providerOverview struct {
	providers.Info
	Settings   config.ProviderSettings `json:"settings"`
	Keys       int                     `json:"keys"`
	Usable     int                     `json:"usable"`
	ByStatus   map[string]int          `json:"by_status"`
	Today      usageSum                `json:"today"`
	Week       usageSum                `json:"week"`
	Breaker    map[string]int          `json:"breaker_secs"`
	InOrder    int                     `json:"search_rank"`
	ExtRank    int                     `json:"extract_rank"`
	QuotaUsed  float64                 `json:"quota_used"`
	QuotaLimit float64                 `json:"quota_limit"`
}

type usageSum struct {
	Calls     int     `json:"calls"`
	OK        int     `json:"ok"`
	Failed    int     `json:"failed"`
	Results   int     `json:"results"`
	Cost      float64 `json:"cost"`
	LatencyMS int64   `json:"avg_latency_ms"`
	latTotal  int64
}

func (u *usageSum) add(r store.UsageRow) {
	u.Calls += r.Calls
	u.OK += r.OK
	u.Failed += r.Failed
	u.Results += r.Results
	u.Cost += r.Cost
	u.latTotal += r.LatencyMS
	if u.Calls > 0 {
		u.LatencyMS = u.latTotal / int64(u.Calls)
	}
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	set := s.Eng.Live.Get()
	rows, err := s.Store.Usage(store.Day(time.Now().AddDate(0, 0, -6)))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	today := store.Day(time.Now())
	keys := s.Eng.Pool.Snapshot()
	var out []providerOverview
	for name, p := range s.Eng.Provs {
		po := providerOverview{Info: p.Info(), Settings: set.Providers[name], ByStatus: map[string]int{}, Breaker: map[string]int{},
			InOrder: indexOf(set.Search.Order, name), ExtRank: indexOf(set.Extract.Order, name)}
		for _, k := range keys {
			if k.Provider != name {
				continue
			}
			po.Keys++
			po.ByStatus[k.Status]++
			if k.Status == "active" {
				po.Usable++
			}
			if k.QuotaLimit != nil && k.QuotaUsed != nil && k.Enabled {
				po.QuotaUsed += *k.QuotaUsed
				po.QuotaLimit += *k.QuotaLimit
			}
		}
		for _, u := range rows {
			if u.Provider != name {
				continue
			}
			po.Week.add(u)
			if u.Day == today {
				po.Today.add(u)
			}
		}
		for _, op := range []string{"search", "extract"} {
			if open, d := s.Eng.Pool.BreakerOpen(name, op); open {
				po.Breaker[op] = int(d.Seconds())
			}
		}
		out = append(out, po)
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := out[i].InOrder, out[j].InOrder
		if ri < 0 {
			ri = 99
		}
		if rj < 0 {
			rj = 99
		}
		if ri != rj {
			return ri < rj
		}
		return out[i].Name < out[j].Name
	})
	reqs, _ := s.Store.Requests(8, 0, "")
	writeJSON(w, map[string]any{"providers": out, "recent": reqs, "settings": set})
}

func indexOf(xs []string, x string) int {
	for i, v := range xs {
		if v == x {
			return i
		}
	}
	return -1
}

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.Eng.Pool.Snapshot())
}

func (s *Server) addKeys(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider string `json:"provider"`
		Keys     string `json:"keys"`
		Label    string `json:"label"`
		Test     bool   `json:"test"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if _, ok := s.Eng.Provs[in.Provider]; !ok {
		writeErr(w, 400, "unknown provider")
		return
	}
	list := config.SplitKeys(in.Keys)
	if len(list) == 0 {
		writeErr(w, 400, "no keys given")
		return
	}
	before := map[int64]bool{}
	for _, k := range s.Eng.Pool.Snapshot() {
		before[k.ID] = true
	}
	added, dup, err := s.Eng.Pool.Add(in.Provider, list, strings.TrimSpace(in.Label), "ui")
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	type testRes struct {
		ID    int64  `json:"id"`
		OK    bool   `json:"ok"`
		Error string `json:"error,omitempty"`
	}
	var tests []testRes
	if in.Test {
		for _, k := range s.Eng.Pool.Snapshot() {
			if before[k.ID] || k.Provider != in.Provider {
				continue
			}
			_, err := s.Eng.CheckKey(r.Context(), k.ID)
			t := testRes{ID: k.ID, OK: err == nil}
			if err != nil {
				t.Error = err.Error()
			}
			tests = append(tests, t)
		}
	}
	writeJSON(w, map[string]any{"added": added, "duplicates": dup, "tests": tests})
}

func pathID(r *http.Request) (int64, error) {
	return strconv.ParseInt(r.PathValue("id"), 10, 64)
}

func (s *Server) updateKey(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}
	var in struct {
		Label        string `json:"label"`
		Enabled      bool   `json:"enabled"`
		DailyLimit   int    `json:"daily_limit"`
		MonthlyLimit int    `json:"monthly_limit"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := s.Eng.Pool.Update(id, strings.TrimSpace(in.Label), in.Enabled, max(in.DailyLimit, 0), max(in.MonthlyLimit, 0)); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) deleteKey(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}
	if err := s.Eng.Pool.Delete(id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) testKey(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}
	start := time.Now()
	q, err := s.Eng.CheckKey(r.Context(), id)
	res := map[string]any{"ok": err == nil, "latency_ms": time.Since(start).Milliseconds()}
	if err != nil {
		res["error"] = err.Error()
	} else if q != nil {
		res["note"] = q.Note
		res["quota_used"], res["quota_limit"] = q.Used, q.Limit
	}
	writeJSON(w, res)
}

func (s *Server) resetKey(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}
	if err := s.Eng.Pool.ResetCooldown(id); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) resetProvider(w http.ResponseWriter, r *http.Request) {
	if err := s.Eng.Pool.ResetProvider(r.PathValue("name")); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) testProvider(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	type res struct {
		ID    int64  `json:"id"`
		OK    bool   `json:"ok"`
		Error string `json:"error,omitempty"`
		Note  string `json:"note,omitempty"`
	}
	var out []res
	for _, k := range s.Eng.Pool.Snapshot() {
		if k.Provider != name || !k.Enabled {
			continue
		}
		q, err := s.Eng.CheckKey(r.Context(), k.ID)
		x := res{ID: k.ID, OK: err == nil}
		if err != nil {
			x.Error = err.Error()
		} else if q != nil {
			x.Note = q.Note
		}
		out = append(out, x)
	}
	writeJSON(w, out)
}

func (s *Server) refreshQuota(w http.ResponseWriter, r *http.Request) {
	s.Eng.RefreshQuotas(r.Context())
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.Eng.Live.Get())
}

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) {
	var in config.Settings
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	in.Normalize()
	for _, list := range [][]string{in.Search.Order, in.Extract.Order} {
		for _, n := range list {
			if _, ok := s.Eng.Provs[n]; !ok {
				writeErr(w, 400, "unknown provider in order: "+n)
				return
			}
		}
	}
	b, _ := json.Marshal(in)
	if err := s.Store.SetSetting("runtime_settings", string(b)); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.Eng.Live.Set(in)
	s.Eng.ClearCache()
	writeJSON(w, s.Eng.Live.Get())
}

func (s *Server) resetSettings(w http.ResponseWriter, r *http.Request) {
	_ = s.Store.DeleteSetting("runtime_settings")
	s.Eng.Live.Set(s.Cfg.Settings)
	writeJSON(w, s.Eng.Live.Get())
}

func (s *Server) usage(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 || days > 400 {
		days = 14
	}
	rows, err := s.Store.Usage(store.Day(time.Now().AddDate(0, 0, -(days - 1))))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if rows == nil {
		rows = []store.UsageRow{}
	}
	writeJSON(w, rows)
}

func (s *Server) requests(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	rows, err := s.Store.Requests(limit, before, q.Get("q"))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if rows == nil {
		rows = []store.Request{}
	}
	writeJSON(w, rows)
}

func (s *Server) playSearch(w http.ResponseWriter, r *http.Request) {
	var in mcpserver.SearchIn
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	p := search.SearchParams{Providers: in.Providers, Strategy: in.Strategy, Client: "admin-playground", NoCache: in.NoCache}
	p.Query, p.Objective, p.MaxResults, p.Depth, p.Topic = in.Query, in.Objective, in.MaxResults, in.Depth, in.Topic
	p.TimeRange, p.StartDate, p.EndDate = in.TimeRange, in.StartDate, in.EndDate
	p.IncludeDomains, p.ExcludeDomains, p.IncludeAnswer = in.IncludeDomains, in.ExcludeDomains, in.IncludeAnswer
	out, err := s.Eng.Search(r.Context(), p)
	res := map[string]any{"outcome": out}
	if err != nil {
		res["error"] = err.Error()
	}
	if out != nil {
		res["text"] = mcpserver.FormatSearch(out, err)
	}
	writeJSON(w, res)
}

func (s *Server) playExtract(w http.ResponseWriter, r *http.Request) {
	var in mcpserver.ExtractIn
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	out, err := s.Eng.Extract(r.Context(), search.ExtractParams{URLs: in.URLs, Query: in.Query, MaxChars: in.MaxChars,
		StartIndex: in.StartIndex, Depth: in.Depth, Providers: in.Providers, Client: "admin-playground", NoCache: in.NoCache})
	res := map[string]any{"outcome": out}
	if err != nil {
		res["error"] = err.Error()
	}
	if out != nil {
		res["text"] = mcpserver.FormatExtract(out)
	}
	writeJSON(w, res)
}

type clientView struct {
	store.Client
	Today int `json:"today"`
	Month int `json:"month"`
}

func (s *Server) listClients(w http.ResponseWriter, r *http.Request) {
	cs, err := s.Store.Clients()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	out := []clientView{}
	for _, c := range cs {
		d, m := s.Access.Usage(c.ID)
		out = append(out, clientView{Client: c, Today: d, Month: m})
	}
	writeJSON(w, out)
}

// clientIn is what the admin UI sends to create or edit a client.
type clientIn struct {
	Name       string   `json:"name"`
	Disabled   bool     `json:"disabled"`
	RPM        int      `json:"rpm_limit"`
	Daily      int      `json:"daily_limit"`
	Monthly    int      `json:"monthly_limit"`
	Providers  []string `json:"providers"`
	AllowMCP   *bool    `json:"allow_mcp"`
	AllowProxy *bool    `json:"allow_proxy"`
	Expires    string   `json:"expires"` // YYYY-MM-DD or ""
	Note       string   `json:"note"`
}

func (in clientIn) limits() (store.ClientLimits, error) {
	l := store.ClientLimits{RPM: max(in.RPM, 0), Daily: max(in.Daily, 0), Monthly: max(in.Monthly, 0),
		AllowMCP: in.AllowMCP == nil || *in.AllowMCP, AllowProxy: in.AllowProxy == nil || *in.AllowProxy,
		Note: strings.TrimSpace(in.Note)}
	for _, p := range in.Providers {
		p = strings.ToLower(strings.TrimSpace(p))
		if indexOf(config.ProviderNames, p) < 0 {
			return l, fmt.Errorf("unknown provider %q", p)
		}
		l.Providers = append(l.Providers, p)
	}
	if e := strings.TrimSpace(in.Expires); e != "" {
		t, err := time.ParseInLocation("2006-01-02", e, time.Local)
		if err != nil {
			return l, errors.New("expires must be YYYY-MM-DD")
		}
		l.ExpiresAt = t.Add(24*time.Hour - time.Second) // end of that day
	}
	if !l.AllowMCP && !l.AllowProxy {
		return l, errors.New("allow at least one of MCP or the provider-compatible API")
	}
	return l, nil
}

func (s *Server) addClient(w http.ResponseWriter, r *http.Request) {
	var in clientIn
	if err := readJSON(r, &in); err != nil || strings.TrimSpace(in.Name) == "" {
		writeErr(w, 400, "name required")
		return
	}
	l, err := in.limits()
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	tok := RandomToken("shub_", 24)
	id, err := s.Store.CreateClient(strings.TrimSpace(in.Name), tok, l)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"id": id, "token": tok})
}

func (s *Server) updateClient(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}
	var in clientIn
	if err := readJSON(r, &in); err != nil || strings.TrimSpace(in.Name) == "" {
		writeErr(w, 400, "name required")
		return
	}
	l, err := in.limits()
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := s.Store.UpdateClient(id, strings.TrimSpace(in.Name), in.Disabled, l); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.Access.Invalidate()
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) rotateClient(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}
	tok := RandomToken("shub_", 24)
	if err := s.Store.RotateClientToken(id, tok); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.Access.Invalidate()
	writeJSON(w, map[string]any{"token": tok})
}

func (s *Server) deleteClient(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, 400, "bad id")
		return
	}
	if err := s.Store.DeleteClient(id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.Access.Invalidate()
	writeJSON(w, map[string]bool{"ok": true})
}

// ---------- client portal (people sign in with their own SearchHub key) ----------

const portalCookie = "searchhub_client"

// signClient signs a portal session. Signing the key's hash ends every
// session of a client when its key is rotated.
func (s *Server) signClient(c *store.Client, exp int64) string {
	m := hmac.New(sha256.New, s.secret)
	fmt.Fprintf(m, "client|%d|%d|%s", c.ID, exp, c.TokenHash)
	return fmt.Sprintf("%d.%d.%s", c.ID, exp, hex.EncodeToString(m.Sum(nil)))
}

func (s *Server) setPortalCookie(w http.ResponseWriter, r *http.Request, c *store.Client) {
	exp := time.Now().Add(14 * 24 * time.Hour).Unix()
	http.SetCookie(w, &http.Cookie{Name: portalCookie, Value: s.signClient(c, exp), Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: s.secure(r), Expires: time.Unix(exp, 0)})
}

func (s *Server) portalClient(r *http.Request) *store.Client {
	ck, err := r.Cookie(portalCookie)
	if err != nil {
		return nil
	}
	parts := strings.SplitN(ck.Value, ".", 3)
	if len(parts) != 3 {
		return nil
	}
	id, err1 := strconv.ParseInt(parts[0], 10, 64)
	exp, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || time.Now().Unix() > exp {
		return nil
	}
	c, err := s.Store.ClientByID(id)
	if err != nil || c == nil || !hmac.Equal([]byte(ck.Value), []byte(s.signClient(c, exp))) {
		return nil
	}
	return c
}

func (s *Server) portalLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	ip := clientIP(r)
	if s.logins.blocked(ip) {
		w.Header().Set("Retry-After", "900")
		writeErr(w, http.StatusTooManyRequests, "too many failed sign-ins; try again in 15 minutes")
		return
	}
	c, err := s.Access.Authenticate(strings.TrimSpace(in.Token))
	if err != nil {
		writeErr(w, 500, "auth error")
		return
	}
	if c == nil {
		s.logins.fail(ip)
		time.Sleep(700 * time.Millisecond)
		writeErr(w, http.StatusUnauthorized, "unknown API key")
		return
	}
	s.setPortalCookie(w, r, c)
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) portalLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: portalCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) portalMe(w http.ResponseWriter, r *http.Request) {
	c := s.portalClient(r)
	if c == nil {
		writeErr(w, http.StatusUnauthorized, "sign in with your API key")
		return
	}
	d, m := s.Access.Usage(c.ID)
	daily, _ := s.Store.ClientDaily(c.ID, store.Day(time.Now().AddDate(0, 0, -29)))
	provs := c.Providers
	if len(provs) == 0 {
		set := s.Eng.Live.Get()
		for _, p := range config.ProviderNames {
			if !set.Providers[p].Disabled && (s.Eng.Pool.HasKeys(p) || p == "jina") {
				provs = append(provs, p)
			}
		}
	}
	writeJSON(w, map[string]any{"client": c, "today": d, "month": m, "daily": daily, "providers": provs,
		"version": s.Version})
}

func (s *Server) portalRotate(w http.ResponseWriter, r *http.Request) {
	c := s.portalClient(r)
	if c == nil {
		writeErr(w, http.StatusUnauthorized, "sign in with your API key")
		return
	}
	if r.Header.Get("X-Requested-With") != "searchhub" {
		writeErr(w, http.StatusForbidden, "missing X-Requested-With header")
		return
	}
	tok := RandomToken("shub_", 24)
	if err := s.Store.RotateClientToken(c.ID, tok); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.Access.Invalidate()
	// Rotation ended every session; keep this one signed in.
	c.TokenHash = store.HashToken(tok)
	s.setPortalCookie(w, r, c)
	writeJSON(w, map[string]any{"token": tok})
}

// ---------- REST search API (/v1) for agents without MCP ----------

// restClient authenticates a /v1 request and applies the static access rules.
// It writes the error response and returns ok=false when refused. A nil
// client with ok=true means anonymous local access.
func (s *Server) restClient(w http.ResponseWriter, r *http.Request) (c *store.Client, ok bool) {
	tok := bearer(r)
	if tok == "" {
		if !s.open(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="searchhub"`)
			access.WriteDenied(w, &access.Denied{Status: http.StatusUnauthorized, Reason: "API key required: send Authorization: Bearer <your SearchHub key>"})
			return nil, false
		}
		return nil, true
	}
	c, err := s.Access.Authenticate(tok)
	if err != nil {
		writeErr(w, 500, "auth error")
		return nil, false
	}
	if c == nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="searchhub"`)
		access.WriteDenied(w, &access.Denied{Status: http.StatusUnauthorized, Reason: "invalid API key"})
		return nil, false
	}
	if err := access.Check(c, access.SurfaceMCP, ""); err != nil {
		access.WriteDenied(w, err)
		return nil, false
	}
	return c, true
}

// restCount counts a validated request against the client's limits.
func (s *Server) restCount(w http.ResponseWriter, c *store.Client) (name string, allowed []string, ok bool) {
	if c == nil {
		return "anonymous", nil, true
	}
	if err := s.Access.Allow(c, access.SurfaceMCP, ""); err != nil {
		access.WriteDenied(w, err)
		return "", nil, false
	}
	return c.Name, c.Providers, true
}

func splitCSV(v string) []string {
	var out []string
	for _, x := range strings.Split(v, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func writeToolText(w http.ResponseWriter, text string, failed bool, format string) {
	if format == "json" {
		w.Header().Set("Content-Type", "application/json")
	} else {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	}
	if failed {
		w.WriteHeader(http.StatusBadGateway)
	}
	w.Write([]byte(text))
	if !strings.HasSuffix(text, "\n") {
		w.Write([]byte("\n"))
	}
}

func (s *Server) restSearch(w http.ResponseWriter, r *http.Request) {
	c, ok := s.restClient(w, r)
	if !ok {
		return
	}
	var in mcpserver.SearchIn
	if r.Method == http.MethodGet {
		q := r.URL.Query()
		in.Query, in.Strategy, in.Depth, in.Topic = q.Get("q"), q.Get("strategy"), q.Get("depth"), q.Get("topic")
		in.TimeRange, in.StartDate, in.EndDate, in.Format = q.Get("time_range"), q.Get("start_date"), q.Get("end_date"), q.Get("format")
		in.Providers, in.IncludeDomains, in.ExcludeDomains = splitCSV(q.Get("providers")), splitCSV(q.Get("include_domains")), splitCSV(q.Get("exclude_domains"))
		in.MaxResults, _ = strconv.Atoi(q.Get("max_results"))
		in.IncludeAnswer, in.NoCache = q.Get("include_answer") == "true", q.Get("no_cache") == "true"
		in.Objective = q.Get("objective")
	} else if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, "invalid JSON body: "+err.Error())
		return
	}
	if err := in.Validate(); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	name, allowed, ok := s.restCount(w, c)
	if !ok {
		return
	}
	text, failed := mcpserver.RunSearch(r.Context(), s.Eng, in, name, allowed)
	writeToolText(w, text, failed, in.Format)
}

func (s *Server) restExtract(w http.ResponseWriter, r *http.Request) {
	c, ok := s.restClient(w, r)
	if !ok {
		return
	}
	var in mcpserver.ExtractIn
	if r.Method == http.MethodGet {
		q := r.URL.Query()
		in.URLs = q["url"]
		in.Query, in.Depth, in.Format = q.Get("query"), q.Get("depth"), q.Get("format")
		in.MaxChars, _ = strconv.Atoi(q.Get("max_chars"))
		in.StartIndex, _ = strconv.Atoi(q.Get("start_index"))
		in.Providers, in.NoCache = splitCSV(q.Get("providers")), q.Get("no_cache") == "true"
	} else if err := readJSON(r, &in); err != nil {
		writeErr(w, 400, "invalid JSON body: "+err.Error())
		return
	}
	if err := in.Validate(); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	name, allowed, ok := s.restCount(w, c)
	if !ok {
		return
	}
	text, failed := mcpserver.RunExtract(r.Context(), s.Eng, in, name, allowed)
	writeToolText(w, text, failed, in.Format)
}

func (s *Server) restStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.restClient(w, r); !ok {
		return
	}
	writeToolText(w, mcpserver.FormatStatus(s.Eng), false, "")
}

// skillFile serves the agent skill with this server's address filled in.
func (s *Server) skillFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	b, err := fs.ReadFile(s.Skill, name)
	if err != nil || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	b = []byte(strings.ReplaceAll(string(b), "{{BASE_URL}}", s.baseURL(r)))
	switch {
	case strings.HasSuffix(name, ".md"):
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	case strings.HasSuffix(name, ".sh"), strings.HasSuffix(name, ".py"):
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(b)
}

// ---------- json helpers ----------

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		return errors.New("invalid JSON body: " + err.Error())
	}
	return nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
