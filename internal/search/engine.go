// Package search routes requests across providers and keys: fallback or
// fan-out, merge and de-duplicate results, cache, and log every attempt.
package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/joejoe168168/multi-search-mcp/internal/apierr"
	"github.com/joejoe168168/multi-search-mcp/internal/config"
	"github.com/joejoe168168/multi-search-mcp/internal/keypool"
	"github.com/joejoe168168/multi-search-mcp/internal/providers"
	"github.com/joejoe168168/multi-search-mcp/internal/store"
)

type Engine struct {
	Live  *config.Live
	Pool  *keypool.Pool
	Provs map[string]providers.Provider
	Store *store.Store

	searchCache *cache[*SearchOutcome]
	pageCache   *cache[providers.Page]
	rr          atomic.Uint64
}

func New(live *config.Live, pool *keypool.Pool, provs map[string]providers.Provider, st *store.Store) *Engine {
	return &Engine{Live: live, Pool: pool, Provs: provs, Store: st,
		searchCache: newCache[*SearchOutcome](512), pageCache: newCache[providers.Page](256)}
}

// Attempt is one provider/key try, reported back to the agent and the log.
type Attempt struct {
	Provider  string `json:"provider"`
	Key       string `json:"key,omitempty"`
	Status    string `json:"status"` // ok | empty | error | skipped
	Kind      string `json:"kind,omitempty"`
	Message   string `json:"message,omitempty"`
	Results   int    `json:"results,omitempty"`
	LatencyMS int64  `json:"latency_ms"`
}

// ---------- provider call with key rotation ----------

type opFunc func(ctx context.Context, key string) (results int, cost float64, err error)

// callProvider runs op against one provider, rotating keys on key problems
// and retrying once with a different key on transient errors.
func (e *Engine) callProvider(ctx context.Context, name, op string, keyless bool, fn opFunc) ([]Attempt, error) {
	if open, d := e.Pool.BreakerOpen(name, op); open {
		err := fmt.Errorf("%s temporarily skipped after repeated errors (retry in %s)", name, d.Round(time.Second))
		return []Attempt{{Provider: name, Status: "skipped", Kind: "breaker", Message: err.Error()}}, err
	}
	maxAttempts := e.Live.Get().Search.MaxKeyAttempts
	tried := map[int64]bool{}
	var attempts []Attempt
	transient := 0
	var lastErr error
	for i := 0; i < maxAttempts; i++ {
		if ctx.Err() != nil {
			return attempts, ctx.Err()
		}
		lease, err := e.Pool.Acquire(name, tried, keyless)
		if err != nil {
			if i == 0 || lastErr == nil {
				attempts = append(attempts, Attempt{Provider: name, Status: "skipped", Kind: "no_key", Message: err.Error()})
				return attempts, err
			}
			return attempts, lastErr
		}
		start := time.Now()
		n, cost, err := fn(ctx, lease.Secret)
		lease.Done(keypool.Result{Op: op, Err: err, Results: n, Cost: cost, Sent: !errors.Is(err, providers.ErrUnsupported)})
		a := Attempt{Provider: name, Key: lease.Name(), LatencyMS: time.Since(start).Milliseconds(), Results: n}
		if err == nil {
			a.Status = "ok"
			if n == 0 {
				a.Status = "empty"
			}
			return append(attempts, a), nil
		}
		kind := apierr.KindOf(err)
		a.Status, a.Kind, a.Message = "error", string(kind), shortErr(err)
		attempts = append(attempts, a)
		lastErr = err
		if lease.KeyID == 0 || errors.Is(err, providers.ErrUnsupported) {
			return attempts, err
		}
		tried[lease.KeyID] = true
		switch {
		case kind.KeyProblem():
			continue // next key
		case kind == apierr.Transient:
			transient++
			if transient > 1 {
				return attempts, err
			}
			continue // one retry with another key
		default: // bad request, canceled
			return attempts, err
		}
	}
	return attempts, lastErr
}

