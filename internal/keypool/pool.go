// Package keypool rotates many API keys per provider, benches keys that are
// rate-limited, out of credits or invalid, and remembers that across restarts.
package keypool

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/joejoe168168/multi-search-mcp/internal/apierr"
	"github.com/joejoe168168/multi-search-mcp/internal/config"
	"github.com/joejoe168168/multi-search-mcp/internal/store"
)

// Key statuses shown in the UI.
const (
	StatusActive    = "active"
	StatusRate      = "rate_limited"
	StatusExhausted = "exhausted"
	StatusInvalid   = "invalid"
	StatusDisabled  = "disabled"
)

type key struct {
	row       store.KeyRow
	inflight  int
	day       int       // calls today (reserved + done)
	month     int       // calls this month
	benchedAt time.Time // when a key problem last set the cooldown

	ver      uint64     // bumped on each state change under Pool.mu
	saveMu   sync.Mutex // orders writes of state snapshots
	savedVer uint64
}

// snapshot returns the key's state to persist with save. Call with Pool.mu held.
func (k *key) snapshot() (store.KeyRow, uint64) {
	k.ver++
	return k.row, k.ver
}

// save persists a snapshot unless a newer one was already written.
func (p *Pool) save(k *key, row store.KeyRow, ver uint64) error {
	k.saveMu.Lock()
	defer k.saveMu.Unlock()
	if ver <= k.savedVer {
		return nil
	}
	if err := p.st.SaveKeyState(&row); err != nil {
		return err
	}
	k.savedVer = ver
	return nil
}

// Pool is safe for concurrent use.
type Pool struct {
	mu      sync.Mutex
	st      *store.Store
	live    *config.Live
	keys    map[string][]*key // provider -> keys ordered by id
	cursor  map[string]int
	dayStr  string
	monStr  string
	breaker map[string]*breaker // provider|op
}

type breaker struct {
	fails     int
	openUntil time.Time
}

func New(st *store.Store, live *config.Live) (*Pool, error) {
	p := &Pool{st: st, live: live, cursor: map[string]int{}, breaker: map[string]*breaker{}}
	return p, p.Reload()
}

// Reload re-reads keys from the database. Keys that already exist keep their
// in-memory object, state and counters, so open leases still complete on them.
func (p *Pool) Reload() error {
	rows, err := p.st.ListKeys()
	if err != nil {
		return err
	}
	now := time.Now()
	dayStr, monStr := store.Day(now), now.Format("2006-01")
	dayCounts, err := p.st.KeyCounts(dayStr)
	if err != nil {
		return err
	}
	monCounts, err := p.st.KeyCounts(monStr + "-01")
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.keys == nil {
		p.dayStr, p.monStr = dayStr, monStr
	}
	p.rollPeriods(now)
	old := map[int64]*key{}
	for _, ks := range p.keys {
		for _, k := range ks {
			old[k.row.ID] = k
		}
	}
	p.keys = map[string][]*key{}
	for _, r := range rows {
		k, ok := old[r.ID]
		if ok {
			k.row.Label, k.row.Source, k.row.Enabled = r.Label, r.Source, r.Enabled
			k.row.DailyLimit, k.row.MonthlyLimit = r.DailyLimit, r.MonthlyLimit
		} else {
			k = &key{row: r, day: dayCounts[r.ID], month: monCounts[r.ID]}
		}
		p.keys[r.Provider] = append(p.keys[r.Provider], k)
	}
	return nil
}

// Add inserts keys for a provider. It returns how many were new.
func (p *Pool) Add(provider string, secrets []string, label, source string) (added, dup int, err error) {
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		_, isNew, err := p.st.InsertKey(provider, s, label, source)
		if err != nil {
			return added, dup, err
		}
		if isNew {
			added++
		} else {
			dup++
		}
	}
	return added, dup, p.Reload()
}

func (p *Pool) Delete(id int64) error {
	if err := p.st.DeleteKey(id); err != nil {
		return err
	}
	return p.Reload()
}

