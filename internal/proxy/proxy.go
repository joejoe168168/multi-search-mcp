// Package proxy exposes provider-compatible endpoints: a client calls
// /tavily/search, /exa/search, /firecrawl/v2/scrape ... exactly as it would
// call the real API, authenticating with its SearchHub key. The request is
// forwarded with a pooled provider key, rotating to another key when one is
// rate-limited, out of credits or invalid.
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/joejoe168168/multi-search-mcp/internal/access"
	"github.com/joejoe168168/multi-search-mcp/internal/apierr"
	"github.com/joejoe168168/multi-search-mcp/internal/config"
	"github.com/joejoe168168/multi-search-mcp/internal/keypool"
	"github.com/joejoe168168/multi-search-mcp/internal/store"
)

// Upstream describes one provider's real API.
type Upstream struct {
	Name     string
	Base     string                          // default API base URL
	SetAuth  func(h http.Header, key string) // how the pooled key is sent
	Keyless  bool                            // may be called without a key
	Classify func(status int, body []byte) apierr.Kind
}

func bearer(h http.Header, key string) { h.Set("Authorization", "Bearer "+key) }

func xAPIKey(h http.Header, key string) { h.Set("x-api-key", key) }

// Upstreams lists the proxied providers by URL prefix.
var Upstreams = map[string]Upstream{
	"tavily":    {Name: "tavily", Base: "https://api.tavily.com", SetAuth: bearer},
	"exa":       {Name: "exa", Base: "https://api.exa.ai", SetAuth: xAPIKey, Classify: exaClassify},
	"firecrawl": {Name: "firecrawl", Base: "https://api.firecrawl.dev", SetAuth: bearer},
	"parallel":  {Name: "parallel", Base: "https://api.parallel.ai", SetAuth: xAPIKey},
	"brave":     {Name: "brave", Base: "https://api.search.brave.com", SetAuth: func(h http.Header, k string) { h.Set("X-Subscription-Token", k) }},
	"jina":      {Name: "jina", Base: "https://r.jina.ai", SetAuth: bearer, Keyless: true},
}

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
	}
	return ""
}

// Handler serves /{provider}/{path...}.
type Handler struct {
	Live   *config.Live
	Pool   *keypool.Pool
	Store  *store.Store
	Access *access.Manager
	// Open reports whether a request without a key is allowed (local, no clients).
	Open func(*http.Request) bool
}

var client = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 180 * time.Second,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	},
}

const (
	maxReqBody  = 25 << 20
	maxRespBody = 100 << 20
)

// headerToken finds the SearchHub key in the header the provider's SDK uses.
func headerToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	for _, h := range []string{"X-Api-Key", "X-Subscription-Token"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			return v
		}
	}
	return ""
}

// takeBodyKey removes the key older Tavily SDKs send as {"api_key": "..."}
// and returns it with the body to forward. Like encoding/json, it matches the
// field name in any case, so no spelling a provider might accept gets through.
// A body that mentions api_key but cannot be checked is refused.
func takeBodyKey(body []byte) (key string, out []byte, err error) {
	if !bytes.Contains(bytes.ToLower(body), []byte("api_key")) {
		return "", body, nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return "", nil, errors.New("request body mentions api_key but is not a JSON object")
	}
	found := false
	for k, v := range m {
		if !strings.EqualFold(k, "api_key") {
			continue
		}
		var s string
		_ = json.Unmarshal(v, &s)
		if found && s != key {
			return "", nil, errors.New("request body has conflicting api_key fields")
		}
		key, found = s, true
		delete(m, k)
	}
	if !found {
		return "", body, nil
	}
	out, err = json.Marshal(m)
	return strings.TrimSpace(key), out, err
}