func shortErr(err error) string {
	var ae *apierr.Error
	if errors.As(err, &ae) {
		if ae.Status > 0 {
			return fmt.Sprintf("HTTP %d: %s", ae.Status, ae.Message)
		}
		return ae.Message
	}
	return err.Error()
}

// ---------- provider ordering ----------

func (e *Engine) eligible(names []string, op string) (ok []string, skipped []Attempt) {
	set := e.Live.Get()
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.ToLower(strings.TrimSpace(n))
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		p, exists := e.Provs[n]
		if !exists {
			skipped = append(skipped, Attempt{Provider: n, Status: "skipped", Kind: "unknown", Message: "unknown provider"})
			continue
		}
		info := p.Info()
		keyless := (op == "search" && info.SearchKeyless) || (op == "extract" && info.ExtractKeyless)
		capable := (op == "search" && info.Search) || (op == "extract" && info.Extract)
		switch {
		case !capable:
			skipped = append(skipped, Attempt{Provider: n, Status: "skipped", Kind: "unsupported", Message: op + " not supported"})
		case set.Providers[n].Disabled:
			// silently skip disabled providers unless explicitly requested
		case !keyless && !e.Pool.HasKeys(n):
			// no keys configured: skip silently
		default:
			ok = append(ok, n)
		}
	}
	return
}

// order applies the rotation strategy. Providers with no usable key go last.
func (e *Engine) order(names []string, rotation string) []string {
	if len(names) <= 1 {
		return names
	}
	out := append([]string(nil), names...)
	switch rotation {
	case "round_robin":
		k := int(e.rr.Add(1)-1) % len(out)
		out = append(out[k:], out[:k]...)
	case "weighted":
		set := e.Live.Get()
		weights := make([]float64, len(out))
		total := 0.0
		for i, n := range out {
			w := set.Providers[n].Weight * float64(e.Pool.UsableCount(n))
			weights[i] = w
			total += w
		}
		if total > 0 {
			r := rand.Float64() * total
			for i, w := range weights {
				if r < w {
					out = append(out[i:], out[:i]...)
					break
				}
				r -= w
			}
		}
	}
	// Stable partition: providers with usable keys first.
	var good, bad []string
	for _, n := range out {
		info := e.Provs[n].Info()
		if e.Pool.UsableCount(n) > 0 || (info.SearchKeyless && !e.Pool.HasKeys(n)) || (info.ExtractKeyless && !e.Pool.HasKeys(n)) {
			good = append(good, n)
		} else {
			bad = append(bad, n)
		}
	}
	return append(good, bad...)
}

// ---------- search ----------

// restrict drops providers a client is not allowed to use.
func restrict(elig []string, skipped []Attempt, allowed []string) ([]string, []Attempt) {
	if len(allowed) == 0 {
		return elig, skipped
	}
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	var out []string
	for _, n := range elig {
		if ok[n] {
			out = append(out, n)
		} else {
			skipped = append(skipped, Attempt{Provider: n, Status: "skipped", Kind: "not_allowed", Message: "not allowed for this API key"})
		}
	}
	return out, skipped
}

type SearchParams struct {
	providers.SearchRequest
	Providers []string // explicit provider list (in order); empty = configured order
	Strategy  string   // fallback | fanout; empty = configured
	Allowed   []string // providers this client may use; empty = all
	Client    string
	NoCache   bool
}

type SearchOutcome struct {
	Query      string             `json:"query"`
	Strategy   string             `json:"strategy"`
	Results    []providers.Result `json:"results"`
	Answer     string             `json:"answer,omitempty"`
	AnswerFrom string             `json:"answer_from,omitempty"`
	Attempts   []Attempt          `json:"attempts"`
	Cached     bool               `json:"cached"`
	CachedAt   time.Time          `json:"cached_at"`
	ElapsedMS  int64              `json:"elapsed_ms"`
}

// UsedProviders lists providers that returned results.
func (o *SearchOutcome) UsedProviders() []string {
	var out []string
	for _, a := range o.Attempts {
		if a.Status == "ok" {
			out = append(out, a.Provider)
		}
	}
	return out
}

