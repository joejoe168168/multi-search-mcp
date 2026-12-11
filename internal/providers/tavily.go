package providers

import (
	"context"
	"encoding/json"

	"github.com/joejoe168168/multi-search-mcp/internal/apierr"
)

// Tavily: https://docs.tavily.com/documentation/api-reference
type Tavily struct{ h *httpc }

func (t *Tavily) Info() Info {
	return Info{Name: "tavily", Title: "Tavily", Search: true, Extract: true, CostUnit: "credits",
		SignupURL: "https://app.tavily.com", KeyHint: "tvly-…", QuotaAPI: true,
		Notes: "Search 1 credit (advanced 2). Extract 1 credit per 5 URLs. Free plan: 1,000 credits/month."}
}

func (t *Tavily) base() string { return t.h.baseURL("tavily", "https://api.tavily.com") }

func (t *Tavily) auth(key string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + key}
}

func (t *Tavily) Search(ctx context.Context, key string, r SearchRequest) (*SearchResponse, error) {
	body := map[string]any{
		"query":         r.Query,
		"max_results":   clampInt(r.MaxResults, 1, 20),
		"include_usage": true,
	}
	switch r.Depth {
	case "fast":
		body["search_depth"] = "fast"
	case "advanced":
		body["search_depth"] = "advanced"
	default:
		body["search_depth"] = "basic"
	}
	if r.Topic == "news" || r.Topic == "finance" {
		body["topic"] = r.Topic
	}
	if r.StartDate != "" || r.EndDate != "" {
		if r.StartDate != "" {
			body["start_date"] = r.StartDate
		}
		if r.EndDate != "" {
			body["end_date"] = r.EndDate
		}
	} else if r.TimeRange != "" {
		body["time_range"] = r.TimeRange
	}
	if len(r.IncludeDomains) > 0 {
		body["include_domains"] = r.IncludeDomains
	}
	if len(r.ExcludeDomains) > 0 {
		body["exclude_domains"] = r.ExcludeDomains
	}
	if r.IncludeAnswer {
		body["include_answer"] = "basic"
	}
	var out struct {
		Answer  string `json:"answer"`
		Results []struct {
			Title         string  `json:"title"`
			URL           string  `json:"url"`
			Content       string  `json:"content"`
			Score         float64 `json:"score"`
			PublishedDate string  `json:"published_date"`
		} `json:"results"`
		Usage struct {
			Credits float64 `json:"credits"`
		} `json:"usage"`
	}
	if err := t.h.do(ctx, call{provider: "tavily", method: "POST", url: t.base() + "/search", key: key,
		headers: t.auth(key), body: body}, &out); err != nil {
		return nil, err
	}
	resp := &SearchResponse{Answer: out.Answer, Cost: out.Usage.Credits}
	for _, x := range out.Results {
		resp.Results = append(resp.Results, Result{Title: clean(x.Title, 300), URL: x.URL,
			Snippet: clean(x.Content, r.SnippetChars), Published: normDate(x.PublishedDate), Score: x.Score})
	}
	return resp, nil
}

func (t *Tavily) Extract(ctx context.Context, key string, r ExtractRequest) (*ExtractResponse, error) {
	body := map[string]any{"urls": r.URLs, "format": "markdown", "include_usage": true}
	if r.Depth == "advanced" {
		body["extract_depth"] = "advanced"
	}
	if r.Query != "" {
		body["query"] = r.Query
	}
	var out struct {
		Results []struct {
			URL           string `json:"url"`
			RawContent    string `json:"raw_content"`
			Title         string `json:"title"`
			PublishedDate string `json:"published_date"`
		} `json:"results"`
		Failed []struct {
			URL   string `json:"url"`
			Error string `json:"error"`
		} `json:"failed_results"`
		Usage struct {
			Credits float64 `json:"credits"`
		} `json:"usage"`
	}
	if err := t.h.do(ctx, call{provider: "tavily", method: "POST", url: t.base() + "/extract", key: key,
		headers: t.auth(key), body: body}, &out); err != nil {
		return nil, err
	}
	resp := &ExtractResponse{Cost: out.Usage.Credits}
	for _, x := range out.Results {
		resp.Pages = append(resp.Pages, Page{URL: x.URL, Title: x.Title, Content: x.RawContent, Published: normDate(x.PublishedDate)})
	}
	for _, f := range out.Failed {
		resp.Pages = append(resp.Pages, Page{URL: f.URL, Error: f.Error})
	}
	return resp, nil
}

// Check calls GET /usage, which is free and reports credits.
func (t *Tavily) Check(ctx context.Context, key string) (*Quota, error) {
	var out struct {
		Key struct {
			Usage *float64 `json:"usage"`
			Limit *float64 `json:"limit"`
		} `json:"key"`
		Account struct {
			Plan       string   `json:"current_plan"`
			PlanUsage  *float64 `json:"plan_usage"`
			PlanLimit  *float64 `json:"plan_limit"`
			PaygoUsage *float64 `json:"paygo_usage"`
			PaygoLimit *float64 `json:"paygo_limit"`
		} `json:"account"`
	}
	var raw json.RawMessage
	if err := t.h.do(ctx, call{provider: "tavily", method: "GET", url: t.base() + "/usage", key: key,
		headers: t.auth(key)}, &raw); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errf("tavily", apierr.Transient, "bad usage response")
	}
	q := &Quota{Note: out.Account.Plan}
	// Prefer the tighter of key limit and plan limit.
	if out.Key.Limit != nil && *out.Key.Limit > 0 && out.Key.Usage != nil {
		q.Used, q.Limit = out.Key.Usage, out.Key.Limit
	}
	if out.Account.PlanLimit != nil && *out.Account.PlanLimit > 0 && out.Account.PlanUsage != nil {
		planLeft := *out.Account.PlanLimit - *out.Account.PlanUsage
		if out.Account.PaygoLimit != nil && out.Account.PaygoUsage != nil {
			planLeft += *out.Account.PaygoLimit - *out.Account.PaygoUsage
		}
		if q.Limit == nil || planLeft < *q.Limit-*q.Used {
			used := *out.Account.PlanUsage
			limit := *out.Account.PlanLimit
			if out.Account.PaygoLimit != nil && out.Account.PaygoUsage != nil {
				used += *out.Account.PaygoUsage
				limit += *out.Account.PaygoLimit
			}
			q.Used, q.Limit = &used, &limit
		}
	}
	return q, nil
}