// notSent reports whether a transport error happened before the request left.
func notSent(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

var dropReq = map[string]bool{"Authorization": true, "X-Api-Key": true, "X-Subscription-Token": true, "Cookie": true,
	"Host": true, "Content-Length": true, "Accept-Encoding": true, "Connection": true, "Origin": true, "Referer": true,
	"X-Forwarded-For": true, "X-Forwarded-Host": true, "X-Forwarded-Proto": true, "X-Real-Ip": true, "Forwarded": true,
	"Te": true, "Upgrade": true, "Proxy-Authorization": true, "Keep-Alive": true, "Transfer-Encoding": true}

var dropResp = map[string]bool{"Connection": true, "Keep-Alive": true, "Transfer-Encoding": true, "Set-Cookie": true,
	"Content-Length": true, "Alt-Svc": true, "Content-Encoding": true}

type attempt struct {
	Provider  string `json:"provider"`
	Key       string `json:"key,omitempty"`
	Status    string `json:"status"`
	Kind      string `json:"kind,omitempty"`
	Message   string `json:"message,omitempty"`
	LatencyMS int64  `json:"latency_ms"`
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"error":%q}`+"\n", msg)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	// Use the escaped path so encoded reserved characters (%2F, %3F, %23)
	// reach the provider as the caller sent them.
	parts := strings.SplitN(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/", 2)
	up, ok := Upstreams[parts[0]]
	if !ok || len(parts) < 2 || parts[1] == "" {
		jsonErr(w, http.StatusNotFound, "unknown endpoint; use /tavily/..., /exa/..., /firecrawl/..., /parallel/..., /brave/... or /jina/...")
		return
	}
	rest := "/" + parts[1]
	if h.Live.Provider(up.Name).Disabled {
		jsonErr(w, http.StatusServiceUnavailable, up.Name+" is disabled on this server")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxReqBody+1))
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "could not read request body")
		return
	}
	if len(body) > maxReqBody {
		jsonErr(w, http.StatusRequestEntityTooLarge, "request body larger than 25 MiB")
		return
	}
	// Never forward the caller's key upstream.
	bodyTok, body, err := takeBodyKey(body)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}

	// --- authenticate the caller ---
	tok := headerToken(r)
	if tok == "" {
		tok = bodyTok
	}
	cl, err := h.Access.Authenticate(tok)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "auth error")
		return
	}
	if cl == nil && (tok != "" || !h.Open(r)) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="searchhub"`)
		jsonErr(w, http.StatusUnauthorized, "invalid or missing SearchHub API key (send it where the provider's own key would go)")
		return
	}
	if err := h.Access.Allow(cl, access.SurfaceProxy, up.Name); err != nil {
		access.WriteDenied(w, err)
		return
	}
	clientName, clientID := "anonymous", int64(0)
	if cl != nil {
		clientName, clientID = cl.Name, cl.ID
	}

	base := up.Base
	override := strings.TrimRight(h.Live.Provider(up.Name).BaseURL, "/")
	if override != "" {
		base = override
	}
	target := base + rest
	if up.Name == "jina" && override == "" { // /jina/s/... -> s.jina.ai, anything else -> r.jina.ai
		if strings.HasPrefix(rest, "/s/") || rest == "/s" {
			target = "https://s.jina.ai" + strings.TrimPrefix(rest, "/s")
		} else if strings.HasPrefix(rest, "/r/") {
			target = "https://r.jina.ai" + strings.TrimPrefix(rest, "/r")
		}
	}
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}

	// --- job affinity: a job is polled with the key that created it, and
	// only by the client that created it ---
	var pinned int64
	for _, seg := range strings.Split(rest, "/") {
		if len(seg) >= 8 {
			if id, owner, ok := h.Store.JobKey(up.Name, seg); ok {
				if owner != clientID {
					jsonErr(w, http.StatusNotFound, "job not found")
					return
				}
				pinned = id
				break
			}
		}
	}

	set := h.Live.Get()
	idempotent := r.Method == http.MethodGet || r.Method == http.MethodHead
	tried := map[int64]bool{}
	var atts []attempt
	transient := 0
	var final *http.Response // successful response, body not yet read
	var lease *keypool.Lease // the lease that produced final
	var errResp *http.Response
	var errBody []byte
	var netErr *apierr.Error // set when the last attempt failed in transport
	op := "proxy" + firstSeg(rest)

	for i := 0; i < set.Search.MaxKeyAttempts; i++ {
		var l *keypool.Lease
		var err error
		if pinned != 0 {
			l, err = h.Pool.AcquireID(up.Name, pinned)
		} else {
			l, err = h.Pool.Acquire(up.Name, tried, up.Keyless)
		}
		if err != nil {
			if errResp == nil && netErr == nil {
				atts = append(atts, attempt{Provider: up.Name, Status: "skipped", Kind: "no_key", Message: err.Error()})
				h.log(r, clientName, up.Name, rest, body, "error", start, atts)
				jsonErr(w, http.StatusServiceUnavailable, "searchhub: "+err.Error())
				return
			}
			break // reply with the last upstream error
		}
		t0 := time.Now()
		resp, err := h.forward(r.Context(), r, up, target, body, l.Secret)
		a := attempt{Provider: up.Name, Key: l.Name(), LatencyMS: time.Since(t0).Milliseconds()}
		if err != nil {
			e := apierr.Network(up.Name, err)
			l.Done(keypool.Result{Op: op, Err: e, Sent: e.Kind != apierr.Canceled})
			a.Status, a.Kind, a.Message = "error", string(e.Kind), e.Message
			atts = append(atts, a)
			if e.Kind == apierr.Canceled {
				return
			}
			netErr, errResp = e, nil
			transient++
			tried[l.KeyID] = true
			// The provider may have received a non-idempotent request (such
			// as creating a paid job); sending it again could run it twice.
			if transient > 1 || pinned != 0 || l.KeyID == 0 || !(idempotent || notSent(err)) {
				break
			}
			continue
		}
		if resp.StatusCode < 400 {
			final, lease = resp, l
			a.Status = "ok"
			atts = append(atts, a)
			break
		}
		// Error: read it to decide whether another key would help.
		eb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		var kind apierr.Kind
		if up.Classify != nil {
			kind = up.Classify(resp.StatusCode, eb)
		}
		if kind == "" {
			kind = apierr.Classify(resp.StatusCode, string(eb))
		}
		ae := &apierr.Error{Provider: up.Name, Status: resp.StatusCode, Kind: kind, Message: trunc(redact(string(eb), l.Secret), 300),
			RetryAfter: apierr.RetryAfter(resp.Header)}
		l.Done(keypool.Result{Op: op, Err: ae, Sent: true})
		a.Status, a.Kind, a.Message = "error", string(kind), fmt.Sprintf("HTTP %d: %s", resp.StatusCode, ae.Message)
		atts = append(atts, a)
		tried[l.KeyID] = true
		errResp, errBody, netErr = resp, []byte(redact(string(eb), l.Secret)), nil
		if pinned != 0 {
			break
		}
		if kind.KeyProblem() {
			continue
		}
		if kind == apierr.Transient && transient == 0 {
			transient++
			continue
		}
		break
	}

	if final == nil {
		h.log(r, clientName, up.Name, rest, body, "error", start, atts)
		if netErr != nil {
			jsonErr(w, http.StatusBadGateway, "searchhub: upstream "+netErr.Message)
			return
		}
		// Upstream error (already consumed): pass it through.
		copyHeaders(w.Header(), errResp.Header)
		w.WriteHeader(errResp.StatusCode)
		w.Write(errBody)
		return
	}

	// Success: stream the response back.
	defer final.Body.Close()
	ct := final.Header.Get("Content-Type")
	streaming := strings.Contains(ct, "event-stream") || strings.Contains(ct, "ndjson") || strings.Contains(ct, "octet-stream")
	if !streaming {
		rb, err := io.ReadAll(io.LimitReader(final.Body, maxRespBody+1))
		if err == nil && len(rb) > maxRespBody {
			err = errors.New("response larger than 100 MiB")
		}
		if err != nil {
			lease.Done(keypool.Result{Op: op, Err: apierr.Network(up.Name, err), Sent: true})
			h.log(r, clientName, up.Name, rest, body, "error", start, atts)
			jsonErr(w, http.StatusBadGateway, "searchhub: error reading upstream response: "+err.Error())
			return
		}
		if r.Method == http.MethodPost {
			for _, id := range jobIDs(rb) {
				if err := h.Store.SaveJobKey(up.Name, id, lease.KeyID, clientID); err != nil {
					slog.Warn("save job key", "err", err)
				}
			}
		}
		lease.Done(keypool.Result{Op: op, Sent: true, Results: countResults(rb), Cost: cost(up.Name, rb)})
		copyHeaders(w.Header(), final.Header)
		w.WriteHeader(final.StatusCode)
		w.Write(rb)
	} else {
		copyHeaders(w.Header(), final.Header)
		w.WriteHeader(final.StatusCode)
		flusher, _ := w.(http.Flusher)
		buf := make([]byte, 32<<10)
		for {
			n, err := final.Body.Read(buf)
			if n > 0 {
				w.Write(buf[:n])
				if flusher != nil {
					flusher.Flush()
				}
			}
			if err != nil {
				break
			}
		}
		lease.Done(keypool.Result{Op: op, Sent: true})
	}
	h.log(r, clientName, up.Name, rest, body, "ok", start, atts)
}

