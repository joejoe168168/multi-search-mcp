// Package access authenticates clients (people and agents using this server)
// and enforces their permissions, rate limits and quotas.
package access

import (
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/joejoe168168/multi-search-mcp/internal/store"
)

// Surfaces a client can be allowed to use.
const (
	SurfaceMCP   = "mcp"
	SurfaceProxy = "proxy"
)

// Denied explains why a request was refused.
type Denied struct {
	Status     int // 401, 403 or 429
	Reason     string
	RetryAfter time.Duration
}

func (d *Denied) Error() string { return d.Reason }

type bucket struct {
	tokens float64
	last   time.Time
}

// Manager is safe for concurrent use.
type Manager struct {
	st      *store.Store
	mu      sync.Mutex
	buckets map[int64]*bucket
	day     map[int64]int
	month   map[int64]int
	dayStr  string
	monStr  string
	byID    map[int64]cached
	gen     uint64 // bumped by Invalidate
}

type cached struct {
	c  store.Client
	at time.Time
}

func New(st *store.Store) (*Manager, error) {
	m := &Manager{st: st, buckets: map[int64]*bucket{}, byID: map[int64]cached{}}
	return m, m.loadCounts(time.Now())
}

func (m *Manager) loadCounts(now time.Time) error {
	d, mo := store.Day(now), now.Format("2006-01")
	day, err := m.st.ClientCalls(d)
	if err != nil {
		return err
	}
	month, err := m.st.ClientCalls(mo + "-01")
	if err != nil {
		return err
	}
	m.day, m.month, m.dayStr, m.monStr = day, month, d, mo
	return nil
}

// Invalidate drops cached client records after an admin edit.
func (m *Manager) Invalidate() {
	m.mu.Lock()
	m.byID = map[int64]cached{}
	m.gen++
	m.mu.Unlock()
}

// remember caches a client read from the database, unless an admin edit
// invalidated the cache after the read started (gen is m.gen from before it).
func (m *Manager) remember(c *store.Client, gen uint64) {
	m.mu.Lock()
	if m.gen == gen {
		m.byID[c.ID] = cached{c: *c, at: time.Now()}
	}
	m.mu.Unlock()
}

func (m *Manager) generation() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gen
}

// Authenticate resolves a bearer token. It returns (nil, nil) for an unknown token.
func (m *Manager) Authenticate(token string) (*store.Client, error) {
	if token == "" {
		return nil, nil
	}
	gen := m.generation()
	c, err := m.st.ClientByToken(token)
	if err != nil || c == nil {
		return nil, err
	}
	m.remember(c, gen)
	return c, nil
}

// Get returns a client by id, cached for a few seconds.
func (m *Manager) Get(id int64) (*store.Client, error) {
	m.mu.Lock()
	if e, ok := m.byID[id]; ok && time.Since(e.at) < 10*time.Second {
		m.mu.Unlock()
		c := e.c
		return &c, nil
	}
	gen := m.gen
	m.mu.Unlock()
	c, err := m.st.ClientByID(id)
	if err != nil || c == nil {
		return c, err
	}
	m.remember(c, gen)
	return c, nil
}

// Check applies the static rules (enabled, not expired, surface and provider
// allowed) without counting anything.
func Check(c *store.Client, surface, provider string) error {
	if c == nil {
		return nil
	}
	now := time.Now()
	switch {
	case c.Disabled:
		return &Denied{Status: http.StatusForbidden, Reason: "this API key is disabled"}
	case !c.ExpiresAt.IsZero() && now.After(c.ExpiresAt):
		return &Denied{Status: http.StatusForbidden, Reason: "this API key expired on " + c.ExpiresAt.Format("2006-01-02")}
	case surface == SurfaceMCP && !c.AllowMCP:
		return &Denied{Status: http.StatusForbidden, Reason: "this API key may not use the MCP endpoint"}
	case surface == SurfaceProxy && !c.AllowProxy:
		return &Denied{Status: http.StatusForbidden, Reason: "this API key may not use the provider-compatible endpoints"}
	case provider != "" && !ProviderAllowed(c, provider):
		return &Denied{Status: http.StatusForbidden, Reason: fmt.Sprintf("this API key may not use %s (allowed: %s)", provider, strings.Join(c.Providers, ", "))}
	}
	return nil
}

