// Command searchhub is an MCP server that pools many API keys across web
// search providers (Tavily, Exa, Parallel, Brave, Firecrawl, Jina) with an
// admin web UI.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/joejoe168168/multi-search-mcp/internal/access"
	"github.com/joejoe168168/multi-search-mcp/internal/admin"
	"github.com/joejoe168168/multi-search-mcp/internal/config"
	"github.com/joejoe168168/multi-search-mcp/internal/keypool"
	"github.com/joejoe168168/multi-search-mcp/internal/mcpserver"
	"github.com/joejoe168168/multi-search-mcp/internal/providers"
	"github.com/joejoe168168/multi-search-mcp/internal/search"
	"github.com/joejoe168168/multi-search-mcp/internal/store"
	"github.com/joejoe168168/multi-search-mcp/web"
)

var version = "0.1.0"

const usage = `searchhub — one MCP search server, many providers and API keys.

Usage:
  searchhub serve   [-config FILE]          Run MCP (http://HOST/mcp) and the admin UI (http://HOST/)
  searchhub stdio   [-config FILE] [-admin ADDR]
                                            Run MCP over stdio (for agents that spawn servers);
                                            optionally also serve the admin UI on ADDR
  searchhub search  [-config FILE] [-providers a,b] [-strategy fanout] QUERY
  searchhub extract [-config FILE] URL...
  searchhub keys    [-config FILE] list | add PROVIDER KEY... | test
  searchhub client  [-config FILE] add NAME   Create an agent token for /mcp
  searchhub admin-token [-config FILE]       Print the admin UI token
  searchhub version

Config file default: ./searchhub.yaml (or $SEARCHHUB_CONFIG). Keys can also come from
TAVILY_API_KEYS, EXA_API_KEYS, PARALLEL_API_KEYS, BRAVE_API_KEYS, FIRECRAWL_API_KEYS, JINA_API_KEYS
(comma/newline separated).
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "serve":
		err = cmdServe(args)
	case "stdio":
		err = cmdStdio(args)
	case "search":
		err = cmdSearch(args)
	case "extract":
		err = cmdExtract(args)
	case "keys":
		err = cmdKeys(args)
	case "client":
		err = cmdClient(args)
	case "admin-token":
		err = cmdAdminToken(args)
	case "version", "-v", "--version":
		fmt.Println("searchhub", version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type app struct {
	cfg   *config.Config
	st    *store.Store
	live  *config.Live
	pool  *keypool.Pool
	eng   *search.Engine
	token string
	fresh bool
	acc   *access.Manager
	adm   *admin.Server
}

func defaultConfigPath() string {
	if v := os.Getenv("SEARCHHUB_CONFIG"); v != "" {
		return v
	}
	return "searchhub.yaml"
}

func setup(fs *flag.FlagSet, args []string) (*app, error) {
	cfgPath := fs.String("config", defaultConfigPath(), "config file")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	settings, err := admin.LoadSettings(cfg, st)
	if err != nil {
		return nil, err
	}
	live := config.NewLive(settings)
	pool, err := keypool.New(st, live)
	if err != nil {
		return nil, err
	}
	for provider, keys := range cfg.Keys {
		if len(keys) == 0 {
			continue
		}
		if _, _, err := pool.Add(provider, keys, "", "config"); err != nil {
			return nil, err
		}
	}
	tok, fresh, err := admin.EnsureAdminToken(cfg, st)
	if err != nil {
		return nil, err
	}
	eng := search.New(live, pool, providers.Registry(live), st)
	acc, err := access.New(st)
	if err != nil {
		st.Close()
		return nil, err
	}
	return &app{cfg: cfg, st: st, live: live, pool: pool, eng: eng, token: tok, fresh: fresh, acc: acc}, nil
}

func (a *app) background(ctx context.Context) {
	go func() {
		t := time.NewTicker(6 * time.Hour)
		defer t.Stop()
		a.eng.RefreshQuotas(ctx)
		for {
			_ = a.st.Prune(a.live.Get().LogRetentionDays)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				a.eng.RefreshQuotas(ctx)
			}
		}
	}()
}

func (a *app) adminServer() *admin.Server {
	if a.adm == nil {
		a.adm = &admin.Server{Eng: a.eng, Access: a.acc, Store: a.st, Cfg: a.cfg, AdminToken: a.token, Version: version, UI: web.FS(), Skill: web.SkillFS()}
	}
	return a.adm
}

func (a *app) printBanner(addr string, withMCP bool) {
	base := "http://" + addr
	if strings.HasPrefix(addr, ":") {
		base = "http://localhost" + addr
	}
	fmt.Fprintf(os.Stderr, "searchhub %s\n  admin UI : %s/\n", version, base)
	if withMCP {
		fmt.Fprintf(os.Stderr, "  MCP      : %s/mcp\n", base)
	}
	// Never print the token itself: stderr often ends up in a shared log.
	if a.fresh {
		fmt.Fprintln(os.Stderr, "  admin token: generated and stored in the database; run `searchhub admin-token` to print it")
	} else {
		fmt.Fprintln(os.Stderr, "  admin token: run `searchhub admin-token` to print it")
	}
	fmt.Fprintf(os.Stderr, "  data     : %s\n", a.cfg.DataDir)
}

func listen(ctx context.Context, addr string, h http.Handler) error {
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
}

func cmdServe(args []string) error {
	a, err := setup(flag.NewFlagSet("serve", flag.ExitOnError), args)
	if err != nil {
		return err
	}
	defer a.st.Close()
	if (a.cfg.PublicURL != "" || !config.IsLoopback(a.cfg.Listen)) && a.cfg.PublicMCP {
		slog.Warn("public_mcp is on and the server listens on a non-loopback address: anyone who can reach it can spend your keys")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a.background(ctx)
	srv := mcpserver.New(a.eng, version, a.adminServer().Guard)
	mcpH := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true,
			// The admin layer checks the Host header itself (admin.allowedHost),
			// so the public hostname behind the reverse proxy is accepted.
			DisableLocalhostProtection: true})
	h, err := a.adminServer().Handler(mcpH)
	if err != nil {
		return err
	}
	a.printBanner(a.cfg.Listen, true)
	if err := listen(ctx, a.cfg.Listen, h); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func cmdStdio(args []string) error {
	fs := flag.NewFlagSet("stdio", flag.ExitOnError)
	adminAddr := fs.String("admin", "", "also serve the admin UI on this address (e.g. 127.0.0.1:8788)")
	a, err := setup(fs, args)
	if err != nil {
		return err
	}
	defer a.st.Close()
	// stdout belongs to the MCP protocol: log to stderr only.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a.background(ctx)
	if *adminAddr != "" {
		// The access rules judge the address actually being served.
		a.cfg.Listen = *adminAddr
		h, err := a.adminServer().Handler(nil)
		if err != nil {
			return err
		}
		a.printBanner(*adminAddr, false)
		go func() {
			if err := listen(ctx, *adminAddr, h); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("admin UI", "err", err)
			}
		}()
	}
	return mcpserver.New(a.eng, version, nil).Run(ctx, &mcp.StdioTransport{})
}

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

func cmdSearch(args []string) error {
	fs := flag.NewFlagSet("search", flag.ExitOnError)
	provs := fs.String("providers", "", "comma-separated providers")
	strategy := fs.String("strategy", "", "fallback | fanout")
	n := fs.Int("n", 0, "max results")
	a, err := setup(fs, args)
	if err != nil {
		return err
	}
	defer a.st.Close()
	q := strings.Join(fs.Args(), " ")
	p := search.SearchParams{Providers: splitList(*provs), Strategy: *strategy, Client: "cli", NoCache: true}
	p.Query, p.MaxResults = q, *n
	out, err := a.eng.Search(context.Background(), p)
	if out != nil {
		fmt.Print(mcpserver.FormatSearch(out, err))
	}
	return err
}

func cmdExtract(args []string) error {
	fs := flag.NewFlagSet("extract", flag.ExitOnError)
	provs := fs.String("providers", "", "comma-separated providers")
	maxc := fs.Int("max", 4000, "max chars per page")
	a, err := setup(fs, args)
	if err != nil {
		return err
	}
	defer a.st.Close()
	out, err := a.eng.Extract(context.Background(), search.ExtractParams{URLs: fs.Args(), MaxChars: *maxc,
		Providers: splitList(*provs), Client: "cli", NoCache: true})
	if out != nil {
		fmt.Print(mcpserver.FormatExtract(out))
	}
	return err
}

func cmdKeys(args []string) error {
	fs := flag.NewFlagSet("keys", flag.ExitOnError)
	a, err := setup(fs, args)
	if err != nil {
		return err
	}
	defer a.st.Close()
	rest := fs.Args()
	if len(rest) == 0 {
		rest = []string{"list"}
	}
	switch rest[0] {
	case "list":
		for _, k := range a.pool.Snapshot() {
			extra := ""
			if k.CooldownSecs > 0 {
				extra = fmt.Sprintf(" (for %s)", time.Duration(k.CooldownSecs)*time.Second)
			}
			fmt.Printf("%-4d %-10s %-18s %-13s%s  today=%d month=%d  %s\n", k.ID, k.Provider, k.Masked, k.Status, extra, k.Today, k.Month, k.Label)
		}
	case "add":
		if len(rest) < 3 {
			return errors.New("usage: searchhub keys add PROVIDER KEY...")
		}
		if _, ok := a.eng.Provs[rest[1]]; !ok {
			return fmt.Errorf("unknown provider %q", rest[1])
		}
		added, dup, err := a.pool.Add(rest[1], rest[2:], "", "cli")
		if err != nil {
			return err
		}
		fmt.Printf("added %d, already present %d\n", added, dup)
	case "test":
		for _, k := range a.pool.Snapshot() {
			q, err := a.eng.CheckKey(context.Background(), k.ID)
			switch {
			case err != nil:
				fmt.Printf("%-4d %-10s %-18s FAIL %v\n", k.ID, k.Provider, k.Masked, err)
			case q.Used != nil && q.Limit != nil:
				fmt.Printf("%-4d %-10s %-18s ok   %.0f/%.0f used\n", k.ID, k.Provider, k.Masked, *q.Used, *q.Limit)
			default:
				fmt.Printf("%-4d %-10s %-18s ok   %s\n", k.ID, k.Provider, k.Masked, q.Note)
			}
		}
	default:
		return fmt.Errorf("unknown keys subcommand %q", rest[0])
	}
	return nil
}

func cmdClient(args []string) error {
	fs := flag.NewFlagSet("client", flag.ExitOnError)
	a, err := setup(fs, args)
	if err != nil {
		return err
	}
	defer a.st.Close()
	rest := fs.Args()
	if len(rest) != 2 || rest[0] != "add" {
		return errors.New("usage: searchhub client add NAME")
	}
	tok := admin.RandomToken("shub_", 24)
	if _, err := a.st.CreateClient(rest[1], tok, store.ClientLimits{AllowMCP: true, AllowProxy: true}); err != nil {
		return err
	}
	fmt.Println(tok)
	return nil
}

func cmdAdminToken(args []string) error {
	a, err := setup(flag.NewFlagSet("admin-token", flag.ExitOnError), args)
	if err != nil {
		return err
	}
	defer a.st.Close()
	fmt.Println(a.token)
	return nil
}
