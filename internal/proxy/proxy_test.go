package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/joejoe168168/multi-search-mcp/internal/access"
	"github.com/joejoe168168/multi-search-mcp/internal/config"
	"github.com/joejoe168168/multi-search-mcp/internal/keypool"
	"github.com/joejoe168168/multi-search-mcp/internal/store"
)

type upstream struct {
	mu     sync.Mutex
	calls  map[string]int // provider key -> calls
	bodies []string
	jobs   map[string]string // job id -> key that created it
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if key == "" {
		key = r.Header.Get("x-api-key")
	}
	b, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.calls[key]++
	u.bodies = append(u.bodies, string(b)+" | auth="+r.Header.Get("Authorization")+r.Header.Get("x-api-key"))
	u.mu.Unlock()
	switch {
	case strings.HasSuffix(key, "rate"):
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(429)
		w.Write([]byte(`{"detail":{"error":"rate limit"}}`))
		return
	case strings.HasSuffix(key, "quota"):
		w.WriteHeader(432)
		w.Write([]byte(`{"detail":{"error":"plan usage limit"}}`))
		return
	case strings.HasSuffix(key, "bad"):
		w.WriteHeader(400)
		w.Write([]byte(`{"error":"query is required"}`))
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/v2/crawl" {
		u.mu.Lock()
		u.jobs["job-12345678"] = key
		u.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"success": true, "id": "job-12345678"})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/v2/crawl/") {
		u.mu.Lock()
		owner := u.jobs["job-12345678"]
		u.mu.Unlock()
		if owner != key {
			w.WriteHeader(404)
			w.Write([]byte(`{"error":"job not found"}`))
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"status": "completed"})
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"results": []any{map[string]any{"url": "https://a"}}, "path": r.URL.Path, "query": r.URL.RawQuery})
}

type env struct {
	h   http.Handler
	up  *upstream
	st  *store.Store
	acc *access.Manager
}

func setup(t *testing.T, keys map[string][]string) *env {
	t.Helper()
	up := &upstream{calls: map[string]int{}, jobs: map[string]string{}}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := config.Defaults()
	for _, n := range []string{"tavily", "exa", "firecrawl"} {
		p := s.Providers[n]
		p.BaseURL = srv.URL
		p.KeyStrategy = "fill_first"
		if n == "firecrawl" {
			p.KeyStrategy = "round_robin"
		}
		s.Providers[n] = p
	}
	live := config.NewLive(s)
	pool, err := keypool.New(st, live)
	if err != nil {
		t.Fatal(err)
	}
	for prov, ks := range keys {
		if _, _, err := pool.Add(prov, ks, "", "test"); err != nil {
			t.Fatal(err)
		}
	}
	acc, err := access.New(st)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{Live: live, Pool: pool, Store: st, Access: acc, Open: func(*http.Request) bool { return false }}
	return &env{h: h, up: up, st: st, acc: acc}
}

func (e *env) client(t *testing.T, tok string, l store.ClientLimits) {
	t.Helper()
	if _, err := e.st.CreateClient("c-"+tok, tok, l); err != nil {
		t.Fatal(err)
	}
}