// Update changes label, enabled flag and per-key limits.
func (p *Pool) Update(id int64, label string, enabled bool, daily, monthly int) error {
	if err := p.st.UpdateKeyMeta(id, label, enabled, daily, monthly); err != nil {
		return err
	}
	return p.Reload()
}

// ResetCooldown makes a benched key usable again.
func (p *Pool) ResetCooldown(id int64) error {
	p.mu.Lock()
	k := p.find(id)
	if k == nil {
		p.mu.Unlock()
		return errors.New("key not found")
	}
	k.row.Status, k.row.StatusReason, k.row.CooldownUntil, k.row.ConsecutiveFailures = StatusActive, "", time.Time{}, 0
	row, ver := k.snapshot()
	p.mu.Unlock()
	return p.save(k, row, ver)
}

// ResetProvider clears every cooldown of a provider and its circuit breaker.
func (p *Pool) ResetProvider(provider string) error {
	p.mu.Lock()
	type snap struct {
		k   *key
		row store.KeyRow
		ver uint64
	}
	var snaps []snap
	for _, k := range p.keys[provider] {
		k.row.Status, k.row.StatusReason, k.row.CooldownUntil, k.row.ConsecutiveFailures = StatusActive, "", time.Time{}, 0
		row, ver := k.snapshot()
		snaps = append(snaps, snap{k, row, ver})
	}
	for bk := range p.breaker {
		if strings.HasPrefix(bk, provider+"|") {
			delete(p.breaker, bk)
		}
	}
	p.mu.Unlock()
	for _, sn := range snaps {
		if err := p.save(sn.k, sn.row, sn.ver); err != nil {
			return err
		}
	}
	return nil
}

func (p *Pool) find(id int64) *key {
	for _, ks := range p.keys {
		for _, k := range ks {
			if k.row.ID == id {
				return k
			}
		}
	}
	return nil
}

// Secret returns the raw key (used by the admin "test key" action).
func (p *Pool) Secret(id int64) (provider, secret string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if k := p.find(id); k != nil {
		return k.row.Provider, k.row.Secret, true
	}
	return "", "", false
}

func (p *Pool) rollPeriods(now time.Time) {
	d, m := store.Day(now), now.Format("2006-01")
	if d != p.dayStr {
		for _, ks := range p.keys {
			for _, k := range ks {
				k.day = 0
				if m != p.monStr {
					k.month = 0
				}
			}
		}
		p.dayStr, p.monStr = d, m
	}
}

// limits returns the effective per-key limits.
func (p *Pool) limits(k *key) (daily, monthly int) {
	ps := p.live.Provider(k.row.Provider)
	daily, monthly = ps.DailyLimit, ps.MonthlyLimit
	if k.row.DailyLimit > 0 {
		daily = k.row.DailyLimit
	}
	if k.row.MonthlyLimit > 0 {
		monthly = k.row.MonthlyLimit
	}
	return
}

// usable reports whether a key can take a request now, and if not, why.
func (p *Pool) usable(k *key, now time.Time) (bool, string) {
	if !k.row.Enabled {
		return false, StatusDisabled
	}
	if now.Before(k.row.CooldownUntil) {
		return false, k.row.Status
	}
	if k.row.QuotaLimit != nil && k.row.QuotaUsed != nil && *k.row.QuotaLimit > 0 && *k.row.QuotaUsed >= *k.row.QuotaLimit &&
		now.Sub(k.row.QuotaCheckedAt) < 6*time.Hour {
		return false, StatusExhausted
	}
	daily, monthly := p.limits(k)
	if daily > 0 && k.day+k.inflight >= daily {
		return false, "daily_cap"
	}
	if monthly > 0 && k.month+k.inflight >= monthly {
		return false, "monthly_cap"
	}
	return true, ""
}

// Lease is a key handed out for one request. Call Done exactly once.
type Lease struct {
	p        *Pool
	k        *key
	Provider string
	KeyID    int64  // 0 for keyless calls
	Secret   string // "" for keyless calls
	Label    string
	Index    int // 1-based position among the provider's keys
	Total    int
	start    time.Time
	done     bool
}

