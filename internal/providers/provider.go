// Package providers holds one adapter per search API. Each adapter turns the
// common request into the provider's HTTP call and classifies its errors.
package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/joejoe168168/multi-search-mcp/internal/apierr"
	"github.com/joejoe168168/multi-search-mcp/internal/config"
)

// SearchRequest is the provider-neutral search query.
type SearchRequest struct {
	Query          string
	Objective      string // natural-language goal; used by Parallel and Exa
	MaxResults     int
	Depth          string // fast | basic | advanced
	Topic          string // general | news | finance
	TimeRange      string // day | week | month | year
	StartDate      string // YYYY-MM-DD
	EndDate        string // YYYY-MM-DD
	IncludeDomains []string
	ExcludeDomains []string
	IncludeAnswer  bool
	SnippetChars   int
}

type Result struct {
	Title     string   `json:"title"`
	URL       string   `json:"url"`
	Snippet   string   `json:"snippet"`
	Published string   `json:"published,omitempty"`
	Score     float64  `json:"score,omitempty"`
	Providers []string `json:"providers"`
}

type SearchResponse struct {
	Results []Result
	Answer  string
	Cost    float64 // in the provider's CostUnit
}

type ExtractRequest struct {
	URLs     []string
	Query    string // optional focus; some providers rank chunks by it
	MaxChars int
	Depth    string // basic | advanced
}

type Page struct {
	URL       string `json:"url"`
	Title     string `json:"title,omitempty"`
	Content   string `json:"content,omitempty"`
	Published string `json:"published,omitempty"`
	Error     string `json:"error,omitempty"`
}

type ExtractResponse struct {
	Pages []Page
	Cost  float64
}

// Quota is what a provider's usage API reports for one key.
type Quota struct {
	Used  *float64
	Limit *float64
	Note  string
}

// Info describes a provider for the UI and the router.
type Info struct {
	Name           string `json:"name"`
	Title          string `json:"title"`
	Search         bool   `json:"search"`
	Extract        bool   `json:"extract"`
	SearchKeyless  bool   `json:"search_keyless"`
	ExtractKeyless bool   `json:"extract_keyless"`
	CostUnit       string `json:"cost_unit"`
	SignupURL      string `json:"signup_url"`
	KeyHint        string `json:"key_hint"`
	Notes          string `json:"notes"`
	QuotaAPI       bool   `json:"quota_api"`
}

// Provider is implemented by every adapter.
type Provider interface {
	Info() Info
	Search(ctx context.Context, key string, req SearchRequest) (*SearchResponse, error)
	Extract(ctx context.Context, key string, req ExtractRequest) (*ExtractResponse, error)
	// Check validates a key as cheaply as possible and returns credit usage
	// when the provider exposes it.
	Check(ctx context.Context, key string) (*Quota, error)
}

// Registry builds all providers with the current settings.
func Registry(live *config.Live) map[string]Provider {
	h := &httpc{live: live}
	return map[string]Provider{
		"tavily":    &Tavily{h: h},
		"exa":       &Exa{h: h},
		"parallel":  &Parallel{h: h},
		"brave":     &Brave{h: h},
		"firecrawl": &Firecrawl{h: h},
		"jina":      &Jina{h: h},
	}
}

var ErrUnsupported = errors.New("operation not supported by this provider")

// ---------- HTTP plumbing ----------

const maxBody = 16 << 20

type httpc struct{ live *config.Live }

var client = &http.Client{
	// API calls carry keys in headers; never follow redirects anywhere.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	},
}

type call struct {
	provider string
	method   string
	url      string
	key      string // redacted from error messages
	headers  map[string]string
	body     any
	// classify can override the default classification (return "" to defer).
	classify func(status int, body []byte) apierr.Kind
}

func (h *httpc) baseURL(provider, def string) string {
	if b := strings.TrimRight(h.live.Provider(provider).BaseURL, "/"); b != "" {
		return b
	}
	return def
}