// Allow checks one request and, if allowed, counts it against the client's
// rate limit and quotas. provider may be "" when the request is not tied to
// one provider.
func (m *Manager) Allow(c *store.Client, surface, provider string) error {
	if c == nil {
		return nil // anonymous local access: no limits
	}
	if err := Check(c, surface, provider); err != nil {
		return err
	}
	now := time.Now()

	m.mu.Lock()
	if store.Day(now) != m.dayStr {
		if err := m.loadCounts(now); err != nil {
			slog.Error("reload client counters", "err", err)
		}
	}
	if c.Daily > 0 && m.day[c.ID] >= c.Daily {
		m.mu.Unlock()
		tomorrow := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
		return &Denied{Status: http.StatusTooManyRequests, Reason: fmt.Sprintf("daily limit of %d requests reached", c.Daily), RetryAfter: tomorrow.Sub(now)}
	}
	if c.Monthly > 0 && m.month[c.ID] >= c.Monthly {
		m.mu.Unlock()
		next := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, now.Location())
		return &Denied{Status: http.StatusTooManyRequests, Reason: fmt.Sprintf("monthly limit of %d requests reached", c.Monthly), RetryAfter: next.Sub(now)}
	}
	if c.RPM > 0 {
		b := m.buckets[c.ID]
		rate := float64(c.RPM) / 60 // tokens per second
		if b == nil {
			b = &bucket{tokens: float64(c.RPM), last: now}
			m.buckets[c.ID] = b
		}
		b.tokens = math.Min(float64(c.RPM), b.tokens+now.Sub(b.last).Seconds()*rate)
		b.last = now
		if b.tokens < 1 {
			wait := time.Duration((1 - b.tokens) / rate * float64(time.Second))
			m.mu.Unlock()
			return &Denied{Status: http.StatusTooManyRequests, Reason: fmt.Sprintf("rate limit of %d requests per minute exceeded", c.RPM), RetryAfter: wait}
		}
		b.tokens--
	}
	// Persist under the lock, with the admission time, so a day rollover
	// cannot reload the counters between admitting and recording.
	if err := m.st.TouchClient(c.ID, now); err != nil {
		if c.RPM > 0 {
			m.buckets[c.ID].tokens++
		}
		m.mu.Unlock()
		slog.Error("count client request", "err", err)
		return &Denied{Status: http.StatusInternalServerError, Reason: "could not record usage; try again"}
	}
	m.day[c.ID]++
	m.month[c.ID]++
	m.mu.Unlock()
	return nil
}

// ProviderAllowed reports whether the client may use a provider.
func ProviderAllowed(c *store.Client, provider string) bool {
	if c == nil || len(c.Providers) == 0 {
		return true
	}
	for _, p := range c.Providers {
		if p == provider {
			return true
		}
	}
	return false
}

// Usage returns today's and this month's request counts for a client.
func (m *Manager) Usage(id int64) (day, month int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if store.Day(time.Now()) != m.dayStr {
		_ = m.loadCounts(time.Now())
	}
	return m.day[id], m.month[id]
}

// WriteDenied sends an HTTP error for a refused request.
func WriteDenied(w http.ResponseWriter, err error) {
	d, ok := err.(*Denied)
	if !ok {
		d = &Denied{Status: http.StatusInternalServerError, Reason: err.Error()}
	}
	if d.RetryAfter > 0 {
		w.Header().Set("Retry-After", fmt.Sprint(int(math.Ceil(d.RetryAfter.Seconds()))))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(d.Status)
	fmt.Fprintf(w, `{"error":%q}`+"\n", d.Reason)
}