// ErrNoKey explains why no key is available.
type ErrNoKey struct {
	Provider   string
	Reason     string
	RecoversIn time.Duration
}

func (e *ErrNoKey) Error() string {
	if e.RecoversIn > 0 {
		return fmt.Sprintf("%s: no usable key (%s; earliest recovers in %s)", e.Provider, e.Reason, roundDur(e.RecoversIn))
	}
	return fmt.Sprintf("%s: no usable key (%s)", e.Provider, e.Reason)
}

func roundDur(d time.Duration) string {
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%.1fh", d.Hours())
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d.Minutes()+0.5))
	default:
		return fmt.Sprintf("%ds", int(d.Seconds()+0.5))
	}
}

// HasKeys reports whether any key (usable or not) exists for the provider.
func (p *Pool) HasKeys(provider string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.keys[provider]) > 0
}

// UsableCount returns how many keys could take a request right now.
func (p *Pool) UsableCount(provider string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.rollPeriods(now)
	n := 0
	for _, k := range p.keys[provider] {
		if ok, _ := p.usable(k, now); ok {
			n++
		}
	}
	return n
}

// Acquire picks a key for provider, skipping ids in exclude. keyOptional
// providers get a keyless lease when they have no keys configured.
func (p *Pool) Acquire(provider string, exclude map[int64]bool, keyOptional bool) (*Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.rollPeriods(now)
	ks := p.keys[provider]
	if len(ks) == 0 {
		if keyOptional {
			return &Lease{p: p, Provider: provider, start: now}, nil
		}
		return nil, &ErrNoKey{Provider: provider, Reason: "no keys configured"}
	}
	type cand struct {
		k   *key
		idx int
		off int
	}
	var cands []cand
	reasons := map[string]int{}
	var earliest time.Time
	n := len(ks)
	start := p.cursor[provider] % n
	for i, k := range ks {
		if exclude[k.row.ID] {
			continue
		}
		ok, why := p.usable(k, now)
		if !ok {
			reasons[why]++
			if !k.row.CooldownUntil.IsZero() && k.row.CooldownUntil.After(now) && (earliest.IsZero() || k.row.CooldownUntil.Before(earliest)) {
				earliest = k.row.CooldownUntil
			}
			continue
		}
		cands = append(cands, cand{k: k, idx: i, off: (i - start + n) % n})
	}
	if len(cands) == 0 {
		if len(exclude) > 0 && len(reasons) == 0 {
			return nil, &ErrNoKey{Provider: provider, Reason: "all keys already tried"}
		}
		var parts []string
		for why, c := range reasons {
			parts = append(parts, fmt.Sprintf("%d %s", c, why))
		}
		if len(exclude) > 0 {
			parts = append(parts, fmt.Sprintf("%d already tried", len(exclude)))
		}
		sort.Strings(parts)
		var in time.Duration
		if !earliest.IsZero() {
			in = time.Until(earliest)
		}
		return nil, &ErrNoKey{Provider: provider, Reason: strings.Join(parts, ", "), RecoversIn: in}
	}
	strategy := p.live.Provider(provider).KeyStrategy
	sort.SliceStable(cands, func(a, b int) bool {
		ca, cb := cands[a], cands[b]
		switch strategy {
		case "fill_first":
			return ca.idx < cb.idx
		case "least_used":
			ua, ub := ca.k.day+ca.k.inflight, cb.k.day+cb.k.inflight
			if ua != ub {
				return ua < ub
			}
			return ca.off < cb.off
		default: // round_robin: least busy first, then rotation order
			if ca.k.inflight != cb.k.inflight {
				return ca.k.inflight < cb.k.inflight
			}
			return ca.off < cb.off
		}
	})
	c := cands[0]
	p.cursor[provider] = c.idx + 1
	c.k.inflight++
	return &Lease{p: p, k: c.k, Provider: provider, KeyID: c.k.row.ID, Secret: c.k.row.Secret, Label: c.k.row.Label,
		Index: c.idx + 1, Total: n, start: now}, nil
}