// do executes the call and decodes a 2xx JSON body into out.
func (h *httpc) do(ctx context.Context, c call, out any) error {
	timeout := h.live.Provider(c.provider).Timeout.D()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var rd io.Reader
	if c.body != nil {
		b, err := json.Marshal(c.body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, c.method, c.url, rd)
	if err != nil {
		return &apierr.Error{Provider: c.provider, Kind: apierr.BadRequest, Message: err.Error()}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "github.com/joejoe168168/multi-search-mcp/1.0")
	if c.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		e := apierr.Network(c.provider, err)
		e.Message = redact(e.Message, c.key)
		return e
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		e := apierr.Network(c.provider, err)
		e.Message = redact(e.Message, c.key)
		return e
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var kind apierr.Kind
		if c.classify != nil {
			kind = c.classify(resp.StatusCode, body)
		}
		if kind == "" {
			kind = apierr.Classify(resp.StatusCode, string(body))
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			kind = apierr.Transient
		}
		return &apierr.Error{Provider: c.provider, Status: resp.StatusCode, Kind: kind,
			Message: redact(errMessage(body), c.key), RetryAfter: apierr.RetryAfter(resp.Header)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return &apierr.Error{Provider: c.provider, Status: resp.StatusCode, Kind: apierr.Transient,
			Message: "unexpected response: " + redact(trunc(string(body), 200), c.key)}
	}
	return nil
}

// errMessage pulls a readable message out of common error JSON shapes.
func errMessage(body []byte) string {
	var m map[string]any
	if json.Unmarshal(body, &m) == nil {
		for _, path := range [][]string{{"detail", "error"}, {"error", "message"}, {"error"}, {"message"}, {"detail"}, {"tag"}} {
			var cur any = m
			for _, p := range path {
				mm, ok := cur.(map[string]any)
				if !ok {
					cur = nil
					break
				}
				cur = mm[p]
			}
			if s, ok := cur.(string); ok && s != "" {
				if tag, ok := m["tag"].(string); ok && tag != "" && path[0] != "tag" {
					return trunc(s, 300) + " [" + tag + "]"
				}
				return trunc(s, 300)
			}
		}
	}
	s := strings.TrimSpace(string(body))
	if s == "" {
		return "(empty body)"
	}
	return trunc(stripTags(s), 300)
}

func redact(s, key string) string {
	if key != "" && len(key) >= 6 {
		s = strings.ReplaceAll(s, key, "[REDACTED]")
	}
	return keyLike.ReplaceAllString(s, "[REDACTED]")
}

var keyLike = regexp.MustCompile(`\b(tvly-[A-Za-z0-9_-]{8,}|sk-[A-Za-z0-9_-]{16,}|fc-[A-Za-z0-9]{16,}|jina_[A-Za-z0-9]{16,})`)

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// avoid cutting a UTF-8 sequence
	for n > 0 && n < len(s) && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n] + "…"
}

var tagRe = regexp.MustCompile(`<[^>]{0,200}>`)

func stripTags(s string) string {
	s = tagRe.ReplaceAllString(s, "")
	r := strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'", "&#x27;", "'", "&nbsp;", " ")
	return r.Replace(s)
}

var wsRe = regexp.MustCompile(`\s+`)

func clean(s string, n int) string {
	s = strings.TrimSpace(wsRe.ReplaceAllString(s, " "))
	if n > 0 {
		s = trunc(s, n)
	}
	return s
}

// ---------- shared helpers ----------

// sinceDate converts a time range to a YYYY-MM-DD start date.
func sinceDate(tr string) string {
	now := time.Now().UTC()
	var t time.Time
	switch tr {
	case "day":
		t = now.AddDate(0, 0, -1)
	case "week":
		t = now.AddDate(0, 0, -7)
	case "month":
		t = now.AddDate(0, -1, 0)
	case "year":
		t = now.AddDate(-1, 0, 0)
	default:
		return ""
	}
	return t.Format("2006-01-02")
}

func startDate(r SearchRequest) string {
	if r.StartDate != "" {
		return r.StartDate
	}
	return sinceDate(r.TimeRange)
}

func normDate(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		return s[:10]
	}
	for _, layout := range []string{time.RFC1123, time.RFC1123Z, time.RFC3339, "January 2, 2006", "Jan 2, 2006", "2 January 2006"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("2006-01-02")
		}
	}
	return s
}

func f64(v float64) *float64 { return &v }

// siteOps appends site: operators for providers without native domain filters.
func siteOps(q string, include, exclude []string) string {
	var parts []string
	if len(include) == 1 {
		parts = append(parts, "site:"+include[0])
	} else if len(include) > 1 {
		var s []string
		for _, d := range include {
			s = append(s, "site:"+d)
		}
		parts = append(parts, "("+strings.Join(s, " OR ")+")")
	}
	for _, d := range exclude {
		parts = append(parts, "-site:"+d)
	}
	if len(parts) == 0 {
		return q
	}
	return q + " " + strings.Join(parts, " ")
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func errf(provider string, kind apierr.Kind, format string, a ...any) error {
	return &apierr.Error{Provider: provider, Kind: kind, Message: fmt.Sprintf(format, a...)}
}
