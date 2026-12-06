package proxy

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/containmentzone/cyacrt/internal/conf"
	"github.com/containmentzone/cyacrt/internal/lease"
	"github.com/containmentzone/cyacrt/internal/token"
)

// testHosts are two boxes' hosts, all in the default tenant.
var testHosts = map[string]Exposed{
	"pi.b.boxes.example.com":  {Tenant: token.DefaultTenant, Box: "b", Name: "pi", Port: 80},
	"web.b.boxes.example.com": {Tenant: token.DefaultTenant, Box: "b", Name: "web", Port: 80},
	"web.c.boxes.example.com": {Tenant: token.DefaultTenant, Box: "c", Name: "web", Port: 80},
}

// testGrants are "tok" for pi.b, "box" for b, "cee" for c, "all" for the
// tenant, and "old", which expired, for the tenant.
func testGrants() map[string]Grant {
	m := map[string]Grant{}
	for tok, g := range map[string]Grant{
		"tok": {Scope: token.Scope{Tenant: token.DefaultTenant, Box: "b", Port: "pi"}},
		"box": {Scope: token.Scope{Tenant: token.DefaultTenant, Box: "b"}},
		"cee": {Scope: token.Scope{Tenant: token.DefaultTenant, Box: "c"}},
		"all": {Scope: token.Scope{Tenant: token.DefaultTenant}, Expires: time.Now().Add(time.Hour)},
		"old": {Scope: token.Scope{Tenant: token.DefaultTenant}, Expires: time.Now().Add(-time.Hour)},
	} {
		g.Hash = token.Hash(tok)
		m[g.Hash] = g
	}
	return m
}

