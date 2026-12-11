package search

import (
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/joejoe168168/multi-search-mcp/internal/config"
	"github.com/joejoe168168/multi-search-mcp/internal/providers"
)

var trackingParams = map[string]bool{"fbclid": true, "gclid": true, "dclid": true, "msclkid": true, "mc_cid": true,
	"mc_eid": true, "igshid": true, "ref": true, "ref_src": true, "spm": true, "yclid": true, "_hsenc": true, "_hsmi": true}

// NormalizeURL makes equivalent URLs compare equal (for de-duplication).
func NormalizeURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return strings.ToLower(strings.TrimRight(raw, "/"))
	}
	host := strings.ToLower(u.Hostname())
	host = strings.TrimPrefix(host, "www.")
	host = strings.TrimPrefix(host, "m.")
	if p := u.Port(); p != "" && p != "80" && p != "443" {
		host += ":" + p
	}
	q := u.Query()
	for k := range q {
		if strings.HasPrefix(strings.ToLower(k), "utm_") || trackingParams[strings.ToLower(k)] {
			q.Del(k)
		}
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	s := host + path
	if enc := q.Encode(); enc != "" { // Encode sorts keys
		s += "?" + enc
	}
	return s
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

func domainMatch(host, d string) bool {
	d = strings.ToLower(strings.TrimSpace(d))
	d = strings.TrimPrefix(d, "*.")
	d = strings.TrimPrefix(strings.TrimPrefix(d, "https://"), "http://")
	d = strings.TrimPrefix(d, "www.")
	if i := strings.IndexByte(d, '/'); i >= 0 {
		d = d[:i]
	}
	if strings.HasPrefix(d, ".") { // TLD filter like ".gov"
		return strings.HasSuffix(host, d)
	}
	return host == d || strings.HasSuffix(host, "."+d)
}

// filterDomains enforces include/exclude lists even for providers that only
// approximate them with site: operators.
func filterDomains(rs []providers.Result, include, exclude []string) []providers.Result {
	if len(include) == 0 && len(exclude) == 0 {
		return rs
	}
	out := rs[:0]
	for _, r := range rs {
		h := hostOf(r.URL)
		keep := len(include) == 0
		for _, d := range include {
			if domainMatch(h, d) {
				keep = true
				break
			}
		}
		for _, d := range exclude {
			if domainMatch(h, d) {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, r)
		}
	}
	return out
}

// merge combines ranked lists with weighted reciprocal-rank fusion. A page
// found by several providers ranks higher (consensus).
func merge(order []string, lists map[string][]providers.Result, ps map[string]config.ProviderSettings, max int) []providers.Result {
	type agg struct {
		r     providers.Result
		score float64
		first int
	}
	byKey := map[string]*agg{}
	var keys []string
	seq := 0
	for _, name := range order {
		w := ps[name].Weight
		if w <= 0 {
			w = 1
		}
		for rank, r := range lists[name] {
			if r.URL == "" {
				continue
			}
			k := NormalizeURL(r.URL)
			a, ok := byKey[k]
			if !ok {
				r.Providers = []string{name}
				a = &agg{r: r, first: seq}
				byKey[k] = a
				keys = append(keys, k)
				seq++
			} else {
				if !contains(a.r.Providers, name) {
					a.r.Providers = append(a.r.Providers, name)
				}
				if len(r.Snippet) > len(a.r.Snippet) {
					a.r.Snippet = r.Snippet
				}
				if a.r.Published == "" {
					a.r.Published = r.Published
				}
				if a.r.Title == "" {
					a.r.Title = r.Title
				}
			}
			a.score += w / float64(10+rank)
		}
	}
	out := make([]*agg, 0, len(keys))
	for _, k := range keys {
		out = append(out, byKey[k])
	}
	if len(order) > 1 {
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].score != out[j].score {
				return out[i].score > out[j].score
			}
			return out[i].first < out[j].first
		})
	}
	res := make([]providers.Result, 0, min(len(out), max))
	for _, a := range out {
		if len(res) >= max {
			break
		}
		a.r.Score = 0
		res = append(res, a.r)
	}
	return res
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func cacheKey(kind string, req providers.SearchRequest, provs []string, strategy string, allowed []string) string {
	b, _ := json.Marshal(struct {
		K string
		R providers.SearchRequest
		P []string
		S string
		A []string
	}{kind, req, provs, strategy, allowed})
	return string(b)
}

// ---------- TTL cache ----------

type entry[T any] struct {
	v       T
	at, exp time.Time
}

type cache[T any] struct {
	mu   sync.Mutex
	m    map[string]*entry[T]
	keys []string
	max  int
}

func newCache[T any](max int) *cache[T] { return &cache[T]{m: map[string]*entry[T]{}, max: max} }

func (c *cache[T]) get(k string) (T, time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	if !ok || time.Now().After(e.exp) {
		var zero T
		return zero, time.Time{}, false
	}
	return e.v, e.at, true
}

func (c *cache[T]) put(k string, v T, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.m[k]; !ok {
		c.keys = append(c.keys, k)
	}
	now := time.Now()
	c.m[k] = &entry[T]{v: v, at: now, exp: now.Add(ttl)}
	for len(c.keys) > c.max {
		delete(c.m, c.keys[0])
		c.keys = c.keys[1:]
	}
}

func (c *cache[T]) clear() {
	c.mu.Lock()
	c.m, c.keys = map[string]*entry[T]{}, nil
	c.mu.Unlock()
}

// ClearCache drops all cached searches and pages.
func (e *Engine) ClearCache() {
	e.searchCache.clear()
	e.pageCache.clear()
}
