package admin

import (
	"net/http/httptest"
	"testing"

	"github.com/joejoe168168/multi-search-mcp/internal/config"
	"github.com/joejoe168168/multi-search-mcp/internal/store"
)

func newServer(t *testing.T, cfg config.Config) *Server {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &Server{Store: st, Cfg: &cfg}
}

func TestOpenOnlyForDirectLocalRequests(t *testing.T) {
	s := newServer(t, config.Config{Listen: "127.0.0.1:8790"})
	direct := httptest.NewRequest("POST", "/mcp", nil)
	direct.RemoteAddr = "127.0.0.1:5555"
	if !s.open(direct) {
		t.Fatal("direct local request with no clients should be open")
	}
	remote := httptest.NewRequest("POST", "/mcp", nil)
	remote.RemoteAddr = "10.0.0.7:5555"
	if s.open(remote) {
		t.Fatal("request from another machine must not be open")
	}
	for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "CF-Connecting-IP", "X-Forwarded-Proto", "Forwarded"} {
		r := httptest.NewRequest("POST", "/mcp", nil)
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set(h, "1.2.3.4")
		if s.open(r) {
			t.Fatalf("request with %s must not be open", h)
		}
	}
	s.Cfg.PublicURL = "https://search.example.com"
	if s.open(direct) {
		t.Fatal("public_url must disable open access")
	}
	s.Cfg.PublicURL = ""
	id, err := s.Store.CreateClient("a", "shub_x_123456789", store.ClientLimits{AllowMCP: true})
	if err != nil {
		t.Fatal(err)
	}
	if s.open(direct) {
		t.Fatal("open access must end once a client key exists")
	}
	if err := s.Store.UpdateClient(id, "a", true, store.ClientLimits{AllowMCP: true}); err != nil {
		t.Fatal(err)
	}
	if s.open(direct) {
		t.Fatal("disabling the only client key must not reopen access")
	}
	s2 := newServer(t, config.Config{Listen: "0.0.0.0:8790"})
	if s2.open(direct) {
		t.Fatal("non-loopback listener must not be open")
	}
}

func TestClientIPTrustsProxyHeadersOnlyFromLoopback(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	r.Header.Set("CF-Connecting-IP", "9.9.9.9")
	if ip := clientIP(r); ip != "9.9.9.9" {
		t.Fatalf("got %s", ip)
	}
	r.RemoteAddr = "8.8.8.8:5555"
	if ip := clientIP(r); ip != "8.8.8.8" {
		t.Fatalf("spoofed header trusted from a remote peer: %s", ip)
	}
}

func TestThrottle(t *testing.T) {
	var th throttle
	for i := 0; i < throttlePerIP; i++ {
		if th.blocked("1.1.1.1") {
			t.Fatalf("blocked after %d failures", i)
		}
		th.fail("1.1.1.1")
	}
	if !th.blocked("1.1.1.1") {
		t.Fatal("not blocked after the per-IP limit")
	}
	if th.blocked("2.2.2.2") {
		t.Fatal("another IP should not be blocked yet")
	}
	for i := 0; i < throttleGlobal; i++ {
		th.fail("x" + string(rune('a'+i%26)) + string(rune('a'+i/26)))
	}
	if !th.blocked("3.3.3.3") {
		t.Fatal("global limit not applied")
	}
}

func TestAllowedHost(t *testing.T) {
	s := newServer(t, config.Config{Listen: "127.0.0.1:8790", PublicURL: "https://search.example.com:2087"})
	for host, want := range map[string]bool{
		"127.0.0.1:8790": true, "localhost:8790": true, "[::1]:8790": true,
		"search.example.com": true, "search.example.com:2087": true,
		"evil.example.net": false, "evil.example.net:8790": false,
	} {
		r := httptest.NewRequest("POST", "/mcp", nil)
		r.Host = host
		if got := s.allowedHost(r); got != want {
			t.Errorf("%s: got %v want %v", host, got, want)
		}
	}
}

func TestRotationEndsPortalSessions(t *testing.T) {
	s := newServer(t, config.Config{Listen: "127.0.0.1:8790"})
	id, err := s.Store.CreateClient("a", "shub_old_123456789", store.ClientLimits{AllowMCP: true})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := s.Store.ClientByID(id)
	w := httptest.NewRecorder()
	s.setPortalCookie(w, httptest.NewRequest("POST", "/api/portal/login", nil), c)
	r := httptest.NewRequest("GET", "/api/portal/me", nil)
	for _, ck := range w.Result().Cookies() {
		r.AddCookie(ck)
	}
	if s.portalClient(r) == nil {
		t.Fatal("fresh session rejected")
	}
	if err := s.Store.RotateClientToken(id, "shub_new_123456789"); err != nil {
		t.Fatal(err)
	}
	if s.portalClient(r) != nil {
		t.Fatal("portal session survived rotating the key")
	}
}