func (e *Engine) Search(ctx context.Context, p SearchParams) (*SearchOutcome, error) {
	set := e.Live.Get()
	start := time.Now()
	p.Query = strings.TrimSpace(p.Query)
	if p.Query == "" {
		return nil, errors.New("query is empty")
	}
	if p.MaxResults <= 0 {
		p.MaxResults = set.Search.MaxResults
	}
	p.MaxResults = min(p.MaxResults, 30)
	if p.SnippetChars <= 0 {
		p.SnippetChars = set.Search.SnippetChars
	}
	if p.Strategy == "" {
		p.Strategy = set.Search.Strategy
	}
	if p.Strategy != "fanout" {
		p.Strategy = "fallback"
	}

	// The client's allowed providers are part of the key, so a restricted
	// client never gets results another client's providers produced.
	ck := cacheKey("search", p.SearchRequest, p.Providers, p.Strategy, p.Allowed)
	if !p.NoCache && set.Search.CacheTTL > 0 {
		if o, at, ok := e.searchCache.get(ck); ok {
			cp := *o
			cp.Cached, cp.CachedAt, cp.ElapsedMS = true, at, time.Since(start).Milliseconds()
			e.logSearch(p, &cp, nil)
			return &cp, nil
		}
	}

	explicit := len(p.Providers) > 0
	names := set.Search.Order
	if explicit {
		names = p.Providers
	}
	elig, skipped := e.eligible(names, "search")
	elig, skipped = restrict(elig, skipped, p.Allowed)
	if !explicit {
		skipped = nil
		elig = e.order(elig, set.Search.Rotation)
	}
	out := &SearchOutcome{Query: p.Query, Strategy: p.Strategy, Attempts: skipped}
	if len(elig) == 0 {
		err := errors.New("no search provider is available: add API keys in the admin UI or enable a provider")
		e.logSearch(p, out, err)
		return out, err
	}

	ctx, cancel := context.WithTimeout(ctx, set.Search.TotalTimeout.D())
	defer cancel()

	type provResult struct {
		name string
		resp *providers.SearchResponse
	}
	runOne := func(name string) (provResult, []Attempt, error) {
		var resp *providers.SearchResponse
		info := e.Provs[name].Info()
		req := p.SearchRequest
		if req.Depth == "" {
			req.Depth = set.Providers[name].DefaultDepth
		}
		atts, err := e.callProvider(ctx, name, "search", info.SearchKeyless, func(ctx context.Context, key string) (int, float64, error) {
			r, err := e.Provs[name].Search(ctx, key, req)
			if err != nil {
				return 0, 0, err
			}
			r.Results = filterDomains(r.Results, req.IncludeDomains, req.ExcludeDomains)
			resp = r
			return len(r.Results), r.Cost, nil
		})
		return provResult{name, resp}, atts, err
	}

	var got []provResult
	if p.Strategy == "fallback" {
		for _, name := range elig {
			r, atts, err := runOne(name)
			out.Attempts = append(out.Attempts, atts...)
			if err == nil && r.resp != nil && len(r.resp.Results) > 0 {
				got = append(got, r)
				break
			}
			if ctx.Err() != nil {
				break
			}
		}
	} else {
		n := min(set.Search.FanoutCount, len(elig))
		if explicit {
			n = len(elig)
		}
		var mu sync.Mutex
		var wg sync.WaitGroup
		queue := elig[n:]
		var launch func(name string)
		launch = func(name string) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, atts, err := runOne(name)
				mu.Lock()
				out.Attempts = append(out.Attempts, atts...)
				ok := err == nil && r.resp != nil && len(r.resp.Results) > 0
				if ok {
					got = append(got, r)
				}
				// Replace a failed provider with the next one in line.
				var next string
				if !ok && len(queue) > 0 && ctx.Err() == nil {
					next, queue = queue[0], queue[1:]
				}
				mu.Unlock()
				if next != "" {
					launch(next)
				}
			}()
		}
		for _, name := range elig[:n] {
			launch(name)
		}
		wg.Wait()
	}

	// Merge in configured order for stable output.
	rank := map[string]int{}
	for i, n := range elig {
		rank[n] = i
	}
	sort.SliceStable(got, func(i, j int) bool { return rank[got[i].name] < rank[got[j].name] })
	lists := map[string][]providers.Result{}
	var orderNames []string
	for _, g := range got {
		lists[g.name] = g.resp.Results
		orderNames = append(orderNames, g.name)
		if out.Answer == "" && g.resp.Answer != "" {
			out.Answer, out.AnswerFrom = g.resp.Answer, g.name
		}
	}
	out.Results = merge(orderNames, lists, set.Providers, p.MaxResults)
	out.ElapsedMS = time.Since(start).Milliseconds()

	var err error
	if len(out.Results) == 0 {
		if allEmpty(out.Attempts) {
			err = nil // genuinely no results
		} else {
			err = errors.New("all providers failed")
		}
	}
	if len(out.Results) > 0 && set.Search.CacheTTL > 0 {
		e.searchCache.put(ck, out, set.Search.CacheTTL.D())
	}
	e.logSearch(p, out, err)
	return out, err
}

