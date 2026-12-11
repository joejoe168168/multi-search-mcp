package providers

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/joejoe168168/multi-search-mcp/internal/apierr"
)

// Exa: https://docs.exa.ai/reference/search
type Exa struct{ h *httpc }

func (e *Exa) Info() Info {
	return Info{Name: "exa", Title: "Exa", Search: true, Extract: true, CostUnit: "USD",
		SignupURL: "https://dashboard.exa.ai", KeyHint: "uuid-style key",
		Notes: "Neural search with highlights; strong for research, companies, papers. Billed in dollars per request."}
}

func (e *Exa) base() string { return e.h.baseURL("exa", "https://api.exa.ai") }

// classify uses Exa's error tags, which are more precise than status codes.
func exaClassify(status int, body []byte) apierr.Kind {
	var m struct {
		Tag string `json:"tag"`
	}
	_ = json.Unmarshal(body, &m)
	switch strings.ToUpper(m.Tag) {
	case "INVALID_API_KEY", "TEAM_BLOCKED", "API_KEY_DISABLED":
		return apierr.Invalid
	case "NO_MORE_CREDITS", "API_KEY_BUDGET_EXCEEDED", "TEAM_BUDGET_EXCEEDED", "FEATURE_DISABLED":
		return apierr.Quota
	case "RATE_LIMIT_EXCEEDED":
		return apierr.Rate
	case "SERVICE_OVERLOADED":
		return apierr.Transient
	case "PROHIBITED_CONTENT", "INVALID_REQUEST_BODY", "INVALID_REQUEST":
		return apierr.BadRequest
	}
	return ""
}

type exaResult struct {
	Title         string   `json:"title"`
	URL           string   `json:"url"`
	PublishedDate string   `json:"publishedDate"`
	Author        string   `json:"author"`
	Text          string   `json:"text"`
	Highlights    []string `json:"highlights"`
	Summary       string   `json:"summary"`
	Score         float64  `json:"score"`
}

func (e *Exa) Search(ctx context.Context, key string, r SearchRequest) (*SearchResponse, error) {
	hl := r.SnippetChars * 2
	if hl < 600 {
		hl = 600
	}
	body := map[string]any{
		"query":      r.Query,
		"numResults": clampInt(r.MaxResults, 1, 100),
		"contents":   map[string]any{"highlights": map[string]any{"maxCharacters": hl}},
	}
	switch r.Depth {
	case "fast":
		body["type"] = "fast"
	case "advanced":
		body["type"] = "deep"
	default:
		body["type"] = "auto"
	}
	if r.Topic == "news" {
		body["category"] = "news"
	} else if r.Topic == "finance" {
		body["category"] = "financial report"
	}
	if d := startDate(r); d != "" {
		body["startPublishedDate"] = d + "T00:00:00.000Z"
	}
	if r.EndDate != "" {
		body["endPublishedDate"] = r.EndDate + "T23:59:59.999Z"
	}
	if len(r.IncludeDomains) > 0 {
		body["includeDomains"] = r.IncludeDomains
	}
	if len(r.ExcludeDomains) > 0 {
		body["excludeDomains"] = r.ExcludeDomains
	}
	var out struct {
		Results     []exaResult `json:"results"`
		CostDollars struct {
			Total float64 `json:"total"`
		} `json:"costDollars"`
	}
	if err := e.h.do(ctx, call{provider: "exa", method: "POST", url: e.base() + "/search", key: key,
		headers: map[string]string{"x-api-key": key}, body: body, classify: exaClassify}, &out); err != nil {
		return nil, err
	}
	resp := &SearchResponse{Cost: out.CostDollars.Total}
	for _, x := range out.Results {
		snip := strings.Join(x.Highlights, " … ")
		if snip == "" {
			snip = x.Summary
		}
		if snip == "" {
			snip = x.Text
		}
		resp.Results = append(resp.Results, Result{Title: clean(x.Title, 300), URL: x.URL,
			Snippet: clean(snip, r.SnippetChars), Published: normDate(x.PublishedDate), Score: x.Score})
	}
	return resp, nil
}

func (e *Exa) Extract(ctx context.Context, key string, r ExtractRequest) (*ExtractResponse, error) {
	maxc := r.MaxChars
	if maxc <= 0 {
		maxc = 20000
	}
	body := map[string]any{"urls": r.URLs, "text": map[string]any{"maxCharacters": maxc}}
	var out struct {
		Results  []exaResult `json:"results"`
		Statuses []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  *struct {
				Tag            string `json:"tag"`
				HTTPStatusCode int    `json:"httpStatusCode"`
			} `json:"error"`
		} `json:"statuses"`
		CostDollars struct {
			Total float64 `json:"total"`
		} `json:"costDollars"`
	}
	if err := e.h.do(ctx, call{provider: "exa", method: "POST", url: e.base() + "/contents", key: key,
		headers: map[string]string{"x-api-key": key}, body: body, classify: exaClassify}, &out); err != nil {
		return nil, err
	}
	resp := &ExtractResponse{Cost: out.CostDollars.Total}
	got := map[string]bool{}
	for _, x := range out.Results {
		if strings.TrimSpace(x.Text) == "" {
			continue
		}
		got[x.URL] = true
		resp.Pages = append(resp.Pages, Page{URL: x.URL, Title: x.Title, Content: x.Text, Published: normDate(x.PublishedDate)})
	}
	for _, s := range out.Statuses {
		if s.Status != "success" && !got[s.ID] {
			msg := "fetch failed"
			if s.Error != nil {
				msg = s.Error.Tag
			}
			resp.Pages = append(resp.Pages, Page{URL: s.ID, Error: msg})
		}
	}
	return resp, nil
}

// Check fetches example.com through /contents: the cheapest call that proves the key works.
func (e *Exa) Check(ctx context.Context, key string) (*Quota, error) {
	body := map[string]any{"urls": []string{"https://example.com"}, "text": map[string]any{"maxCharacters": 100}}
	if err := e.h.do(ctx, call{provider: "exa", method: "POST", url: e.base() + "/contents", key: key,
		headers: map[string]string{"x-api-key": key}, body: body, classify: exaClassify}, nil); err != nil {
		return nil, err
	}
	return &Quota{Note: "key works (Exa has no credit API)"}, nil
}