func (h *Handler) forward(ctx context.Context, in *http.Request, up Upstream, target string, body []byte, key string) (*http.Response, error) {
	var rd io.Reader
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, in.Method, target, rd)
	if err != nil {
		return nil, err
	}
	for k, vs := range in.Header {
		ck := http.CanonicalHeaderKey(k)
		if dropReq[ck] || strings.HasPrefix(ck, "Cf-") || strings.HasPrefix(ck, "X-Searchhub") {
			continue
		}
		for _, v := range vs {
			req.Header.Add(ck, v)
		}
	}
	if key != "" {
		up.SetAuth(req.Header, key)
	}
	return client.Do(req)
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		if dropResp[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
	dst.Set("X-Searchhub-Proxy", "1")
}

func firstSeg(p string) string {
	p = strings.Trim(p, "/")
	segs := strings.Split(p, "/")
	// skip version segments like v1, v2, v1beta
	for _, s := range segs {
		if len(s) >= 2 && s[0] == 'v' && s[1] >= '0' && s[1] <= '9' {
			continue
		}
		if s != "" {
			return ":" + s
		}
	}
	return ""
}

// jobIDs finds identifiers of async jobs in a JSON response.
func jobIDs(b []byte) []string {
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	var out []string
	for _, k := range []string{"id", "jobId", "job_id", "task_id", "taskId", "run_id", "runId", "research_id", "researchId", "request_id", "requestId"} {
		if v, ok := m[k].(string); ok && len(v) >= 8 && len(v) <= 200 {
			out = append(out, v)
		}
	}
	return out
}