func allEmpty(atts []Attempt) bool {
	any := false
	for _, a := range atts {
		if a.Status == "empty" {
			any = true
		}
	}
	return any
}

func (e *Engine) logSearch(p SearchParams, o *SearchOutcome, err error) {
	set := e.Live.Get()
	status := "ok"
	if err != nil {
		status = "error"
	} else if len(o.Results) == 0 {
		status = "empty"
	}
	q := p.Query
	if !set.LogQueries {
		q = ""
	}
	detail, _ := json.Marshal(o.Attempts)
	_ = e.Store.LogRequest(store.Request{TS: time.Now(), Client: p.Client, Tool: "web_search", Query: q, Strategy: o.Strategy,
		Providers: strings.Join(o.UsedProviders(), ","), Status: status, Results: len(o.Results), LatencyMS: o.ElapsedMS,
		Cached: o.Cached, Detail: string(detail)})
}

// ---------- extract ----------

type ExtractParams struct {
	URLs       []string
	Query      string
	MaxChars   int
	StartIndex int
	Depth      string
	Providers  []string
	Allowed    []string // providers this client may use; empty = all
	Client     string
	NoCache    bool
}

type PageOut struct {
	providers.Page
	Provider   string `json:"provider,omitempty"`
	TotalChars int    `json:"total_chars"`
	Start      int    `json:"start"`
	NextStart  int    `json:"next_start"` // 0 when the end was reached
	Cached     bool   `json:"cached"`
}

type ExtractOutcome struct {
	Pages     []PageOut `json:"pages"`
	Attempts  []Attempt `json:"attempts"`
	ElapsedMS int64     `json:"elapsed_ms"`
}

const fetchCap = 400_000 // characters requested from providers that take a limit