// Routes come from the route dir, addresses from the leases, and a route
// whose box has no file isn't served. Each named port gets its own host,
// and the bare box host gets nothing.
func TestTable(t *testing.T) {
	confDir, routes := t.TempDir(), filepath.Join(t.TempDir(), "routes")
	for name, content := range map[string]string{
		"dev.cynetwork": "[Network]\n",
		"a.cybox":       "[Box]\nImage=i\nNetwork=dev\n",
		"b.cybox":       "[Box]\nImage=i\nNetwork=dev\n",
	} {
		if err := os.WriteFile(filepath.Join(confDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := SaveRoute(routes, "a", &Route{Ports: map[string]int{"web": 8080}}); err != nil {
		t.Fatal(err)
	}
	if err := SaveRoute(routes, "b", &Route{Ports: map[string]int{"ui": 80, "api": 3000}, Public: map[string]bool{"ui": true}}); err != nil {
		t.Fatal(err)
	}
	if err := SaveRoute(routes, "gone", &Route{Ports: map[string]int{"web": 80}}); err != nil {
		t.Fatal(err)
	}
	if err := SaveRoute(routes, "../x", &Route{Ports: map[string]int{"web": 80}}); err == nil {
		t.Error("saved a route under a path")
	}

	leases := t.TempDir()
	c, _, err := conf.Load(confDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Assign(leases, c, func(string, string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	s := &Table{Conf: confDir, Leases: leases, Routes: routes, Domain: "Boxes.Example.com"}
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	if tg, ok := s.Lookup("Web.A.boxes.example.com:443"); !ok || tg.Box != "a" || tg.Name != "web" || tg.Addr.String() != "10.42.0.3:8080" {
		t.Errorf("a: %+v, %v", tg, ok)
	}
	for host, port := range map[string]int{"ui.b.boxes.example.com": 80, "api.b.boxes.example.com": 3000} {
		tg, ok := s.Lookup(host)
		if !ok || int(tg.Addr.Port()) != port || tg.Addr.Addr().String() != "10.42.0.4" || tg.Public != (port == 80) {
			t.Errorf("%s: %+v, %v", host, tg, ok)
		}
	}
	for _, host := range []string{"b.boxes.example.com", "x.b.boxes.example.com", "web.gone.boxes.example.com"} {
		if _, ok := s.Lookup(host); ok {
			t.Errorf("served %s", host)
		}
	}

	if err := SaveRoute(routes, "a", nil); err != nil {
		t.Fatal(err)
	}
	s.Reload()
	if _, ok := s.Lookup("web.a.boxes.example.com"); ok {
		t.Error("removed route still served")
	}
}

// The bare root domain gets the splash page, and a certificate; anything
// else on it, and unknown hosts, stay 404.
func TestSplash(t *testing.T) {
	s := &Server{Domain: "Boxes.Example.com"}
	for _, c := range []struct {
		host, path string
		code       int
	}{
		{"boxes.example.com", "/", 200},
		{"BOXES.example.com:443", "/", 200},
		{"boxes.example.com", "/x", 404},
		{"nope.boxes.example.com", "/", 404},
		{"example.com", "/", 404},
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "http://"+c.host+c.path, nil))
		if w.Code != c.code {
			t.Errorf("%s%s: %d, want %d", c.host, c.path, w.Code, c.code)
		}
		if c.code == 200 && !strings.Contains(w.Body.String(), "Everything runs on CyberAcme") {
			t.Errorf("%s: no splash", c.host)
		}
	}
	if err := s.HostPolicy(context.Background(), "boxes.example.com"); err != nil {
		t.Errorf("root domain refused: %v", err)
	}
	if err := s.HostPolicy(context.Background(), "nope.boxes.example.com"); err == nil {
		t.Error("unknown host allowed")
	}
}

// Requests that another host's page starts don't get to use the cookie,
// the box never sees the proxy's cookie, and a box's cookies stay on its
// own host.
func TestCrossHost(t *testing.T) {
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie(cookieName); err == nil {
			t.Error("box got the proxy cookie")
		}
		w.Header().Set("Origin-Agent-Cluster", "?0")
		w.Header().Add("Set-Cookie", "s=1; Path=/; Domain=boxes.example.com; HttpOnly")
		w.Header().Add("Set-Cookie", "t=2; domain=.example.com; Domain =x.example.com")
	}))
	defer box.Close()
	s := &Server{Domain: "boxes.example.com", hosts: testHosts, grants: testGrants(),
		dial: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			if host != "pi.b.boxes.example.com" || port != 80 {
				t.Errorf("dialed %s:%d", host, port)
			}
			return net.Dial("tcp", strings.TrimPrefix(box.URL, "http://"))
		},
	}

	for _, c := range []struct {
		name, method string
		hdr          map[string]string
		headerAuth   bool
		code         int
	}{
		{"own page", "POST", map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "cors"}, false, 200},
		{"typed in", "GET", map[string]string{"Sec-Fetch-Site": "none", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, false, 200},
		{"link from a sibling", "GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, false, 200},
		{"frame on a sibling", "GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}, false, 403},
		{"fetch from a sibling", "GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "cors"}, false, 403},
		{"websocket from a sibling", "GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "websocket", "Origin": "https://evil.boxes.example.com"}, false, 403},
		{"form post from a sibling", "POST", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate"}, false, 403},
		{"old browser, sibling origin", "POST", map[string]string{"Origin": "https://evil.boxes.example.com"}, false, 403},
		{"old browser, plain http origin", "POST", map[string]string{"Origin": "http://pi.b.boxes.example.com"}, false, 403},
		{"old browser, own origin", "POST", map[string]string{"Origin": "https://pi.b.boxes.example.com"}, false, 200},
		{"not a browser", "POST", nil, false, 200},
		{"basic auth from a sibling", "GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "websocket", "Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("x:tok"))}, true, 403},
		{"bearer from anywhere", "POST", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://x.example"}, true, 200},
	} {
		r := httptest.NewRequest(c.method, "https://pi.b.boxes.example.com/ws", nil)
		for k, v := range c.hdr {
			r.Header.Set(k, v)
		}
		if c.headerAuth {
			if r.Header.Get("Authorization") == "" {
				r.Header.Set("Authorization", "Bearer tok")
			}
		} else {
			r.AddCookie(&http.Cookie{Name: cookieName, Value: "tok"})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.code)
		}
		if got := w.Header().Values("Origin-Agent-Cluster"); len(got) != 1 || got[0] != "?1" {
			t.Errorf("%s: Origin-Agent-Cluster %q", c.name, got)
		}
		if c.code != 200 {
			continue
		}
		want := []string{"s=1; Path=/; HttpOnly", "t=2"}
		if got := w.Header().Values("Set-Cookie"); !slices.Equal(got, want) {
			t.Errorf("%s: Set-Cookie %q, want %q", c.name, got, want)
		}
		if v := w.Header().Values("Vary"); !slices.Contains(v, "Sec-Fetch-Site, Sec-Fetch-Mode, Sec-Fetch-Dest") {
			t.Errorf("%s: Vary %q", c.name, v)
		}
	}
}

// The token can come in our own headers, exe.dev's, Authorization or the
// cookie. Authorization is ours only when it holds the token; otherwise
// it reaches the box untouched, and our headers never do.
func TestTokenSources(t *testing.T) {
	var got http.Header
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header }))
	defer box.Close()
	s := &Server{Domain: "boxes.example.com", hosts: testHosts, grants: testGrants(),
		dial: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			return net.Dial("tcp", strings.TrimPrefix(box.URL, "http://"))
		},
	}
	basic := func(pw string) string { return "Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+pw)) }
	for _, c := range []struct {
		name     string
		hdr      map[string]string
		cookie   bool
		code     int
		wantAuth string // Authorization the box sees
	}{
		{"cyac header", map[string]string{"X-Cyac-Authorization": "Bearer tok", "Authorization": "Bearer app"}, false, 200, "Bearer app"},
		{"exe header", map[string]string{"X-Exedev-Authorization": "Bearer tok", "Authorization": "Bearer app"}, false, 200, "Bearer app"},
		{"cyac header, wrong", map[string]string{"X-Cyac-Authorization": "Bearer nope"}, true, 401, ""},
		{"bearer", map[string]string{"Authorization": "Bearer tok"}, false, 200, ""},
		{"basic", map[string]string{"Authorization": basic("tok")}, false, 200, ""},
		{"app bearer and cookie", map[string]string{"Authorization": "Bearer app"}, true, 200, "Bearer app"},
		{"app basic and cookie", map[string]string{"Authorization": basic("app")}, true, 200, basic("app")},
		{"another box's token and cookie", map[string]string{"Authorization": "Bearer cee"}, true, 200, ""},
		{"another box's token, lower case, and cookie", map[string]string{"Authorization": "bearer cee"}, true, 200, ""},
		{"another box's token, spaced, and cookie", map[string]string{"Authorization": "Bearer   cee "}, true, 200, ""},
		{"own token, mixed case", map[string]string{"Authorization": "BeArEr tok"}, false, 200, ""},
		{"app's and another box's token, and cookie", map[string]string{"Authorization": "Bearer app\nBearer cee"}, true, 200, ""},
		{"another box's token as basic, and cookie", map[string]string{"Authorization": basic("cee")}, true, 200, ""},
		{"app bearer alone", map[string]string{"Authorization": "Bearer app"}, false, 401, ""},
		{"cyac header from anywhere", map[string]string{"Sec-Fetch-Site": "cross-site", "X-Cyac-Authorization": "tok"}, false, 200, ""},
		{"app bearer, cookie, from elsewhere", map[string]string{"Sec-Fetch-Site": "cross-site", "Authorization": "Bearer app"}, true, 403, ""},
	} {
		got = nil
		r := httptest.NewRequest("GET", "https://pi.b.boxes.example.com/", nil)
		for k, v := range c.hdr {
			for _, v := range strings.Split(v, "\n") { // several headers
				r.Header.Add(k, v)
			}
		}
		if c.cookie {
			r.AddCookie(&http.Cookie{Name: cookieName, Value: "tok"})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.code)
			continue
		}
		if c.code != 200 {
			continue
		}
		if a := strings.Join(got.Values("Authorization"), ", "); a != c.wantAuth {
			t.Errorf("%s: box got Authorization %q, want %q", c.name, a, c.wantAuth)
		}
		for _, k := range []string{"X-Cyac-Authorization", "X-Exedev-Authorization"} {
			if got.Get(k) != "" {
				t.Errorf("%s: box got %s", c.name, k)
			}
		}
	}
}

