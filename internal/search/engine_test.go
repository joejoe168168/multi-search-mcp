package search

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joejoe168168/multi-search-mcp/internal/apierr"
	"github.com/joejoe168168/multi-search-mcp/internal/config"
	"github.com/joejoe168168/multi-search-mcp/internal/keypool"
	"github.com/joejoe168168/multi-search-mcp/internal/providers"
	"github.com/joejoe168168/multi-search-mcp/internal/store"
)

// fake serves Tavily- and Exa-shaped responses; behaviour depends on the key.
type fake struct {
	mu    sync.Mutex
	calls map[string]int // key -> calls
}

func (f *fake) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if key == "" {
			key = r.Header.Get("x-api-key")
		}
		f.mu.Lock()
		f.calls[key]++
		f.mu.Unlock()
		switch {
		case strings.HasSuffix(key, "rate"):
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(429)
			w.Write([]byte(`{"detail":{"error":"rate limit exceeded"}}`))
			return
		case strings.HasSuffix(key, "quota"):
			w.WriteHeader(432)
			w.Write([]byte(`{"detail":{"error":"This request exceeds your plan's set usage limit. tvly-secretvalue123"}}`))
			return
		case strings.HasSuffix(key, "nocredit"):
			w.WriteHeader(402)
			w.Write([]byte(`{"error":"You have run out of credits","tag":"NO_MORE_CREDITS"}`))
			return
		case strings.HasSuffix(key, "bad"):
			w.WriteHeader(401)
			w.Write([]byte(`{"detail":{"error":"Unauthorized: missing or invalid API key."}}`))
			return
		case strings.HasSuffix(key, "boom"):
			w.WriteHeader(503)
			w.Write([]byte(`oops`))
			return
		case strings.HasSuffix(key, "empty"):
			if strings.HasSuffix(r.URL.Path, "/search") && strings.Contains(r.Host, "") {
				json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
				return
			}
		}
		if r.URL.Path == "/extract" { // Tavily extract: content for the first URL only
			var in struct {
				URLs []string `json:"urls"`
			}
			json.NewDecoder(r.Body).Decode(&in)
			json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{
				{"url": in.URLs[0], "raw_content": strings.Repeat("first page ", 30)},
			}})
			return
		}
		if r.URL.Path == "/search" && strings.HasPrefix(key, "exa") {
			json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{
				{"title": "Shared page", "url": "https://www.example.com/shared/?utm_source=x", "highlights": []string{"exa says"}},
				{"title": "Exa only", "url": "https://exa.example/only"},
			}, "costDollars": map[string]any{"total": 0.005}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{
			{"title": "Shared page", "url": "https://example.com/shared", "content": "tavily says"},
			{"title": "Tavily only", "url": "https://tavily.example/only", "content": "x"},
		}, "usage": map[string]any{"credits": 1}})
	})
}