func (e *env) do(method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

var all = store.ClientLimits{AllowMCP: true, AllowProxy: true}

func TestAuthRequired(t *testing.T) {
	e := setup(t, map[string][]string{"tavily": {"tvly-good"}})
	if w := e.do("POST", "/tavily/search", `{"query":"x"}`, nil); w.Code != 401 {
		t.Fatalf("no key: got %d", w.Code)
	}
	if w := e.do("POST", "/tavily/search", `{"query":"x"}`, map[string]string{"Authorization": "Bearer nope"}); w.Code != 401 {
		t.Fatalf("wrong key: got %d", w.Code)
	}
	if e.up.calls["tvly-good"] != 0 {
		t.Fatal("upstream was called without a valid client key")
	}
}

func TestRotatesAndHidesClientKey(t *testing.T) {
	e := setup(t, map[string][]string{"tavily": {"tvly-1rate", "tvly-2quota", "tvly-3good"}})
	e.client(t, "shub_alice_secret", all)
	// Old Tavily SDKs put the key in the body.
	w := e.do("POST", "/tavily/search", `{"api_key":"shub_alice_secret","query":"x"}`, nil)
	if w.Code != 200 {
		t.Fatalf("got %d: %s", w.Code, w.Body)
	}
	if e.up.calls["tvly-1rate"] != 1 || e.up.calls["tvly-2quota"] != 1 || e.up.calls["tvly-3good"] != 1 {
		t.Fatalf("expected rotation through all three keys, got %v", e.up.calls)
	}
	for _, b := range e.up.bodies {
		if strings.Contains(b, "shub_alice") {
			t.Fatalf("client key leaked upstream: %s", b)
		}
	}
	// The benched keys are skipped next time.
	e.do("POST", "/tavily/search", `{"query":"y"}`, map[string]string{"Authorization": "Bearer shub_alice_secret"})
	if e.up.calls["tvly-1rate"] != 1 || e.up.calls["tvly-3good"] != 2 {
		t.Fatalf("benched keys were retried: %v", e.up.calls)
	}
	// encoding/json accepts the field in any case and after whitespace; none
	// of those spellings may reach the provider either.
	for _, body := range []string{` {"api_key":"shub_alice_secret","query":"z"}`, `{"API_KEY":"shub_alice_secret","query":"z"}`} {
		if w := e.do("POST", "/tavily/search", body, nil); w.Code != 200 {
			t.Fatalf("%s: got %d: %s", body, w.Code, w.Body)
		}
		if w := e.do("POST", "/tavily/search", body, map[string]string{"Authorization": "Bearer shub_alice_secret"}); w.Code != 200 {
			t.Fatalf("%s with header: got %d: %s", body, w.Code, w.Body)
		}
	}
	for _, b := range e.up.bodies {
		if strings.Contains(b, "shub_alice") {
			t.Fatalf("client key leaked upstream: %s", b)
		}
	}
}

func TestBadRequestIsPassedThroughWithoutRotation(t *testing.T) {
	e := setup(t, map[string][]string{"exa": {"exa-1bad", "exa-2good"}})
	e.client(t, "shub_bob_secret", all)
	w := e.do("POST", "/exa/search", `{}`, map[string]string{"x-api-key": "shub_bob_secret"})
	if w.Code != 400 || !strings.Contains(w.Body.String(), "query is required") {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	if e.up.calls["exa-2good"] != 0 {
		t.Fatal("a request error should not be retried with another key")
	}
}

func TestPathAndQueryForwarded(t *testing.T) {
	e := setup(t, map[string][]string{"exa": {"exa-good"}})
	e.client(t, "shub_q", all)
	w := e.do("GET", "/exa/websets/v0/items?limit=5", "", map[string]string{"x-api-key": "shub_q"})
	var m map[string]any
	json.Unmarshal(w.Body.Bytes(), &m)
	if m["path"] != "/websets/v0/items" || m["query"] != "limit=5" {
		t.Fatalf("got %v", m)
	}
}

func TestClientLimits(t *testing.T) {
	e := setup(t, map[string][]string{"tavily": {"tvly-good"}, "exa": {"exa-good"}})
	e.client(t, "shub_lim", store.ClientLimits{AllowProxy: true, RPM: 2, Providers: []string{"tavily"}})
	h := map[string]string{"Authorization": "Bearer shub_lim"}
	if w := e.do("POST", "/exa/search", `{"query":"x"}`, h); w.Code != 403 {
		t.Fatalf("provider not allowed: got %d", w.Code)
	}
	for i := 0; i < 2; i++ {
		if w := e.do("POST", "/tavily/search", `{"query":"x"}`, h); w.Code != 200 {
			t.Fatalf("call %d: got %d", i, w.Code)
		}
	}
	w := e.do("POST", "/tavily/search", `{"query":"x"}`, h)
	if w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("rate limit: got %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}

	e.client(t, "shub_daily", store.ClientLimits{AllowProxy: true, Daily: 1})
	h = map[string]string{"Authorization": "Bearer shub_daily"}
	e.do("POST", "/tavily/search", `{"query":"x"}`, h)
	if w := e.do("POST", "/tavily/search", `{"query":"x"}`, h); w.Code != 429 {
		t.Fatalf("daily limit: got %d", w.Code)
	}

	e.client(t, "shub_mcponly", store.ClientLimits{AllowMCP: true})
	if w := e.do("POST", "/tavily/search", `{"query":"x"}`, map[string]string{"Authorization": "Bearer shub_mcponly"}); w.Code != 403 {
		t.Fatalf("proxy not allowed: got %d", w.Code)
	}
}

func TestJobPolledWithCreatingKey(t *testing.T) {
	e := setup(t, map[string][]string{"firecrawl": {"fc-a", "fc-b", "fc-c"}})
	e.client(t, "shub_job", all)
	h := map[string]string{"Authorization": "Bearer shub_job"}
	if w := e.do("POST", "/firecrawl/v2/crawl", `{"url":"https://x"}`, h); w.Code != 200 {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	// Make another key the preferred one, as rotation would.
	for i := 0; i < 3; i++ {
		w := e.do("GET", "/firecrawl/v2/crawl/job-12345678", "", h)
		if w.Code != 200 {
			t.Fatalf("poll %d: %d %s", i, w.Code, w.Body)
		}
	}
	// Another client that learns the job ID cannot borrow the creator's key.
	e.client(t, "shub_other", all)
	calls := e.up.calls["fc-a"] + e.up.calls["fc-b"] + e.up.calls["fc-c"]
	if w := e.do("GET", "/firecrawl/v2/crawl/job-12345678", "", map[string]string{"Authorization": "Bearer shub_other"}); w.Code != 404 {
		t.Fatalf("other client's poll: got %d %s", w.Code, w.Body)
	}
	if e.up.calls["fc-a"]+e.up.calls["fc-b"]+e.up.calls["fc-c"] != calls {
		t.Fatal("other client's poll reached the provider")
	}
}