// The proxy learns the exposed hosts from the broker and gets its
// connections to boxes from it; a host that isn't exposed gets nothing.
func TestBroker(t *testing.T) {
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "box at %s", r.Host)
	}))
	defer box.Close()
	store, err := token.Open(filepath.Join(t.TempDir(), "tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, tk := range []token.Token{
		{Scope: token.Scope{Tenant: token.DefaultTenant, Box: "a"}, Secret: "tok"},
		{Scope: token.Scope{Tenant: token.DefaultTenant}, Secret: "old", Expires: time.Now().Add(-time.Minute)},
	} {
		if _, err := store.Add(tk); err != nil {
			t.Fatal(err)
		}
	}
	table := &Table{Tokens: store, hosts: map[string]Target{
		"web.a.boxes.example.com": {Box: "a", Name: "web", Addr: netip.MustParseAddrPort("10.42.0.3:8080")},
	}}
	sock := filepath.Join(t.TempDir(), "proxy.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go ServeBroker(ln, table, func(tg Target) (net.Conn, error) {
		if tg.Box != "a" || tg.Addr.Port() != 8080 {
			t.Errorf("dial %+v", tg)
		}
		return net.Dial("tcp", strings.TrimPrefix(box.URL, "http://"))
	})

	s := &Server{Domain: "boxes.example.com", Broker: sock}
	// Unknown to it yet: the miss makes it ask.
	r := httptest.NewRequest("GET", "https://web.a.boxes.example.com/", nil)
	r.Header.Set("Authorization", "Bearer tok")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != "box at web.a.boxes.example.com" {
		t.Errorf("%d %q", w.Code, w.Body.String())
	}
	// Only hashes reach the proxy, and only of live tokens.
	if len(s.grants) != 1 || s.grants[token.Hash("tok")].Box != "a" {
		t.Errorf("grants %+v", s.grants)
	}
	if err := s.HostPolicy(context.Background(), "web.a.boxes.example.com"); err != nil {
		t.Errorf("no certificate: %v", err)
	}
	if _, err := dialBroker(context.Background(), sock, "nope.a.boxes.example.com", 8080); err == nil || !strings.Contains(err.Error(), "isn't exposed") {
		t.Errorf("dialed a host that isn't exposed: %v", err)
	}
	// The proxy still thinks web.a is on 9090: refused, so that
	// connection can't be pooled as 9090's.
	if _, err := dialBroker(context.Background(), sock, "web.a.boxes.example.com", 9090); err == nil || !strings.Contains(err.Error(), "on port 8080 now") {
		t.Errorf("dialed a port that changed: %v", err)
	}
}