func setup(t *testing.T, keys map[string][]string, mut func(*config.Settings)) (*Engine, *fake) {
	t.Helper()
	f := &fake{calls: map[string]int{}}
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := config.Defaults()
	s.Search.CacheTTL = 0
	for _, n := range []string{"tavily", "exa"} {
		p := s.Providers[n]
		p.BaseURL = srv.URL
		s.Providers[n] = p
	}
	s.Search.Order = []string{"tavily", "exa"}
	if mut != nil {
		mut(&s)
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
	return New(live, pool, providers.Registry(live), st), f
}

func statusOf(e *Engine, provider, suffix string) keypool.KeyView {
	for _, k := range e.Pool.Snapshot() {
		_, secret, _ := e.Pool.Secret(k.ID)
		if k.Provider == provider && strings.HasSuffix(secret, suffix) {
			return k
		}
	}
	return keypool.KeyView{}
}

func TestRotatesPastBadKeys(t *testing.T) {
	e, f := setup(t, map[string][]string{"tavily": {"t1-rate", "t2-quota", "t3-bad", "t4-good"}}, nil)
	out, err := e.Search(context.Background(), SearchParams{SearchRequest: providers.SearchRequest{Query: "q"}})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(out.Results) != 2 {
		t.Fatalf("want 2 results, got %d", len(out.Results))
	}
	if got := statusOf(e, "tavily", "rate").Status; got != keypool.StatusRate {
		t.Errorf("rate key status = %s", got)
	}
	if cd := statusOf(e, "tavily", "rate").CooldownSecs; cd < 100 {
		t.Errorf("Retry-After not honoured: cooldown %ds", cd)
	}
	if got := statusOf(e, "tavily", "quota").Status; got != keypool.StatusExhausted {
		t.Errorf("432 key status = %s, want exhausted", got)
	}
	if got := statusOf(e, "tavily", "bad").Status; got != keypool.StatusInvalid {
		t.Errorf("401 key status = %s", got)
	}
	// The secret in the upstream error body must be redacted.
	if r := statusOf(e, "tavily", "quota").Reason; strings.Contains(r, "secretvalue") {
		t.Errorf("key leaked in reason: %q", r)
	}
	// Second search goes straight to the good key.
	before := f.calls["t1-rate"] + f.calls["t2-quota"] + f.calls["t3-bad"]
	if _, err := e.Search(context.Background(), SearchParams{SearchRequest: providers.SearchRequest{Query: "q2"}}); err != nil {
		t.Fatal(err)
	}
	after := f.calls["t1-rate"] + f.calls["t2-quota"] + f.calls["t3-bad"]
	if after != before {
		t.Errorf("benched keys were called again (%d -> %d)", before, after)
	}
}

func TestFallsBackToNextProvider(t *testing.T) {
	e, _ := setup(t, map[string][]string{"tavily": {"t-quota"}, "exa": {"exa-good"}}, nil)
	out, err := e.Search(context.Background(), SearchParams{SearchRequest: providers.SearchRequest{Query: "q"}})
	if err != nil {
		t.Fatal(err)
	}
	if u := out.UsedProviders(); len(u) != 1 || u[0] != "exa" {
		t.Fatalf("used %v, want [exa]", u)
	}
	// Exa 402 NO_MORE_CREDITS is classified as quota.
	e2, _ := setup(t, map[string][]string{"exa": {"exa-nocredit"}}, func(s *config.Settings) { s.Search.Order = []string{"exa"} })
	_, err = e2.Search(context.Background(), SearchParams{SearchRequest: providers.SearchRequest{Query: "q"}})
	if err == nil {
		t.Fatal("expected error")
	}
	if got := statusOf(e2, "exa", "nocredit").Status; got != keypool.StatusExhausted {
		t.Errorf("exa 402 status = %s", got)
	}
}

func TestTransientRetriesOnceThenMovesOn(t *testing.T) {
	e, f := setup(t, map[string][]string{"tavily": {"a-boom", "b-boom", "c-boom"}, "exa": {"exa-good"}}, nil)
	out, err := e.Search(context.Background(), SearchParams{SearchRequest: providers.SearchRequest{Query: "q"}})
	if err != nil {
		t.Fatal(err)
	}
	total := f.calls["a-boom"] + f.calls["b-boom"] + f.calls["c-boom"]
	if total != 2 {
		t.Errorf("transient: %d tavily calls, want 2 (one retry)", total)
	}
	if out.UsedProviders()[0] != "exa" {
		t.Errorf("did not fall back to exa")
	}
	// Transient errors never bench keys.
	if got := statusOf(e, "tavily", "a-boom").Status; got != keypool.StatusActive {
		t.Errorf("transient error benched a key: %s", got)
	}
	// Third transient failure in a row opens the breaker.
	e.Search(context.Background(), SearchParams{SearchRequest: providers.SearchRequest{Query: "q2"}})
	if open, _ := e.Pool.BreakerOpen("tavily", "search"); !open {
		t.Errorf("breaker should be open after repeated transient failures")
	}
}

func TestFanoutMerges(t *testing.T) {
	e, _ := setup(t, map[string][]string{"tavily": {"t-good"}, "exa": {"exa-good"}}, nil)
	out, err := e.Search(context.Background(), SearchParams{SearchRequest: providers.SearchRequest{Query: "q"}, Strategy: "fanout"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 3 {
		t.Fatalf("want 3 merged results, got %d: %+v", len(out.Results), out.Results)
	}
	top := out.Results[0]
	if top.Title != "Shared page" || len(top.Providers) != 2 {
		t.Errorf("consensus result should rank first with 2 providers, got %+v", top)
	}
}

func TestDailyCapAndStrategies(t *testing.T) {
	e, f := setup(t, map[string][]string{"tavily": {"k1-good", "k2-good"}}, func(s *config.Settings) {
		p := s.Providers["tavily"]
		p.DailyLimit = 1
		s.Providers["tavily"] = p
		s.Search.Order = []string{"tavily"}
	})
	for i := 0; i < 2; i++ {
		if _, err := e.Search(context.Background(), SearchParams{SearchRequest: providers.SearchRequest{Query: "q"}}); err != nil {
			t.Fatal(err)
		}
	}
	if f.calls["k1-good"] != 1 || f.calls["k2-good"] != 1 {
		t.Errorf("round robin with cap 1: calls %v", f.calls)
	}
	_, err := e.Search(context.Background(), SearchParams{SearchRequest: providers.SearchRequest{Query: "q"}})
	if err == nil || !strings.Contains(err.Error(), "no search provider") && !strings.Contains(err.Error(), "failed") {
		t.Errorf("expected failure once caps are reached, got %v", err)
	}
}

func TestStatePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(dir)
	live := config.NewLive(config.Defaults())
	pool, _ := keypool.New(st, live)
	pool.Add("tavily", []string{"x-key"}, "", "test")
	l, _ := pool.Acquire("tavily", nil, false)
	l.Done(keypool.Result{Op: "search", Sent: true, Err: &apierrQuota})
	st.Close()

	st2, _ := store.Open(dir)
	defer st2.Close()
	pool2, _ := keypool.New(st2, live)
	if _, err := pool2.Acquire("tavily", nil, false); err == nil {
		t.Fatal("exhausted key was handed out after restart")
	}
	v := pool2.Snapshot()[0]
	if v.Status != keypool.StatusExhausted || v.Today != 1 || v.CooldownUntil.Before(time.Now().Add(time.Hour)) {
		t.Errorf("state not persisted: %+v", v)
	}
}

var apierrQuota = apierr.Error{Provider: "tavily", Status: 432, Kind: apierr.Quota, Message: "plan limit"}

func TestReloadKeepsOpenLeases(t *testing.T) {
	e, _ := setup(t, map[string][]string{"tavily": {"tvly-good"}}, nil)
	l, err := e.Pool.Acquire("tavily", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Pool.Reload(); err != nil { // as adding or editing a key does
		t.Fatal(err)
	}
	l.Done(keypool.Result{Op: "search", Sent: true})
	if k := statusOf(e, "tavily", "good"); k.Inflight != 0 || k.Today != 1 {
		t.Fatalf("after completion: inflight=%d today=%d, want 0 and 1", k.Inflight, k.Today)
	}
}

func TestPartialBatchExtractKeepsPagesApart(t *testing.T) {
	e, _ := setup(t, map[string][]string{"tavily": {"tvly-good"}}, func(s *config.Settings) {
		s.Extract.Order = []string{"tavily"}
	})
	// IP addresses skip the dead-domain DNS check.
	out, err := e.Extract(context.Background(), ExtractParams{URLs: []string{"http://127.0.0.1/a", "http://127.0.0.2/b"}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Pages[0].Error != "" || !strings.Contains(out.Pages[0].Content, "first page") {
		t.Fatalf("first URL: %+v", out.Pages[0])
	}
	if out.Pages[1].Error == "" {
		t.Fatalf("second URL got the first URL's content: %q", out.Pages[1].Content)
	}
}

func TestCacheRespectsAllowedProviders(t *testing.T) {
	e, f := setup(t, map[string][]string{"tavily": {"tvly-good"}, "exa": {"exa-good"}}, func(s *config.Settings) {
		s.Search.CacheTTL = config.Duration(time.Minute)
	})
	q := providers.SearchRequest{Query: "cached question"}
	if _, err := e.Search(context.Background(), SearchParams{SearchRequest: q}); err != nil {
		t.Fatal(err)
	}
	out, err := e.Search(context.Background(), SearchParams{SearchRequest: q, Allowed: []string{"exa"}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Cached || f.calls["exa-good"] != 1 {
		t.Fatalf("exa-only client was served another client's cached results (cached=%v, exa calls=%d)", out.Cached, f.calls["exa-good"])
	}
	for _, p := range out.UsedProviders() {
		if p != "exa" {
			t.Fatalf("exa-only client got results from %s", p)
		}
	}
}
