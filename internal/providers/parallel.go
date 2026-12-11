package providers

import (
	"context"
	"strings"
	"unicode"
)

// Parallel: https://docs.parallel.ai (REST /v1/search and /v1/extract)
type Parallel struct{ h *httpc }

func (p *Parallel) Info() Info {
	return Info{Name: "parallel", Title: "Parallel", Search: true, Extract: true, CostUnit: "requests",
		SignupURL: "https://platform.parallel.ai", KeyHint: "x-api-key",
		Notes: "Objective-driven search returning dense excerpts built for LLMs. Uses the REST v1 API."}
}

func (p *Parallel) base() string { return p.h.baseURL("parallel", "https://api.parallel.ai") }

var stop = map[string]bool{"a": true, "an": true, "the": true, "of": true, "to": true, "in": true, "on": true, "for": true,
	"and": true, "or": true, "is": true, "are": true, "was": true, "were": true, "what": true, "which": true, "who": true,
	"how": true, "why": true, "when": true, "where": true, "do": true, "does": true, "did": true, "i": true, "me": true,
	"my": true, "we": true, "you": true, "it": true, "its": true, "be": true, "with": true, "about": true, "find": true,
	"please": true, "can": true, "could": true, "should": true, "would": true, "tell": true, "give": true, "show": true,
	"that": true, "this": true, "there": true, "from": true, "by": true, "at": true, "as": true, "into": true}

// keywords turns a long question into a short keyword query (Parallel wants 3-6 words per query).
func keywords(q string, max int) string {
	var out []string
	for _, w := range strings.FieldsFunc(q, func(r rune) bool { return unicode.IsSpace(r) || r == '?' || r == ',' }) {
		lw := strings.ToLower(strings.Trim(w, `"'.!:;()`))
		if lw == "" || stop[lw] {
			continue
		}
		out = append(out, strings.Trim(w, `"'.!:;()`))
		if len(out) >= max {
			break
		}
	}
	if len(out) == 0 {
		return q
	}
	return strings.Join(out, " ")
}

func (p *Parallel) Search(ctx context.Context, key string, r SearchRequest) (*SearchResponse, error) {
	words := len(strings.Fields(r.Query))
	body := map[string]any{}
	objective := r.Objective
	queries := []string{r.Query}
	if words > 8 {
		if objective == "" {
			objective = r.Query
		}
		queries = []string{keywords(r.Query, 6)}
	}
	if objective != "" && !strings.EqualFold(strings.TrimSpace(objective), strings.TrimSpace(queries[0])) {
		body["objective"] = objective
	}
	body["search_queries"] = queries
	switch r.Depth {
	case "fast":
		body["mode"] = "fast"
	case "advanced":
		body["mode"] = "advanced"
	default:
		body["mode"] = "basic"
	}
	n := clampInt(r.MaxResults, 1, 40)
	body["max_chars_total"] = clampInt(n*r.SnippetChars*2, 2000, 60000)
	adv := map[string]any{"max_results": n}
	sp := map[string]any{}
	if len(r.IncludeDomains) > 0 {
		sp["include_domains"] = r.IncludeDomains
	}
	if len(r.ExcludeDomains) > 0 {
		sp["exclude_domains"] = r.ExcludeDomains
	}
	if d := startDate(r); d != "" {
		sp["after_date"] = d
	}
	if len(sp) > 0 {
		adv["source_policy"] = sp
	}
	body["advanced_settings"] = adv

	var out struct {
		Results []struct {
			URL         string   `json:"url"`
			Title       string   `json:"title"`
			PublishDate string   `json:"publish_date"`
			Excerpts    []string `json:"excerpts"`
		} `json:"results"`
	}
	if err := p.h.do(ctx, call{provider: "parallel", method: "POST", url: p.base() + "/v1/search", key: key,
		headers: map[string]string{"x-api-key": key}, body: body}, &out); err != nil {
		return nil, err
	}
	resp := &SearchResponse{Cost: 1}
	for _, x := range out.Results {
		resp.Results = append(resp.Results, Result{Title: clean(x.Title, 300), URL: x.URL,
			Snippet: clean(strings.Join(x.Excerpts, " … "), r.SnippetChars), Published: normDate(x.PublishDate)})
	}
	return resp, nil
}

func (p *Parallel) Extract(ctx context.Context, key string, r ExtractRequest) (*ExtractResponse, error) {
	maxc := r.MaxChars
	if maxc <= 0 {
		maxc = 20000
	}
	body := map[string]any{
		"urls":              r.URLs,
		"advanced_settings": map[string]any{"full_content": map[string]any{"max_chars_per_result": maxc}},
	}
	if r.Query != "" {
		body["objective"] = r.Query
	}
	var out struct {
		Results []struct {
			URL         string   `json:"url"`
			Title       string   `json:"title"`
			PublishDate string   `json:"publish_date"`
			FullContent string   `json:"full_content"`
			Excerpts    []string `json:"excerpts"`
		} `json:"results"`
		Errors []struct {
			URL       string `json:"url"`
			ErrorType string `json:"error_type"`
			Status    int    `json:"http_status_code"`
		} `json:"errors"`
	}
	if err := p.h.do(ctx, call{provider: "parallel", method: "POST", url: p.base() + "/v1/extract", key: key,
		headers: map[string]string{"x-api-key": key}, body: body}, &out); err != nil {
		return nil, err
	}
	resp := &ExtractResponse{Cost: 1}
	for _, x := range out.Results {
		c := x.FullContent
		if c == "" {
			c = strings.Join(x.Excerpts, "\n\n")
		}
		resp.Pages = append(resp.Pages, Page{URL: x.URL, Title: x.Title, Content: c, Published: normDate(x.PublishDate)})
	}
	for _, e := range out.Errors {
		resp.Pages = append(resp.Pages, Page{URL: e.URL, Error: e.ErrorType})
	}
	return resp, nil
}

// Check runs the cheapest possible search (fast mode, 1 result).
func (p *Parallel) Check(ctx context.Context, key string) (*Quota, error) {
	body := map[string]any{"search_queries": []string{"example domain"}, "mode": "fast",
		"advanced_settings": map[string]any{"max_results": 1}}
	if err := p.h.do(ctx, call{provider: "parallel", method: "POST", url: p.base() + "/v1/search", key: key,
		headers: map[string]string{"x-api-key": key}, body: body}, nil); err != nil {
		return nil, err
	}
	return &Quota{Note: "key works (Parallel has no credit API)"}, nil
}