// A broker request is one short line: a longer one is cut off unanswered.
func TestBrokerLongRequest(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "proxy.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go ServeBroker(ln, &Table{}, nil)
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go c.Write([]byte(strings.Repeat("x", 1<<20)))
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	// Closed, or reset since the rest went unread; either way, no answer,
	// and not a timeout, which is what a broker without a limit gives.
	b, err := io.ReadAll(c)
	if len(b) != 0 || (err != nil && !errors.Is(err, syscall.ECONNRESET)) {
		t.Errorf("got %q, %v; want the connection closed", b, err)
	}
}

// Hosts the daemon hasn't confirmed for a while aren't served, even if
// it can't be reached to say otherwise.
func TestStaleHosts(t *testing.T) {
	s := &Server{Domain: "boxes.example.com", Broker: filepath.Join(t.TempDir(), "gone.sock"),
		hosts: map[string]Exposed{"web.a.boxes.example.com": {Port: 80}}, fresh: time.Now()}
	if _, ok := s.lookup("web.a.boxes.example.com"); !ok {
		t.Fatal("fresh host not served")
	}
	s.fresh = time.Now().Add(-staleAfter - time.Second)
	if _, ok := s.lookup("web.a.boxes.example.com"); ok {
		t.Error("stale host served")
	}
}

// A box that doesn't answer gets the unavailable page in a browser, and
// plain text otherwise.
func TestUnavailablePage(t *testing.T) {
	s := &Server{Domain: "boxes.example.com", hosts: testHosts, grants: testGrants(),
		dial: func(context.Context, string, uint16) (net.Conn, error) { return nil, errors.New("down") }}
	for _, c := range []struct {
		method, dest string
		page, retry  bool
	}{{"GET", "document", true, true}, {"POST", "document", true, false}, {"GET", "empty", false, false}} {
		r := httptest.NewRequest(c.method, "https://pi.b.boxes.example.com/", nil)
		r.Header.Set("Authorization", "Bearer tok")
		r.Header.Set("Sec-Fetch-Dest", c.dest)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != 502 || strings.Contains(body, "Neural link severed") != c.page || strings.Contains(body, `http-equiv="refresh"`) != c.retry {
			t.Errorf("%s %s: %d\n%s", c.method, c.dest, w.Code, body)
		}
	}
}

