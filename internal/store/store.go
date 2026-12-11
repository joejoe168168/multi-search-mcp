// Package store persists keys, key state, usage counters, the request log,
// agent client tokens and runtime settings in one SQLite database.
package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS keys (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  provider TEXT NOT NULL,
  secret TEXT NOT NULL,
  fingerprint TEXT NOT NULL UNIQUE,
  label TEXT NOT NULL DEFAULT '',
  source TEXT NOT NULL DEFAULT 'ui',
  enabled INTEGER NOT NULL DEFAULT 1,
  daily_limit INTEGER NOT NULL DEFAULT 0,
  monthly_limit INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  status TEXT NOT NULL DEFAULT 'active',
  status_reason TEXT NOT NULL DEFAULT '',
  cooldown_until INTEGER NOT NULL DEFAULT 0,
  last_used_at INTEGER NOT NULL DEFAULT 0,
  last_ok_at INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  consecutive_failures INTEGER NOT NULL DEFAULT 0,
  quota_used REAL,
  quota_limit REAL,
  quota_checked_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS usage_daily (
  day TEXT NOT NULL,
  provider TEXT NOT NULL,
  key_id INTEGER NOT NULL,
  op TEXT NOT NULL,
  calls INTEGER NOT NULL DEFAULT 0,
  ok INTEGER NOT NULL DEFAULT 0,
  failed INTEGER NOT NULL DEFAULT 0,
  results INTEGER NOT NULL DEFAULT 0,
  cost REAL NOT NULL DEFAULT 0,
  latency_ms INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, provider, key_id, op)
);
CREATE TABLE IF NOT EXISTS requests (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  ts INTEGER NOT NULL,
  client TEXT NOT NULL DEFAULT '',
  tool TEXT NOT NULL,
  query TEXT NOT NULL DEFAULT '',
  strategy TEXT NOT NULL DEFAULT '',
  providers TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL,
  results INTEGER NOT NULL DEFAULT 0,
  latency_ms INTEGER NOT NULL DEFAULT 0,
  cached INTEGER NOT NULL DEFAULT 0,
  detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS requests_ts ON requests(ts);
CREATE TABLE IF NOT EXISTS clients (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  token_hint TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  last_used_at INTEGER NOT NULL DEFAULT 0,
  calls INTEGER NOT NULL DEFAULT 0,
  disabled INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS client_usage (
  day TEXT NOT NULL,
  client_id INTEGER NOT NULL,
  calls INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, client_id)
);
CREATE TABLE IF NOT EXISTS job_keys (
  provider TEXT NOT NULL,
  job_id TEXT NOT NULL,
  key_id INTEGER NOT NULL,
  client_id INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (provider, job_id)
);
CREATE TABLE IF NOT EXISTS settings (
  k TEXT PRIMARY KEY,
  v TEXT NOT NULL
);
`

// Open creates the data directory and database (mode 0600).
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "searchhub.db")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		f.Close()
	}
	_ = os.Chmod(path, 0o600)
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	st := &Store{db: db}
	if err := st.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return st, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Fingerprint identifies a key without storing it in logs.
func Fingerprint(provider, secret string) string {
	h := sha256.Sum256([]byte(provider + "\x00" + secret))
	return hex.EncodeToString(h[:8])
}

// HashToken hashes a client bearer token for storage.
func HashToken(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

// ---------- keys ----------

type KeyRow struct {
	ID                  int64
	Provider            string
	Secret              string
	Fingerprint         string
	Label               string
	Source              string
	Enabled             bool
	DailyLimit          int
	MonthlyLimit        int
	CreatedAt           time.Time
	Status              string
	StatusReason        string
	CooldownUntil       time.Time
	LastUsedAt          time.Time
	LastOKAt            time.Time
	LastError           string
	ConsecutiveFailures int
	QuotaUsed           *float64
	QuotaLimit          *float64
	QuotaCheckedAt      time.Time
}

func ts(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromTS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(v, 0)
}

func (s *Store) ListKeys() ([]KeyRow, error) {
	rows, err := s.db.Query(`SELECT id, provider, secret, fingerprint, label, source, enabled, daily_limit, monthly_limit,
		created_at, status, status_reason, cooldown_until, last_used_at, last_ok_at, last_error, consecutive_failures,
		quota_used, quota_limit, quota_checked_at FROM keys ORDER BY provider, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KeyRow
	for rows.Next() {
		var k KeyRow
		var enabled int
		var created, cool, used, ok, qchk int64
		var qu, ql sql.NullFloat64
		if err := rows.Scan(&k.ID, &k.Provider, &k.Secret, &k.Fingerprint, &k.Label, &k.Source, &enabled,
			&k.DailyLimit, &k.MonthlyLimit, &created, &k.Status, &k.StatusReason, &cool, &used, &ok,
			&k.LastError, &k.ConsecutiveFailures, &qu, &ql, &qchk); err != nil {
			return nil, err
		}
		k.Enabled = enabled == 1
		k.CreatedAt, k.CooldownUntil, k.LastUsedAt, k.LastOKAt, k.QuotaCheckedAt = fromTS(created), fromTS(cool), fromTS(used), fromTS(ok), fromTS(qchk)
		if qu.Valid {
			k.QuotaUsed = &qu.Float64
		}
		if ql.Valid {
			k.QuotaLimit = &ql.Float64
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// InsertKey adds a key. It returns (id, false, nil) when the key already exists.
func (s *Store) InsertKey(provider, secret, label, source string) (int64, bool, error) {
	fp := Fingerprint(provider, secret)
	res, err := s.db.Exec(`INSERT INTO keys(provider, secret, fingerprint, label, source, created_at)
		VALUES(?,?,?,?,?,?) ON CONFLICT(fingerprint) DO NOTHING`, provider, secret, fp, label, source, time.Now().Unix())
	if err != nil {
		return 0, false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		var id int64
		err := s.db.QueryRow(`SELECT id FROM keys WHERE fingerprint=?`, fp).Scan(&id)
		return id, false, err
	}
	id, err := res.LastInsertId()
	return id, true, err
}

func (s *Store) DeleteKey(id int64) error {
	_, err := s.db.Exec(`DELETE FROM keys WHERE id=?`, id)
	return err
}

// UpdateKeyMeta changes the user-editable fields.
func (s *Store) UpdateKeyMeta(id int64, label string, enabled bool, daily, monthly int) error {
	_, err := s.db.Exec(`UPDATE keys SET label=?, enabled=?, daily_limit=?, monthly_limit=? WHERE id=?`,
		label, b2i(enabled), daily, monthly, id)
	return err
}

// SaveKeyState persists the runtime state of a key.
func (s *Store) SaveKeyState(k *KeyRow) error {
	var qu, ql any
	if k.QuotaUsed != nil {
		qu = *k.QuotaUsed
	}
	if k.QuotaLimit != nil {
		ql = *k.QuotaLimit
	}
	_, err := s.db.Exec(`UPDATE keys SET status=?, status_reason=?, cooldown_until=?, last_used_at=?, last_ok_at=?,
		last_error=?, consecutive_failures=?, quota_used=?, quota_limit=?, quota_checked_at=? WHERE id=?`,
		k.Status, k.StatusReason, ts(k.CooldownUntil), ts(k.LastUsedAt), ts(k.LastOKAt), k.LastError,
		k.ConsecutiveFailures, qu, ql, ts(k.QuotaCheckedAt), k.ID)
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---------- usage ----------

type UsageEvent struct {
	Provider string
	KeyID    int64 // 0 for keyless calls
	Op       string
	OK       bool
	Results  int
	Cost     float64
	Latency  time.Duration
}

func Day(t time.Time) string { return t.Format("2006-01-02") }

func (s *Store) RecordUsage(e UsageEvent) error {
	ok, failed := 0, 1
	if e.OK {
		ok, failed = 1, 0
	}
	_, err := s.db.Exec(`INSERT INTO usage_daily(day, provider, key_id, op, calls, ok, failed, results, cost, latency_ms)
		VALUES(?,?,?,?,1,?,?,?,?,?)
		ON CONFLICT(day, provider, key_id, op) DO UPDATE SET calls=calls+1, ok=ok+excluded.ok, failed=failed+excluded.failed,
		results=results+excluded.results, cost=cost+excluded.cost, latency_ms=latency_ms+excluded.latency_ms`,
		Day(time.Now()), e.Provider, e.KeyID, e.Op, ok, failed, e.Results, e.Cost, e.Latency.Milliseconds())
	return err
}

// KeyCounts returns calls per key since a given day (inclusive).
func (s *Store) KeyCounts(sinceDay string) (map[int64]int, error) {
	rows, err := s.db.Query(`SELECT key_id, SUM(calls) FROM usage_daily WHERE day>=? AND key_id>0 GROUP BY key_id`, sinceDay)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

type UsageRow struct {
	Day       string  `json:"day"`
	Provider  string  `json:"provider"`
	KeyID     int64   `json:"key_id"`
	Op        string  `json:"op"`
	Calls     int     `json:"calls"`
	OK        int     `json:"ok"`
	Failed    int     `json:"failed"`
	Results   int     `json:"results"`
	Cost      float64 `json:"cost"`
	LatencyMS int64   `json:"latency_ms"`
}

func (s *Store) Usage(sinceDay string) ([]UsageRow, error) {
	rows, err := s.db.Query(`SELECT day, provider, key_id, op, calls, ok, failed, results, cost, latency_ms
		FROM usage_daily WHERE day>=? ORDER BY day`, sinceDay)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageRow
	for rows.Next() {
		var u UsageRow
		if err := rows.Scan(&u.Day, &u.Provider, &u.KeyID, &u.Op, &u.Calls, &u.OK, &u.Failed, &u.Results, &u.Cost, &u.LatencyMS); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ---------- request log ----------

type Request struct {
	ID        int64     `json:"id"`
	TS        time.Time `json:"ts"`
	Client    string    `json:"client"`
	Tool      string    `json:"tool"`
	Query     string    `json:"query"`
	Strategy  string    `json:"strategy"`
	Providers string    `json:"providers"`
	Status    string    `json:"status"`
	Results   int       `json:"results"`
	LatencyMS int64     `json:"latency_ms"`
	Cached    bool      `json:"cached"`
	Detail    string    `json:"detail"`
}

func (s *Store) LogRequest(r Request) error {
	_, err := s.db.Exec(`INSERT INTO requests(ts, client, tool, query, strategy, providers, status, results, latency_ms, cached, detail)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, r.TS.Unix(), r.Client, r.Tool, r.Query, r.Strategy, r.Providers, r.Status,
		r.Results, r.LatencyMS, b2i(r.Cached), r.Detail)
	return err
}

func (s *Store) Requests(limit int, before int64, q string) ([]Request, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	where, args := []string{"1=1"}, []any{}
	if before > 0 {
		where = append(where, "id<?")
		args = append(args, before)
	}
	if q != "" {
		where = append(where, "(query LIKE ? OR providers LIKE ? OR client LIKE ? OR status LIKE ?)")
		like := "%" + q + "%"
		args = append(args, like, like, like, like)
	}
	args = append(args, limit)
	rows, err := s.db.Query(`SELECT id, ts, client, tool, query, strategy, providers, status, results, latency_ms, cached, detail
		FROM requests WHERE `+strings.Join(where, " AND ")+` ORDER BY id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		var r Request
		var t int64
		var cached int
		if err := rows.Scan(&r.ID, &t, &r.Client, &r.Tool, &r.Query, &r.Strategy, &r.Providers, &r.Status, &r.Results,
			&r.LatencyMS, &cached, &r.Detail); err != nil {
			return nil, err
		}
		r.TS, r.Cached = time.Unix(t, 0), cached == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

// Prune drops old request rows and usage rows.
func (s *Store) Prune(retentionDays int) error {
	cut := time.Now().AddDate(0, 0, -retentionDays)
	if _, err := s.db.Exec(`DELETE FROM requests WHERE ts<?`, cut.Unix()); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM job_keys WHERE created_at<?`, time.Now().AddDate(0, 0, -30).Unix()); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM usage_daily WHERE day<?`, Day(time.Now().AddDate(0, 0, -400)))
	return err
}

// ---------- clients (people / agents who may use this server) ----------

// Client is someone allowed to call /mcp or the provider-compatible proxy.
type Client struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	TokenHint  string    `json:"token_hint"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
	Calls      int       `json:"calls"`
	Disabled   bool      `json:"disabled"`
	TokenHash  string    `json:"-"` // changes when the key is rotated
	ClientLimits
}

// ClientLimits are the access controls an admin sets per client.
type ClientLimits struct {
	RPM        int       `json:"rpm_limit"`     // requests per minute, 0 = unlimited
	Daily      int       `json:"daily_limit"`   // requests per day, 0 = unlimited
	Monthly    int       `json:"monthly_limit"` // requests per month, 0 = unlimited
	Providers  []string  `json:"providers"`     // allowed providers, empty = all
	AllowMCP   bool      `json:"allow_mcp"`
	AllowProxy bool      `json:"allow_proxy"`
	ExpiresAt  time.Time `json:"expires_at"` // zero = never
	Note       string    `json:"note"`
}

// migrate adds columns introduced after a table was first created.
func (s *Store) migrate() error {
	if err := s.addColumns("clients", []struct{ name, def string }{
		{"rpm_limit", "INTEGER NOT NULL DEFAULT 0"},
		{"daily_limit", "INTEGER NOT NULL DEFAULT 0"},
		{"monthly_limit", "INTEGER NOT NULL DEFAULT 0"},
		{"providers", "TEXT NOT NULL DEFAULT ''"},
		{"allow_mcp", "INTEGER NOT NULL DEFAULT 1"},
		{"allow_proxy", "INTEGER NOT NULL DEFAULT 1"},
		{"expires_at", "INTEGER NOT NULL DEFAULT 0"},
		{"note", "TEXT NOT NULL DEFAULT ''"},
	}); err != nil {
		return err
	}
	return s.addColumns("job_keys", []struct{ name, def string }{{"client_id", "INTEGER NOT NULL DEFAULT 0"}})
}

func (s *Store) addColumns(table string, add []struct{ name, def string }) error {
	cols := map[string]bool{}
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		cols[name] = true
	}
	rows.Close()
	for _, c := range add {
		if !cols[c.name] {
			if _, err := s.db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + c.name + ` ` + c.def); err != nil {
				return err
			}
		}
	}
	return nil
}

func tokenHint(token string) string {
	if len(token) > 12 {
		return token[:9] + "…" + token[len(token)-4:]
	}
	return "…"
}

func (s *Store) CreateClient(name, token string, l ClientLimits) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO clients(name, token_hash, token_hint, created_at, rpm_limit, daily_limit, monthly_limit,
		providers, allow_mcp, allow_proxy, expires_at, note) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		name, HashToken(token), tokenHint(token), time.Now().Unix(), l.RPM, l.Daily, l.Monthly,
		strings.Join(l.Providers, ","), b2i(l.AllowMCP), b2i(l.AllowProxy), ts(l.ExpiresAt), l.Note)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) UpdateClient(id int64, name string, disabled bool, l ClientLimits) error {
	_, err := s.db.Exec(`UPDATE clients SET name=?, disabled=?, rpm_limit=?, daily_limit=?, monthly_limit=?, providers=?,
		allow_mcp=?, allow_proxy=?, expires_at=?, note=? WHERE id=?`, name, b2i(disabled), l.RPM, l.Daily, l.Monthly,
		strings.Join(l.Providers, ","), b2i(l.AllowMCP), b2i(l.AllowProxy), ts(l.ExpiresAt), l.Note, id)
	return err
}

// RotateClientToken replaces a client's key.
func (s *Store) RotateClientToken(id int64, token string) error {
	_, err := s.db.Exec(`UPDATE clients SET token_hash=?, token_hint=? WHERE id=?`, HashToken(token), tokenHint(token), id)
	return err
}

const clientCols = `id, name, token_hint, created_at, last_used_at, calls, disabled, rpm_limit, daily_limit, monthly_limit,
	providers, allow_mcp, allow_proxy, expires_at, note, token_hash`

func scanClient(sc interface{ Scan(...any) error }) (Client, error) {
	var c Client
	var created, used, exp int64
	var disabled, mcp, proxy int
	var provs string
	err := sc.Scan(&c.ID, &c.Name, &c.TokenHint, &created, &used, &c.Calls, &disabled, &c.RPM, &c.Daily, &c.Monthly,
		&provs, &mcp, &proxy, &exp, &c.Note, &c.TokenHash)
	c.CreatedAt, c.LastUsedAt, c.ExpiresAt = fromTS(created), fromTS(used), fromTS(exp)
	c.Disabled, c.AllowMCP, c.AllowProxy = disabled == 1, mcp == 1, proxy == 1
	c.Providers = []string{}
	for _, p := range strings.Split(provs, ",") {
		if p = strings.TrimSpace(p); p != "" {
			c.Providers = append(c.Providers, p)
		}
	}
	return c, err
}

func (s *Store) Clients() ([]Client, error) {
	rows, err := s.db.Query(`SELECT ` + clientCols + ` FROM clients ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Client
	for rows.Next() {
		c, err := scanClient(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CountClients counts client keys, disabled ones included.
func (s *Store) CountClients() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM clients`).Scan(&n)
	return n, err
}

// ClientByToken returns the client for a token (enabled or not), or nil.
func (s *Store) ClientByToken(token string) (*Client, error) {
	c, err := scanClient(s.db.QueryRow(`SELECT `+clientCols+` FROM clients WHERE token_hash=?`, HashToken(token)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Store) ClientByID(id int64) (*Client, error) {
	c, err := scanClient(s.db.QueryRow(`SELECT `+clientCols+` FROM clients WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// TouchClient counts one request, admitted at now, against a client.
func (s *Store) TouchClient(id int64, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE clients SET last_used_at=?, calls=calls+1 WHERE id=?`, now.Unix(), id); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO client_usage(day, client_id, calls) VALUES(?,?,1)
		ON CONFLICT(day, client_id) DO UPDATE SET calls=calls+1`, Day(now), id); err != nil {
		return err
	}
	return tx.Commit()
}

// ClientCalls returns calls per client since a day (inclusive).
func (s *Store) ClientCalls(sinceDay string) (map[int64]int, error) {
	rows, err := s.db.Query(`SELECT client_id, SUM(calls) FROM client_usage WHERE day>=? GROUP BY client_id`, sinceDay)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// ClientDaily returns one client's calls per day since a day.
func (s *Store) ClientDaily(id int64, sinceDay string) (map[string]int, error) {
	rows, err := s.db.Query(`SELECT day, calls FROM client_usage WHERE client_id=? AND day>=?`, id, sinceDay)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var d string
		var n int
		if err := rows.Scan(&d, &n); err != nil {
			return nil, err
		}
		out[d] = n
	}
	return out, rows.Err()
}

func (s *Store) DeleteClient(id int64) error {
	_, err := s.db.Exec(`DELETE FROM clients WHERE id=?`, id)
	return err
}

// ---------- job affinity (async jobs must be polled with the key that created them) ----------

// SaveJobKey records which key and client (0 = anonymous) created a job.
func (s *Store) SaveJobKey(provider, jobID string, keyID, clientID int64) error {
	_, err := s.db.Exec(`INSERT INTO job_keys(provider, job_id, key_id, client_id, created_at) VALUES(?,?,?,?,?)
		ON CONFLICT(provider, job_id) DO UPDATE SET key_id=excluded.key_id, client_id=excluded.client_id`,
		provider, jobID, keyID, clientID, time.Now().Unix())
	return err
}

func (s *Store) JobKey(provider, jobID string) (keyID, clientID int64, ok bool) {
	err := s.db.QueryRow(`SELECT key_id, client_id FROM job_keys WHERE provider=? AND job_id=?`, provider, jobID).Scan(&keyID, &clientID)
	return keyID, clientID, err == nil
}

// ---------- settings ----------

func (s *Store) GetSetting(k string) (string, bool, error) {
	var v string
	err := s.db.QueryRow(`SELECT v FROM settings WHERE k=?`, k).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

func (s *Store) SetSetting(k, v string) error {
	_, err := s.db.Exec(`INSERT INTO settings(k, v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

func (s *Store) DeleteSetting(k string) error {
	_, err := s.db.Exec(`DELETE FROM settings WHERE k=?`, k)
	return err
}
