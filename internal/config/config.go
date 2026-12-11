// Package config loads the bootstrap configuration (listen address, data
// directory, tokens) and the default runtime settings (providers, routing).
//
// Runtime settings can later be edited in the admin UI; those edits are stored
// in the database and take precedence over the file.
package config

import (
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

// Duration is a time.Duration that reads "30s"/"5m" in YAML and JSON.
type Duration time.Duration

func (d Duration) D() time.Duration { return time.Duration(d) }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	return d.parse(s)
}

func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

// String prints compact durations: 60s -> "1m", 24h -> "24h", 90s -> "1m30s".
func (d Duration) String() string {
	s := time.Duration(d).String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	return d.parse(s)
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return []byte(`"` + d.String() + `"`), nil
}

func (d *Duration) parse(s string) error {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		*d = 0
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

// Config is the whole file.
type Config struct {
	Listen     string `yaml:"listen"`      // HTTP address for MCP (/mcp) and the admin UI
	DataDir    string `yaml:"data_dir"`    // where searchhub.db lives
	AdminToken string `yaml:"admin_token"` // admin UI password; generated if empty
	// PublicMCP lets agents call /mcp without a client token even when the
	// server listens on a non-loopback address. Off by default.
	PublicMCP bool `yaml:"public_mcp"`
	// PublicURL is the address people use to reach this server from outside
	// (e.g. https://search.example.com) when it sits behind a reverse proxy.
	// Setting it turns off keyless access entirely.
	PublicURL string `yaml:"public_url"`

	Settings Settings `yaml:",inline"`

	// Keys seeded at startup, per provider. Environment variables
	// (TAVILY_API_KEYS, EXA_API_KEYS, ...) are added to these.
	Keys map[string][]string `yaml:"keys"`
}

// Settings are the runtime-editable options.
type Settings struct {
	Search           SearchSettings              `yaml:"search" json:"search"`
	Extract          ExtractSettings             `yaml:"extract" json:"extract"`
	KeyPolicy        KeyPolicy                   `yaml:"key_policy" json:"key_policy"`
	Providers        map[string]ProviderSettings `yaml:"providers" json:"providers"`
	LogQueries       bool                        `yaml:"log_queries" json:"log_queries"`
	LogRetentionDays int                         `yaml:"log_retention_days" json:"log_retention_days"`
}

type SearchSettings struct {
	// Strategy: "fallback" (first provider with results wins) or "fanout"
	// (query several providers at once and merge).
	Strategy string `yaml:"strategy" json:"strategy"`
	// Order of providers. Disabled or keyless providers are skipped.
	Order []string `yaml:"order" json:"order"`
	// Rotation: "priority" always starts at the first provider in Order;
	// "round_robin" rotates the starting provider to spread spend;
	// "weighted" picks the starting provider at random, weighted by
	// provider weight x number of usable keys (load drains away from
	// providers whose keys are running out).
	Rotation       string   `yaml:"rotation" json:"rotation"`
	FanoutCount    int      `yaml:"fanout_count" json:"fanout_count"`
	MaxResults     int      `yaml:"max_results" json:"max_results"`
	SnippetChars   int      `yaml:"snippet_chars" json:"snippet_chars"`
	TotalTimeout   Duration `yaml:"total_timeout" json:"total_timeout"`
	CacheTTL       Duration `yaml:"cache_ttl" json:"cache_ttl"`
	MaxKeyAttempts int      `yaml:"max_key_attempts" json:"max_key_attempts"`
}

type ExtractSettings struct {
	Order    []string `yaml:"order" json:"order"`
	MaxChars int      `yaml:"max_chars" json:"max_chars"`
	CacheTTL Duration `yaml:"cache_ttl" json:"cache_ttl"`
}

// KeyPolicy controls how long a key is benched after each kind of failure.
type KeyPolicy struct {
	RateLimitCooldown Duration `yaml:"rate_limit_cooldown" json:"rate_limit_cooldown"`
	QuotaCooldown     Duration `yaml:"quota_cooldown" json:"quota_cooldown"`
	InvalidCooldown   Duration `yaml:"invalid_cooldown" json:"invalid_cooldown"`
	// Consecutive transient (5xx/timeout) failures before a provider is
	// skipped for BreakerCooldown.
	BreakerThreshold int      `yaml:"breaker_threshold" json:"breaker_threshold"`
	BreakerCooldown  Duration `yaml:"breaker_cooldown" json:"breaker_cooldown"`
}

type ProviderSettings struct {
	// Disabled turns the provider off without deleting its keys.
	Disabled bool `yaml:"disabled" json:"disabled"`
	// KeyStrategy: "round_robin" (spread evenly), "fill_first" (use one key
	// until it is exhausted, then the next) or "least_used" (fewest calls today).
	KeyStrategy  string   `yaml:"key_strategy" json:"key_strategy"`
	Timeout      Duration `yaml:"timeout" json:"timeout"`
	DailyLimit   int      `yaml:"daily_limit" json:"daily_limit"`     // per key, 0 = unlimited
	MonthlyLimit int      `yaml:"monthly_limit" json:"monthly_limit"` // per key, 0 = unlimited
	Weight       float64  `yaml:"weight" json:"weight"`               // ranking weight in fan-out merges
	// Depth used when the agent does not ask for one: fast | basic | advanced.
	DefaultDepth string `yaml:"default_depth" json:"default_depth"`
	// BaseURL overrides the API endpoint (self-hosted SearXNG, proxies).
	BaseURL string `yaml:"base_url" json:"base_url"`
}

// Defaults returns a complete settings object.
func Defaults() Settings {
	p := func(timeout time.Duration, weight float64) ProviderSettings {
		return ProviderSettings{KeyStrategy: "round_robin", Timeout: Duration(timeout), Weight: weight, DefaultDepth: "basic"}
	}
	return Settings{
		Search: SearchSettings{
			Strategy:       "fallback",
			Order:          []string{"tavily", "exa", "parallel", "brave", "firecrawl", "jina"},
			Rotation:       "priority",
			FanoutCount:    3,
			MaxResults:     8,
			SnippetChars:   700,
			TotalTimeout:   Duration(45 * time.Second),
			CacheTTL:       Duration(10 * time.Minute),
			MaxKeyAttempts: 4,
		},
		Extract: ExtractSettings{
			Order:    []string{"tavily", "exa", "parallel", "jina", "firecrawl"},
			MaxChars: 20000,
			CacheTTL: Duration(30 * time.Minute),
		},
		KeyPolicy: KeyPolicy{
			RateLimitCooldown: Duration(60 * time.Second),
			QuotaCooldown:     Duration(24 * time.Hour),
			InvalidCooldown:   Duration(7 * 24 * time.Hour),
			BreakerThreshold:  3,
			BreakerCooldown:   Duration(2 * time.Minute),
		},
		Providers: map[string]ProviderSettings{
			"tavily":    p(30*time.Second, 1.0),
			"exa":       p(30*time.Second, 1.0),
			"parallel":  p(45*time.Second, 1.0),
			"brave":     p(20*time.Second, 0.8),
			"firecrawl": p(45*time.Second, 0.8),
			"jina":      p(45*time.Second, 0.7),
		},
		LogQueries:       true,
		LogRetentionDays: 30,
	}
}

// Normalize fills zero values from defaults so partial files/edits work.
func (s *Settings) Normalize() {
	d := Defaults()
	if s.Search.Strategy == "" {
		s.Search.Strategy = d.Search.Strategy
	}
	if len(s.Search.Order) == 0 {
		s.Search.Order = d.Search.Order
	}
	if s.Search.Rotation == "" {
		s.Search.Rotation = d.Search.Rotation
	}
	if s.Search.FanoutCount <= 0 {
		s.Search.FanoutCount = d.Search.FanoutCount
	}
	if s.Search.MaxResults <= 0 {
		s.Search.MaxResults = d.Search.MaxResults
	}
	if s.Search.SnippetChars <= 0 {
		s.Search.SnippetChars = d.Search.SnippetChars
	}
	if s.Search.TotalTimeout <= 0 {
		s.Search.TotalTimeout = d.Search.TotalTimeout
	}
	if s.Search.MaxKeyAttempts <= 0 {
		s.Search.MaxKeyAttempts = d.Search.MaxKeyAttempts
	}
	if len(s.Extract.Order) == 0 {
		s.Extract.Order = d.Extract.Order
	}
	if s.Extract.MaxChars <= 0 {
		s.Extract.MaxChars = d.Extract.MaxChars
	}
	kp := &s.KeyPolicy
	if kp.RateLimitCooldown <= 0 {
		kp.RateLimitCooldown = d.KeyPolicy.RateLimitCooldown
	}
	if kp.QuotaCooldown <= 0 {
		kp.QuotaCooldown = d.KeyPolicy.QuotaCooldown
	}
	if kp.InvalidCooldown <= 0 {
		kp.InvalidCooldown = d.KeyPolicy.InvalidCooldown
	}
	if kp.BreakerThreshold <= 0 {
		kp.BreakerThreshold = d.KeyPolicy.BreakerThreshold
	}
	if kp.BreakerCooldown <= 0 {
		kp.BreakerCooldown = d.KeyPolicy.BreakerCooldown
	}
	if s.Providers == nil {
		s.Providers = map[string]ProviderSettings{}
	}
	for name, def := range d.Providers {
		cur, ok := s.Providers[name]
		if !ok {
			s.Providers[name] = def
			continue
		}
		if cur.KeyStrategy == "" {
			cur.KeyStrategy = def.KeyStrategy
		}
		if cur.Timeout <= 0 {
			cur.Timeout = def.Timeout
		}
		if cur.Weight <= 0 {
			cur.Weight = def.Weight
		}
		if cur.DefaultDepth == "" {
			cur.DefaultDepth = def.DefaultDepth
		}
		s.Providers[name] = cur
	}
	if s.LogRetentionDays <= 0 {
		s.LogRetentionDays = d.LogRetentionDays
	}
}

// Load reads the YAML file at path (optional) and applies environment
// overrides. A missing file is not an error.
func Load(path string) (*Config, error) {
	cfg := &Config{Listen: "127.0.0.1:8790", DataDir: "./data", Settings: Defaults()}
	if path != "" {
		b, err := os.ReadFile(path)
		switch {
		case err == nil:
			// Decode onto a zero Settings so absent fields become defaults via
			// Normalize, and enabled:false in the file is respected.
			var raw Config
			if err := yaml.Unmarshal(b, &raw); err != nil {
				return nil, fmt.Errorf("parse %s: %w", path, err)
			}
			if raw.Listen != "" {
				cfg.Listen = raw.Listen
			}
			if raw.DataDir != "" {
				cfg.DataDir = raw.DataDir
			}
			cfg.AdminToken = raw.AdminToken
			cfg.PublicMCP = raw.PublicMCP
			cfg.PublicURL = strings.TrimRight(raw.PublicURL, "/")
			cfg.Keys = raw.Keys
			// Decode the settings keys again onto the defaults so omitted keys
			// keep their default values.
			if err := yaml.Unmarshal(b, &cfg.Settings); err != nil {
				return nil, fmt.Errorf("parse %s: %w", path, err)
			}
		case os.IsNotExist(err):
		default:
			return nil, err
		}
	}
	if v := os.Getenv("SEARCHHUB_LISTEN"); v != "" {
		cfg.Listen = v
	}
	if v := os.Getenv("SEARCHHUB_DATA_DIR"); v != "" {
		cfg.DataDir = v
	}
	if v := os.Getenv("SEARCHHUB_PUBLIC_URL"); v != "" {
		cfg.PublicURL = strings.TrimRight(v, "/")
	}
	if v := os.Getenv("SEARCHHUB_ADMIN_TOKEN"); v != "" {
		cfg.AdminToken = v
	}
	if cfg.Keys == nil {
		cfg.Keys = map[string][]string{}
	}
	for _, name := range ProviderNames {
		env := strings.ToUpper(name)
		for _, v := range []string{os.Getenv(env + "_API_KEYS"), os.Getenv(env + "_API_KEY")} {
			cfg.Keys[name] = append(cfg.Keys[name], SplitKeys(v)...)
		}
	}
	cfg.Settings.Normalize()
	abs, err := filepath.Abs(cfg.DataDir)
	if err == nil {
		cfg.DataDir = abs
	}
	return cfg, nil
}

// ProviderNames lists every built-in provider.
var ProviderNames = []string{"tavily", "exa", "parallel", "brave", "firecrawl", "jina"}

// SplitKeys splits a list of keys separated by commas, semicolons, spaces or newlines.
func SplitKeys(s string) []string {
	f := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
	})
	out := f[:0]
	for _, k := range f {
		k = strings.Trim(k, `"'`)
		if k != "" {
			out = append(out, k)
		}
	}
	return out
}

// IsLoopback reports whether the listen address only accepts local connections.
func IsLoopback(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		host = listen
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Live holds the current runtime settings; the admin UI replaces them.
type Live struct {
	mu sync.RWMutex
	s  Settings
}

func NewLive(s Settings) *Live { return &Live{s: s} }

// Get returns a copy safe to read (maps and slices must not be mutated).
func (l *Live) Get() Settings {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.s
}

func (l *Live) Set(s Settings) {
	// Normalize writes to the map, which readers of an earlier Get may share.
	s.Providers = maps.Clone(s.Providers)
	s.Normalize()
	l.mu.Lock()
	l.s = s
	l.mu.Unlock()
}

// Provider returns one provider's settings.
func (l *Live) Provider(name string) ProviderSettings {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.s.Providers[name]
}