// A public host lets anyone in, from anywhere, the login path included,
// and hands the box its own Authorization header. Our tokens and cookie
// never reach it.
func TestPublic(t *testing.T) {
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie(cookieName); err == nil {
			t.Error("box got the proxy cookie")
		}
		io.WriteString(w, r.URL.Path+" "+r.Header.Get("Authorization"))
	}))
	defer box.Close()
	hosts := map[string]Exposed{"site.b.boxes.example.com": {Tenant: token.DefaultTenant, Box: "b", Name: "site", Public: true, Port: 80}}
	s := &Server{Domain: "boxes.example.com", hosts: hosts, grants: testGrants(),
		dial: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			return net.Dial("tcp", strings.TrimPrefix(box.URL, "http://"))
		},
	}
	for path, hdr := range map[string]map[string]string{
		"/":             nil,
		"/api":          {"Authorization": "Bearer box-own", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors"},
		"/ours":         {"Authorization": "Bearer all"},
		loginPath:       nil,
		"/with-cookie/": {"Cookie": cookieName + "=all"},
	} {
		r := httptest.NewRequest("GET", "https://site.b.boxes.example.com"+path, nil)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		want := path + " " + hdr["Authorization"]
		if path == "/ours" {
			want = path + " "
		}
		if w.Code != 200 || w.Body.String() != want {
			t.Errorf("%s: %d %q, want %q", path, w.Code, w.Body, want)
		}
	}

	// An old login link's token goes to the root, not the box, and the
	// root sends a login straight on, without a ticket.
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "https://site.b.boxes.example.com"+loginPath+"?token=all", nil))
	if loc := w.Header().Get("Location"); w.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "https://boxes.example.com"+loginPath+"?") {
		t.Errorf("old login link: %d %q", w.Code, loc)
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "https://boxes.example.com"+loginPath+"?token=all&to=site.b.boxes.example.com&next=/x%3Fy", nil))
	if loc := w.Header().Get("Location"); w.Code != http.StatusSeeOther || loc != "https://site.b.boxes.example.com/x?y" {
		t.Errorf("root login to a public host: %d %q", w.Code, loc)
	}
}