// AcquireID leases one specific key, even if it is benched, unless an admin
// disabled it. It is used for polling async jobs, which only the key that
// created them can see.
func (p *Pool) AcquireID(provider string, id int64) (*Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, k := range p.keys[provider] {
		if k.row.ID == id {
			if !k.row.Enabled {
				return nil, &ErrNoKey{Provider: provider, Reason: "the key that created this job is disabled"}
			}
			k.inflight++
			return &Lease{p: p, k: k, Provider: provider, KeyID: id, Secret: k.row.Secret, Label: k.row.Label,
				Index: i + 1, Total: len(p.keys[provider]), start: time.Now()}, nil
		}
	}
	return nil, &ErrNoKey{Provider: provider, Reason: "the key that created this job was deleted"}
}

// Name is a short display name for the key used ("key 2/5 (work)").
func (l *Lease) Name() string {
	if l.KeyID == 0 {
		return "no key"
	}
	if l.Label != "" {
		return fmt.Sprintf("key %d/%d %q", l.Index, l.Total, l.Label)
	}
	return fmt.Sprintf("key %d/%d", l.Index, l.Total)
}

// Result describes what happened with a lease.
type Result struct {
	Op      string
	Err     error
	Results int
	Cost    float64
	Sent    bool // false if the request never left (e.g. canceled before send)
}

// Done records the outcome, benches the key if needed and persists state.
func (l *Lease) Done(r Result) {
	if l.done {
		return
	}
	l.done = true
	p := l.p
	latency := time.Since(l.start)
	kind := apierr.KindOf(r.Err)
	if kind == apierr.Canceled {
		r.Sent = false
	}
	var row store.KeyRow
	var ver uint64
	p.mu.Lock()
	if l.k != nil {
		k := l.k
		k.inflight--
		now := time.Now()
		if r.Sent {
			k.day++
			k.month++
			k.row.LastUsedAt = now
		}
		pol := p.live.Get().KeyPolicy
		switch {
		case r.Err == nil:
			k.row.LastOKAt = now
			// A success that started before the key was last benched says
			// nothing about the newer failure, so it keeps the cooldown.
			if !k.benchedAt.After(l.start) {
				k.row.Status, k.row.StatusReason, k.row.ConsecutiveFailures = StatusActive, "", 0
				if k.row.CooldownUntil.After(now) { // succeeded anyway; trust it
					k.row.CooldownUntil = time.Time{}
				}
			}
		case kind.KeyProblem():
			var ra time.Duration
			msg := r.Err.Error()
			var ae *apierr.Error
			if errors.As(r.Err, &ae) {
				ra, msg = ae.RetryAfter, ae.Message
			}
			k.row.ConsecutiveFailures++
			k.row.LastError = trunc(msg, 300)
			var d time.Duration
			switch kind {
			case apierr.Rate:
				k.row.Status = StatusRate
				d = pol.RateLimitCooldown.D()
				// Back off harder on repeated rate limits.
				if k.row.ConsecutiveFailures > 1 {
					d = time.Duration(float64(d) * math.Min(16, math.Pow(2, float64(k.row.ConsecutiveFailures-1))))
				}
				if ra > d {
					d = ra
				}
			case apierr.Quota:
				k.row.Status = StatusExhausted
				d = pol.QuotaCooldown.D()
				if ra > 0 {
					d = ra
				}
			case apierr.Invalid:
				k.row.Status = StatusInvalid
				d = pol.InvalidCooldown.D()
			}
			k.row.StatusReason = trunc(msg, 160)
			if until := now.Add(d); until.After(k.row.CooldownUntil) { // only ever extend
				k.row.CooldownUntil = until
			}
			k.benchedAt = now
			slog.Warn("key benched", "provider", l.Provider, "key", l.Name(), "kind", kind, "for", roundDur(d))
		default:
			// Transient / bad request: the key is fine.
			k.row.LastError = trunc(r.Err.Error(), 300)
		}
		row, ver = k.snapshot()
	}
	// Circuit breaker on transient provider failures.
	bk := l.Provider + "|" + r.Op
	b := p.breaker[bk]
	if b == nil {
		b = &breaker{}
		p.breaker[bk] = b
	}
	if kind == apierr.Transient {
		b.fails++
		pol := p.live.Get().KeyPolicy
		if b.fails >= pol.BreakerThreshold {
			b.openUntil = time.Now().Add(pol.BreakerCooldown.D())
			slog.Warn("provider circuit open", "provider", l.Provider, "op", r.Op, "for", pol.BreakerCooldown.D())
		}
	} else if r.Err == nil {
		b.fails, b.openUntil = 0, time.Time{}
	}
	p.mu.Unlock()

	if l.k != nil {
		if err := p.save(l.k, row, ver); err != nil {
			slog.Error("save key state", "err", err)
		}
	}
	if r.Sent {
		if err := p.st.RecordUsage(store.UsageEvent{Provider: l.Provider, KeyID: l.KeyID, Op: r.Op, OK: r.Err == nil,
			Results: r.Results, Cost: r.Cost, Latency: latency}); err != nil {
			slog.Error("record usage", "err", err)
		}
	}
}