func countResults(b []byte) int {
	var m struct {
		Results []json.RawMessage `json:"results"`
		Data    json.RawMessage   `json:"data"`
		Web     struct {
			Results []json.RawMessage `json:"results"`
		} `json:"web"`
	}
	if json.Unmarshal(b, &m) != nil {
		return 0
	}
	if n := len(m.Results); n > 0 {
		return n
	}
	if n := len(m.Web.Results); n > 0 {
		return n
	}
	var arr []json.RawMessage
	if json.Unmarshal(m.Data, &arr) == nil {
		return len(arr)
	}
	return 0
}

func cost(provider string, b []byte) float64 {
	switch provider {
	case "tavily":
		var m struct {
			Usage struct {
				Credits float64 `json:"credits"`
			} `json:"usage"`
		}
		_ = json.Unmarshal(b, &m)
		return m.Usage.Credits
	case "exa":
		var m struct {
			Cost struct {
				Total float64 `json:"total"`
			} `json:"costDollars"`
		}
		_ = json.Unmarshal(b, &m)
		return m.Cost.Total
	}
	return 0
}

func redact(s, key string) string {
	if key != "" && len(key) >= 6 {
		s = strings.ReplaceAll(s, key, "[REDACTED]")
	}
	return s
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func (h *Handler) log(r *http.Request, client, provider, path string, body []byte, status string, start time.Time, atts []attempt) {
	q := ""
	if h.Live.Get().LogQueries {
		var m map[string]any
		if json.Unmarshal(body, &m) == nil {
			for _, k := range []string{"query", "q", "objective", "url", "urls", "search_queries"} {
				if v, ok := m[k]; ok {
					q = trunc(fmt.Sprint(v), 300)
					break
				}
			}
		}
		if q == "" {
			q = r.URL.Query().Get("q")
		}
		if q == "" {
			q = r.Method + " " + path
		}
	}
	detail, _ := json.Marshal(atts)
	err := h.Store.LogRequest(store.Request{TS: time.Now(), Client: client, Tool: "api/" + provider + firstSeg(path), Query: q,
		Strategy: "proxy", Providers: provider, Status: status, LatencyMS: time.Since(start).Milliseconds(), Detail: string(detail)})
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("log request", "err", err)
	}
}