func (e *Engine) Extract(ctx context.Context, p ExtractParams) (*ExtractOutcome, error) {
	set := e.Live.Get()
	start := time.Now()
	if len(p.URLs) == 0 {
		return nil, errors.New("no urls given")
	}
	if len(p.URLs) > 10 {
		p.URLs = p.URLs[:10]
	}
	for i, u := range p.URLs {
		u = strings.TrimSpace(u)
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			u = "https://" + u
		}
		if pu, err := url.Parse(u); err != nil || pu.Host == "" {
			return nil, fmt.Errorf("invalid url %q", p.URLs[i])
		}
		p.URLs[i] = u
	}
	if p.MaxChars <= 0 {
		p.MaxChars = set.Extract.MaxChars
	}
	out := &ExtractOutcome{}
	pages := map[string]PageOut{}
	var pending []string
	// Everything that changes which page or excerpt comes back is in the key;
	// the start index is not, so pagination reuses the cached page.
	pageKey := func(u string) string {
		return cacheKey("page|"+u, providers.SearchRequest{Query: p.Query, Depth: p.Depth}, p.Providers, "", p.Allowed)
	}
	for _, u := range p.URLs {
		if !p.NoCache && set.Extract.CacheTTL > 0 {
			if pg, _, ok := e.pageCache.get(pageKey(u)); ok {
				pages[u] = PageOut{Page: pg, Provider: "cache", Cached: true}
				continue
			}
		}
		if msg := deadHost(ctx, u); msg != "" {
			pages[u] = PageOut{Page: providers.Page{URL: u, Error: msg}}
			continue
		}
		pending = append(pending, u)
	}

	if len(pending) > 0 {
		explicit := len(p.Providers) > 0
		names := set.Extract.Order
		if explicit {
			names = p.Providers
		}
		elig, skipped := e.eligible(names, "extract")
		elig, skipped = restrict(elig, skipped, p.Allowed)
		if explicit {
			out.Attempts = append(out.Attempts, skipped...)
		}
		ctx, cancel := context.WithTimeout(ctx, set.Search.TotalTimeout.D())
		defer cancel()
		lastErr := map[string][]string{}
		for _, name := range e.order(elig, "priority") {
			if len(pending) == 0 || ctx.Err() != nil {
				break
			}
			info := e.Provs[name].Info()
			req := providers.ExtractRequest{URLs: pending, Query: p.Query, MaxChars: fetchCap, Depth: p.Depth}
			var resp *providers.ExtractResponse
			atts, _ := e.callProvider(ctx, name, "extract", info.ExtractKeyless, func(ctx context.Context, key string) (int, float64, error) {
				r, err := e.Provs[name].Extract(ctx, key, req)
				if err != nil {
					return 0, 0, err
				}
				resp = r
				n := 0
				for _, pg := range r.Pages {
					if pg.Error == "" && len(strings.TrimSpace(pg.Content)) > 0 {
						n++
					}
				}
				return n, r.Cost, nil
			})
			out.Attempts = append(out.Attempts, atts...)
			if resp == nil {
				// The whole call failed: record why for every pending URL.
				if n := len(atts); n > 0 && atts[n-1].Message != "" {
					for _, u := range pending {
						lastErr[u] = append(lastErr[u], name+": "+atts[n-1].Message)
					}
				}
				continue
			}
			var still []string
			byURL := map[string]providers.Page{}
			for _, pg := range resp.Pages {
				byURL[pg.URL] = pg
			}
			for _, u := range pending {
				pg, ok := matchPage(byURL, u, len(req.URLs) == 1)
				if !ok || pg.Error != "" || len(strings.TrimSpace(pg.Content)) < 200 {
					switch {
					case !ok:
						lastErr[u] = append(lastErr[u], name+": no content returned")
					case pg.Error != "":
						lastErr[u] = append(lastErr[u], name+": "+pg.Error)
					case strings.TrimSpace(pg.Content) == "":
						lastErr[u] = append(lastErr[u], name+": no content returned")
					default:
						lastErr[u] = append(lastErr[u], name+": page content too short")
						// keep short content in case nobody does better
						if _, have := pages[u]; !have && pg.Content != "" {
							pg.URL = u
							pages[u] = PageOut{Page: pg, Provider: name}
						}
					}
					still = append(still, u)
					continue
				}
				pg.URL = u
				pages[u] = PageOut{Page: pg, Provider: name}
				if set.Extract.CacheTTL > 0 {
					e.pageCache.put(pageKey(u), pg, set.Extract.CacheTTL.D())
				}
			}
			pending = still
		}
		for _, u := range pending {
			if _, have := pages[u]; !have {
				msg := strings.Join(lastErr[u], "; ")
				if msg == "" {
					msg = "no extract provider could fetch this page"
				}
				pages[u] = PageOut{Page: providers.Page{URL: u, Error: msg}}
			}
		}
	}

	okCount := 0
	for _, u := range p.URLs {
		pg := pages[u]
		if pg.Error == "" {
			okCount++
			total := utf8.RuneCountInString(pg.Content)
			pg.TotalChars = total
			pg.Start = min(max(p.StartIndex, 0), total)
			end := min(pg.Start+p.MaxChars, total)
			pg.Content = runeSlice(pg.Content, pg.Start, end)
			if end < total {
				pg.NextStart = end
			}
		}
		out.Pages = append(out.Pages, pg)
	}
	out.ElapsedMS = time.Since(start).Milliseconds()
	var err error
	if okCount == 0 {
		err = errors.New("could not fetch any of the pages")
	}
	status := "ok"
	if err != nil {
		status = "error"
	}
	var used []string
	for _, pg := range out.Pages {
		if pg.Provider != "" {
			used = append(used, pg.Provider)
		}
	}
	q := strings.Join(p.URLs, " ")
	if !set.LogQueries {
		q = ""
	}
	detail, _ := json.Marshal(out.Attempts)
	_ = e.Store.LogRequest(store.Request{TS: time.Now(), Client: p.Client, Tool: "web_extract", Query: q, Strategy: "fallback",
		Providers: strings.Join(dedupe(used), ","), Status: status, Results: okCount, LatencyMS: out.ElapsedMS, Detail: string(detail)})
	return out, err
}