// BreakerOpen reports whether provider/op is temporarily skipped.
func (p *Pool) BreakerOpen(provider, op string) (bool, time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.breaker[provider+"|"+op]
	if b == nil || b.openUntil.IsZero() {
		return false, 0
	}
	if d := time.Until(b.openUntil); d > 0 {
		return true, d
	}
	// Half-open: let one request through.
	b.openUntil = time.Time{}
	b.fails = p.live.Get().KeyPolicy.BreakerThreshold - 1
	return false, 0
}

// SetQuota stores credit usage reported by a provider's usage API.
func (p *Pool) SetQuota(id int64, used, limit *float64) {
	p.mu.Lock()
	k := p.find(id)
	if k == nil {
		p.mu.Unlock()
		return
	}
	now := time.Now()
	k.row.QuotaUsed, k.row.QuotaLimit, k.row.QuotaCheckedAt = used, limit, now
	if used != nil && limit != nil && *limit > 0 {
		if *used < *limit && k.row.Status == StatusExhausted {
			// Credits are back (new month / top-up).
			k.row.Status, k.row.StatusReason, k.row.CooldownUntil = StatusActive, "", time.Time{}
		}
	}
	row, ver := k.snapshot()
	p.mu.Unlock()
	_ = p.save(k, row, ver)
}

// MarkCheck records the result of a manual key test.
func (p *Pool) MarkCheck(id int64, err error) {
	p.mu.Lock()
	k := p.find(id)
	if k == nil {
		p.mu.Unlock()
		return
	}
	now := time.Now()
	if err == nil {
		k.row.Status, k.row.StatusReason, k.row.CooldownUntil, k.row.ConsecutiveFailures = StatusActive, "", time.Time{}, 0
		k.row.LastOKAt = now
	} else {
		kind := apierr.KindOf(err)
		pol := p.live.Get().KeyPolicy
		switch kind {
		case apierr.Invalid:
			k.row.Status, k.row.CooldownUntil = StatusInvalid, now.Add(pol.InvalidCooldown.D())
		case apierr.Quota:
			k.row.Status, k.row.CooldownUntil = StatusExhausted, now.Add(pol.QuotaCooldown.D())
		case apierr.Rate:
			k.row.Status, k.row.CooldownUntil = StatusRate, now.Add(pol.RateLimitCooldown.D())
		}
		k.row.LastError = trunc(err.Error(), 300)
		if kind.KeyProblem() {
			k.row.StatusReason = trunc(err.Error(), 160)
		}
	}
	row, ver := k.snapshot()
	p.mu.Unlock()
	_ = p.save(k, row, ver)
}

// ---------- snapshots for UI / status ----------