// A token opens what its scope covers, while it lives.
func TestScopes(t *testing.T) {
	s := &Server{Domain: "boxes.example.com", hosts: testHosts, grants: testGrants(),
		dial: func(context.Context, string, uint16) (net.Conn, error) { return nil, errors.New("down") }}
	for tok, opens := range map[string][]string{
		"tok": {"pi.b"},
		"box": {"pi.b", "web.b"},
		"all": {"pi.b", "web.b", "web.c"},
		"old": {},
		"":    {},
	} {
		for _, h := range []string{"pi.b", "web.b", "web.c"} {
			r := httptest.NewRequest("GET", "https://"+h+".boxes.example.com/", nil)
			if tok != "" {
				r.Header.Set("Authorization", "Bearer "+tok)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			want := 401
			if slices.Contains(opens, h) {
				want = 502 // got through to the box, which is down
			}
			if w.Code != want {
				t.Errorf("%q on %s: %d, want %d", tok, h, w.Code, want)
			}
		}
	}
}

// Browsers log in on the root, which keeps their tokens and hands each
// host a ticket for its own cookie; nothing else gets the token page.
func TestLogin(t *testing.T) {
	const root = "https://boxes.example.com"
	s := &Server{Domain: "Boxes.example.com", hosts: testHosts, grants: testGrants()}
	nav := map[string]string{"Sec-Fetch-Site": "none", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}
	sibling := map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}
	own := map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}
	serve := func(method, u string, hdr map[string]string, cookie string, form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		r := httptest.NewRequest(method, u, body)
		if form != nil {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	cookie := func(w *httptest.ResponseRecorder) *http.Cookie {
		t.Helper()
		cs := w.Result().Cookies()
		if len(cs) == 0 {
			return nil
		}
		c := cs[0]
		if len(cs) != 1 || c.Name != cookieName || !c.Secure || !c.HttpOnly || c.Domain != "" || c.Path != "/" {
			t.Errorf("cookie %+v", cs)
		}
		return c
	}
	loc := func(w *httptest.ResponseRecorder) *url.URL {
		t.Helper()
		u, err := url.Parse(w.Header().Get("Location"))
		if w.Code != http.StatusSeeOther || err != nil {
			t.Fatalf("%d to %q, want a redirect", w.Code, w.Header().Get("Location"))
		}
		return u
	}

	// A page without a token goes to the root's login; a script gets a 401.
	w := serve("GET", "https://pi.b.boxes.example.com/x?y=1", nav, "", nil)
	if u := loc(w); u.Host != "boxes.example.com" || u.Path != loginPath || u.Query().Get("to") != "pi.b.boxes.example.com" || u.Query().Get("next") != "/x?y=1" {
		t.Errorf("no token: to %s", u)
	}
	w = serve("GET", "https://pi.b.boxes.example.com/api", map[string]string{"Sec-Fetch-Dest": "empty"}, "", nil)
	if w.Code != 401 || strings.Contains(w.Body.String(), "<html") || w.Header().Get("WWW-Authenticate") != `Bearer realm="cyac"` {
		t.Errorf("script: %d %q", w.Code, w.Body.String())
	}
	// So does a cookie that no longer works.
	if u := loc(serve("GET", "https://pi.b.boxes.example.com/", nav, "old", nil)); u.Host != "boxes.example.com" {
		t.Errorf("stale cookie: to %s", u)
	}

	// The root opened by hand: the token page.
	if w := serve("GET", root+loginPath, nav, "", nil); w.Code != 401 || !strings.Contains(w.Body.String(), "Establish neural link") {
		t.Errorf("bare root login: %d", w.Code)
	}
	// The root without a token for the host: the token page.
	w = serve("GET", root+loginPath+"?to=pi.b.boxes.example.com&next=/x", sibling, "", nil)
	body := w.Body.String()
	if w.Code != 401 || !strings.Contains(body, "Establish neural link") || !strings.Contains(body, `name="to" value="pi.b.boxes.example.com"`) ||
		!strings.Contains(body, `name="next" value="/x"`) || !strings.Contains(body, `action="`+loginPath+`"`) || strings.Contains(body, "token rejected") {
		t.Errorf("token page: %d\n%s", w.Code, body)
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") || !strings.Contains(body, "url(data:font/woff2;base64,") {
		t.Errorf("token page CSP %q, or no font", w.Header().Get("Content-Security-Policy"))
	}

	// The form: the root keeps the token, and hops to the host with a ticket.
	w = serve("POST", root+loginPath, own, "", url.Values{"token": {"box"}, "to": {"pi.b.boxes.example.com"}, "next": {"/x"}})
	if c := cookie(w); c == nil || c.Value != "box" {
		t.Errorf("root cookie %+v", c)
	}
	hop := loc(w)
	if hop.Host != "pi.b.boxes.example.com" || hop.Path != loginPath || hop.Query().Get("next") != "/x" || hop.Query().Get("ticket") == "" {
		t.Fatalf("hop to %s", hop)
	}
	// A ticket works on its own host only (and is gone after a try
	// anywhere), and once.
	if w := serve("GET", "https://web.b.boxes.example.com"+hop.RequestURI(), sibling, "", nil); cookie(w) != nil {
		t.Error("ticket worked on another host")
	}
	hop = loc(serve("POST", root+loginPath, own, "", url.Values{"token": {"box"}, "to": {"pi.b.boxes.example.com"}, "next": {"/x"}}))
	w = serve("GET", hop.String(), sibling, "", nil)
	if c := cookie(w); c == nil || c.Value != "box" || c.MaxAge != int(cookieAge.Seconds()) || loc(w).String() != "/x" {
		t.Errorf("ticket: cookie %+v, to %s", c, w.Header().Get("Location"))
	}
	if w := serve("GET", hop.String(), sibling, "", nil); cookie(w) != nil || loc(w).Host != "boxes.example.com" {
		t.Error("ticket worked twice")
	}

	// Next host: the root's cookie is enough, if it covers it.
	if u := loc(serve("GET", root+loginPath+"?to=web.b.boxes.example.com", sibling, "box", nil)); u.Host != "web.b.boxes.example.com" {
		t.Errorf("box token to web.b: %s", u)
	}
	if w := serve("GET", root+loginPath+"?to=web.c.boxes.example.com", sibling, "box", nil); w.Code != 401 || strings.Contains(w.Body.String(), "token rejected") {
		t.Errorf("box token to web.c: %d", w.Code)
	}
	// A link adds its token to the root's, newest first; without a host
	// it goes to the splash.
	w = serve("GET", root+loginPath+"?token=all", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, "box.old", nil)
	if c := cookie(w); c == nil || c.Value != "all.box" || loc(w).String() != "/" {
		t.Errorf("link: cookie %+v, to %s", c, w.Header().Get("Location"))
	}
	// A cookie for a token that expires sooner goes with it.
	hop = loc(serve("GET", root+loginPath+"?to=web.c.boxes.example.com", sibling, "all", nil))
	if c := cookie(serve("GET", hop.String(), sibling, "", nil)); c == nil || c.MaxAge > 3600 || c.MaxAge < 3500 {
		t.Errorf("short-lived token's cookie %+v", c)
	}
	// A ticket for a token that went since doesn't work.
	hop = loc(serve("GET", root+loginPath+"?to=web.c.boxes.example.com", sibling, "cee", nil))
	delete(s.grants, token.Hash("cee"))
	if w := serve("GET", hop.String(), sibling, "", nil); cookie(w) != nil || loc(w).Host != "boxes.example.com" {
		t.Error("ticket outlived its token")
	}
	// An old per-host link goes through the root.
	if u := loc(serve("GET", "https://pi.b.boxes.example.com"+loginPath+"?token=tok", nav, "", nil)); u.Host != "boxes.example.com" || u.Query().Get("token") != "tok" || u.Query().Get("to") != "pi.b.boxes.example.com" {
		t.Errorf("old link: to %s", u)
	}

	// Tokens that don't open the host, or anything, are rejected.
	for _, tok := range []string{"tok", "old", "nope"} {
		w := serve("POST", root+loginPath, own, "", url.Values{"token": {tok}, "to": {"web.b.boxes.example.com"}, "next": {"/y"}})
		if w.Code != 401 || cookie(w) != nil || !strings.Contains(w.Body.String(), "token rejected") || !strings.Contains(w.Body.String(), `value="/y"`) {
			t.Errorf("%q for web.b: %d", tok, w.Code)
		}
	}
	if w := serve("GET", root+loginPath+"?to=nope.boxes.example.com", nav, "all", nil); w.Code != 404 {
		t.Errorf("unknown host: %d", w.Code)
	}
	// Next stays on the host.
	for _, c := range []struct{ next, want string }{
		{"/a?b=1", "/a?b=1"}, {"//evil.example", "/"}, {"/\\evil.example", "/"}, {"/\t/evil.example", "/"},
		{"https://evil.example/", "/"}, {loginPath + "?token=x", "/"}, {"", "/"},
	} {
		hop := loc(serve("POST", root+loginPath, own, "", url.Values{"token": {"tok"}, "to": {"pi.b.boxes.example.com"}, "next": {c.next}}))
		if got := loc(serve("GET", hop.String(), sibling, "", nil)).String(); got != c.want {
			t.Errorf("next %q: to %q, want %q", c.next, got, c.want)
		}
	}
	// A body that doesn't parse sets nothing, even with a valid token in it.
	r := httptest.NewRequest("POST", root+loginPath, strings.NewReader("token=tok&next=%zz"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 400 || cookie(w) != nil {
		t.Errorf("malformed form: %d", w.Code)
	}
	// Other pages can't post a token, or log in inside a frame.
	for _, hdr := range []map[string]string{
		{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"},
		{"Origin": "https://evil.boxes.example.com"},
	} {
		if w := serve("POST", root+loginPath, hdr, "", url.Values{"token": {"tok"}}); w.Code != 403 || cookie(w) != nil {
			t.Errorf("post from elsewhere %q: %d", hdr, w.Code)
		}
	}
	framed := map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}
	if w := serve("GET", root+loginPath+"?token=all", framed, "", nil); w.Code != 403 || cookie(w) != nil {
		t.Errorf("framed root login: %d", w.Code)
	}
	hop = loc(serve("GET", root+loginPath+"?to=web.c.boxes.example.com", sibling, "all", nil))
	if w := serve("GET", hop.String(), framed, "", nil); w.Code != 403 || cookie(w) != nil {
		t.Errorf("framed ticket: %d", w.Code)
	}
}