// deadHost returns an error message when the URL's domain definitely does not
// exist, so no provider credits are spent on it. Other lookup failures (no
// DNS access, timeouts) are ignored and the providers are tried as usual.
func deadHost(ctx context.Context, raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if net.ParseIP(host) != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err = net.DefaultResolver.LookupHost(ctx, host)
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return "domain " + host + " does not exist (DNS lookup failed); no provider was called"
	}
	return ""
}

// matchPage finds the page for URL u. When only one URL was requested, a
// lone page under another URL (after a redirect) is taken as its page; in a
// batch that page may belong to a different URL, so it is not.
func matchPage(byURL map[string]providers.Page, u string, single bool) (providers.Page, bool) {
	if pg, ok := byURL[u]; ok {
		return pg, true
	}
	nu := NormalizeURL(u)
	for k, pg := range byURL {
		if NormalizeURL(k) == nu {
			return pg, true
		}
	}
	if single && len(byURL) == 1 {
		for _, pg := range byURL {
			return pg, true
		}
	}
	return providers.Page{}, false
}

func runeSlice(s string, a, b int) string {
	if a == 0 && b >= len(s) {
		return s
	}
	i, start, end := 0, -1, len(s)
	for pos := range s {
		if i == a {
			start = pos
		}
		if i == b {
			end = pos
			break
		}
		i++
	}
	if start < 0 {
		return ""
	}
	return s[start:end]
}

func dedupe(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// RefreshQuotas asks providers with a usage API for each key's credits.
func (e *Engine) RefreshQuotas(ctx context.Context) {
	for _, kv := range e.Pool.Snapshot() {
		p := e.Provs[kv.Provider]
		if p == nil || !p.Info().QuotaAPI || !kv.Enabled {
			continue
		}
		_, secret, ok := e.Pool.Secret(kv.ID)
		if !ok {
			continue
		}
		q, err := p.Check(ctx, secret)
		if err != nil {
			if apierr.KindOf(err).KeyProblem() {
				e.Pool.MarkCheck(kv.ID, err)
			}
			slog.Debug("quota refresh failed", "provider", kv.Provider, "key", kv.ID, "err", err)
			continue
		}
		if q.Used != nil || q.Limit != nil {
			e.Pool.SetQuota(kv.ID, q.Used, q.Limit)
		}
	}
}

// CheckKey tests one key and updates its state.
func (e *Engine) CheckKey(ctx context.Context, id int64) (*providers.Quota, error) {
	name, secret, ok := e.Pool.Secret(id)
	if !ok {
		return nil, errors.New("key not found")
	}
	p := e.Provs[name]
	if p == nil {
		return nil, errors.New("unknown provider")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	q, err := p.Check(ctx, secret)
	e.Pool.MarkCheck(id, err)
	if err == nil && (q.Used != nil || q.Limit != nil) {
		e.Pool.SetQuota(id, q.Used, q.Limit)
	}
	return q, err
}