type KeyView struct {
	ID            int64     `json:"id"`
	Provider      string    `json:"provider"`
	Masked        string    `json:"masked"`
	Fingerprint   string    `json:"fingerprint"`
	Label         string    `json:"label"`
	Source        string    `json:"source"`
	Enabled       bool      `json:"enabled"`
	Status        string    `json:"status"` // effective status now
	Reason        string    `json:"reason"`
	CooldownUntil time.Time `json:"cooldown_until"`
	CooldownSecs  int       `json:"cooldown_secs"`
	LastUsedAt    time.Time `json:"last_used_at"`
	LastOKAt      time.Time `json:"last_ok_at"`
	LastError     string    `json:"last_error"`
	Inflight      int       `json:"inflight"`
	Today         int       `json:"today"`
	Month         int       `json:"month"`
	DailyLimit    int       `json:"daily_limit"`
	MonthlyLimit  int       `json:"monthly_limit"`
	KeyDaily      int       `json:"key_daily_limit"`
	KeyMonthly    int       `json:"key_monthly_limit"`
	QuotaUsed     *float64  `json:"quota_used"`
	QuotaLimit    *float64  `json:"quota_limit"`
	QuotaChecked  time.Time `json:"quota_checked_at"`
	CreatedAt     time.Time `json:"created_at"`
}

// Mask shows only the ends of a key.
func Mask(s string) string {
	if len(s) <= 10 {
		return strings.Repeat("•", len(s))
	}
	return s[:6] + "…" + s[len(s)-4:]
}

func (p *Pool) Snapshot() []KeyView {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.rollPeriods(now)
	var out []KeyView
	for _, ks := range p.keys {
		for _, k := range ks {
			daily, monthly := p.limits(k)
			v := KeyView{ID: k.row.ID, Provider: k.row.Provider, Masked: Mask(k.row.Secret), Fingerprint: k.row.Fingerprint,
				Label: k.row.Label, Source: k.row.Source, Enabled: k.row.Enabled, Reason: k.row.StatusReason,
				LastUsedAt: k.row.LastUsedAt, LastOKAt: k.row.LastOKAt, LastError: k.row.LastError, Inflight: k.inflight,
				Today: k.day, Month: k.month, DailyLimit: daily, MonthlyLimit: monthly, KeyDaily: k.row.DailyLimit,
				KeyMonthly: k.row.MonthlyLimit, QuotaUsed: k.row.QuotaUsed, QuotaLimit: k.row.QuotaLimit,
				QuotaChecked: k.row.QuotaCheckedAt, CreatedAt: k.row.CreatedAt}
			ok, why := p.usable(k, now)
			switch {
			case ok:
				v.Status = StatusActive
				v.Reason = ""
			case why == StatusDisabled:
				v.Status = StatusDisabled
			default:
				v.Status = why
				if k.row.CooldownUntil.After(now) {
					v.CooldownUntil = k.row.CooldownUntil
					v.CooldownSecs = int(time.Until(k.row.CooldownUntil).Seconds())
				}
			}
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// StatusLine summarises a provider's pool: "3/5 usable (1 rate_limited, 1 exhausted); 42 calls today".
func (p *Pool) StatusLine(provider string) string {
	views := p.Snapshot()
	total, usable, today := 0, 0, 0
	counts := map[string]int{}
	var soonest time.Duration
	for _, v := range views {
		if v.Provider != provider {
			continue
		}
		total++
		today += v.Today
		if v.Status == StatusActive {
			usable++
			continue
		}
		counts[v.Status]++
		if v.CooldownSecs > 0 {
			d := time.Duration(v.CooldownSecs) * time.Second
			if soonest == 0 || d < soonest {
				soonest = d
			}
		}
	}
	if total == 0 {
		return "no keys"
	}
	var parts []string
	for s, c := range counts {
		parts = append(parts, fmt.Sprintf("%d %s", c, s))
	}
	sort.Strings(parts)
	line := fmt.Sprintf("%d/%d usable", usable, total)
	if len(parts) > 0 {
		line += " (" + strings.Join(parts, ", ")
		if soonest > 0 {
			line += fmt.Sprintf("; next recovers in %s", roundDur(soonest))
		}
		line += ")"
	}
	return line + fmt.Sprintf("; %d calls today", today)
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
