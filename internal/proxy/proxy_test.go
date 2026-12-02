package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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
)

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
	if err := SaveRoute(routes, "a", &Route{Ports: map[string]int{"web": 8080}, Tokens: map[string]string{"web": "ta"}}); err != nil {
		t.Fatal(err)
	}
	// "old" has no token: not served.
	if err := SaveRoute(routes, "b", &Route{Ports: map[string]int{"ui": 80, "api": 3000, "old": 1},
		Tokens: map[string]string{"ui": "tui", "api": "tapi"}}); err != nil {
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
	if tg, ok := s.Lookup("Web.A.boxes.example.com:443"); !ok || tg.Box != "a" || tg.Addr.String() != "10.42.0.3:8080" {
		t.Errorf("a: %+v, %v", tg, ok)
	}
	for host, want := range map[string]struct {
		port int
		tok  string
	}{
		"ui.b.boxes.example.com":  {80, "tui"},
		"api.b.boxes.example.com": {3000, "tapi"},
	} {
		tg, ok := s.Lookup(host)
		if !ok || int(tg.Addr.Port()) != want.port || !validToken(tg.TokenHash, want.tok) || tg.Addr.Addr().String() != "10.42.0.4" {
			t.Errorf("%s: %+v, %v", host, tg, ok)
		}
	}
	for _, host := range []string{"b.boxes.example.com", "x.b.boxes.example.com", "old.b.boxes.example.com", "web.gone.boxes.example.com"} {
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
	sum := sha256.Sum256([]byte("tok"))
	s := &Server{Domain: "boxes.example.com", hosts: map[string]Exposed{"pi.b.boxes.example.com": {TokenHash: hex.EncodeToString(sum[:]), Port: 80}},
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
	sum := sha256.Sum256([]byte("tok"))
	s := &Server{Domain: "boxes.example.com", hosts: map[string]Exposed{"pi.b.boxes.example.com": {TokenHash: hex.EncodeToString(sum[:]), Port: 80}},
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
		{"app bearer alone", map[string]string{"Authorization": "Bearer app"}, false, 401, ""},
		{"cyac header from anywhere", map[string]string{"Sec-Fetch-Site": "cross-site", "X-Cyac-Authorization": "tok"}, false, 200, ""},
		{"app bearer, cookie, from elsewhere", map[string]string{"Sec-Fetch-Site": "cross-site", "Authorization": "Bearer app"}, true, 403, ""},
	} {
		got = nil
		r := httptest.NewRequest("GET", "https://pi.b.boxes.example.com/", nil)
		for k, v := range c.hdr {
			r.Header.Set(k, v)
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
		if a := got.Get("Authorization"); a != c.wantAuth {
			t.Errorf("%s: box got Authorization %q, want %q", c.name, a, c.wantAuth)
		}
		for _, k := range []string{"X-Cyac-Authorization", "X-Exedev-Authorization"} {
			if got.Get(k) != "" {
				t.Errorf("%s: box got %s", c.name, k)
			}
		}
	}
}

func TestLoginCookie(t *testing.T) {
	sum := sha256.Sum256([]byte("tok"))
	s := &Server{Domain: "boxes.example.com", hosts: map[string]Exposed{"pi.b.boxes.example.com": {TokenHash: hex.EncodeToString(sum[:]), Port: 80}}}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "https://pi.b.boxes.example.com"+loginPath+"?token=tok", nil))
	c := w.Result().Cookies()
	if len(c) != 1 || c[0].Name != cookieName || !c[0].Secure || c[0].Domain != "" || c[0].Path != "/" {
		t.Errorf("login cookie %+v", c)
	}
}

// The proxy learns the exposed hosts from the broker and gets its
// connections to boxes from it; a host that isn't exposed gets nothing.
func TestBroker(t *testing.T) {
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "box at %s", r.Host)
	}))
	defer box.Close()
	sum := sha256.Sum256([]byte("tok"))
	table := &Table{hosts: map[string]Target{
		"web.a.boxes.example.com": {Box: "a", Addr: netip.MustParseAddrPort("10.42.0.3:8080"), TokenHash: hex.EncodeToString(sum[:])},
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
		hosts: map[string]Exposed{"web.a.boxes.example.com": {TokenHash: "x", Port: 80}}, fresh: time.Now()}
	if _, ok := s.lookup("web.a.boxes.example.com"); !ok {
		t.Fatal("fresh host not served")
	}
	s.fresh = time.Now().Add(-staleAfter - time.Second)
	if _, ok := s.lookup("web.a.boxes.example.com"); ok {
		t.Error("stale host served")
	}
}

// A browser without a token gets the token page, never a basic-auth
// challenge; the page posts the token back to its own host, which sets
// the cookie and returns to where the browser was going.
func TestTokenPage(t *testing.T) {
	sum := sha256.Sum256([]byte("tok"))
	s := &Server{Domain: "boxes.example.com", hosts: map[string]Exposed{"pi.b.boxes.example.com": {TokenHash: hex.EncodeToString(sum[:]), Port: 80}}}
	const host = "https://pi.b.boxes.example.com"
	nav := map[string]string{"Sec-Fetch-Site": "none", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}
	serve := func(r *http.Request, hdr map[string]string) *httptest.ResponseRecorder {
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}

	w := serve(httptest.NewRequest("GET", host+"/a?b=1", nil), nav)
	body := w.Body.String()
	if w.Code != 401 || w.Header().Get("WWW-Authenticate") != `Bearer realm="cyac"` ||
		!strings.Contains(body, "Establish neural link") || !strings.Contains(body, `name="next" value="/a?b=1"`) ||
		!strings.Contains(body, `action="`+loginPath+`"`) || strings.Contains(body, "token rejected") {
		t.Errorf("token page: %d %q\n%s", w.Code, w.Header(), body)
	}
	if !strings.Contains(body, "url(data:font/woff2;base64,") {
		t.Error("font not inlined")
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Errorf("CSP %q", w.Header().Get("Content-Security-Policy"))
	}

	// Not a browser page: plain text, and still no basic challenge.
	w = serve(httptest.NewRequest("GET", host+"/api", nil), map[string]string{"Sec-Fetch-Dest": "empty", "Accept": "text/html"})
	if w.Code != 401 || strings.Contains(w.Body.String(), "<html") || w.Header().Get("WWW-Authenticate") != `Bearer realm="cyac"` {
		t.Errorf("fetch: %d %q", w.Code, w.Body.String())
	}

	// A cookie that's no longer right (regenerated) says so.
	r := httptest.NewRequest("GET", host+"/", nil)
	r.AddCookie(&http.Cookie{Name: cookieName, Value: "old"})
	if w = serve(r, nav); w.Code != 401 || !strings.Contains(w.Body.String(), "token rejected") {
		t.Errorf("stale cookie: %d", w.Code)
	}

	post := func(form url.Values, hdr map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", host+loginPath, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return serve(r, hdr)
	}
	own := map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}
	for _, c := range []struct{ next, want string }{
		{"/a?b=1", "/a?b=1"}, {"//evil.example", "/"}, {"/\\evil.example", "/"}, {"/\t/evil.example", "/"},
		{"https://evil.example/", "/"}, {loginPath + "?token=x", "/"}, {"", "/"},
	} {
		w := post(url.Values{"token": {"tok"}, "next": {c.next}}, own)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != c.want {
			t.Errorf("next %q: %d to %q, want %q", c.next, w.Code, w.Header().Get("Location"), c.want)
		}
		if ck := w.Result().Cookies(); len(ck) != 1 || ck[0].Name != cookieName || ck[0].Value != "tok" || !ck[0].Secure || !ck[0].HttpOnly || ck[0].Domain != "" {
			t.Errorf("next %q: cookie %+v", c.next, ck)
		}
	}
	w = post(url.Values{"token": {"nope"}, "next": {"/x"}}, own)
	if w.Code != 401 || len(w.Result().Cookies()) != 0 || !strings.Contains(w.Body.String(), "token rejected") ||
		!strings.Contains(w.Body.String(), `value="/x"`) {
		t.Errorf("wrong token: %d %q", w.Code, w.Result().Cookies())
	}
	// A body that doesn't parse sets nothing, even with a valid token in it.
	r = httptest.NewRequest("POST", host+loginPath, strings.NewReader("token=tok&next=%zz"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if w := serve(r, own); w.Code != 400 || len(w.Result().Cookies()) != 0 {
		t.Errorf("malformed form: %d %q", w.Code, w.Result().Cookies())
	}
	// Another host's page can't post a token here, right or wrong.
	for _, hdr := range []map[string]string{
		{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"},
		{"Origin": "https://evil.boxes.example.com"},
	} {
		if w := post(url.Values{"token": {"tok"}}, hdr); w.Code != 403 || len(w.Result().Cookies()) != 0 {
			t.Errorf("post from elsewhere %q: %d", hdr, w.Code)
		}
	}
}

// A box that doesn't answer gets the unavailable page in a browser, and
// plain text otherwise.
func TestUnavailablePage(t *testing.T) {
	sum := sha256.Sum256([]byte("tok"))
	s := &Server{Domain: "boxes.example.com", hosts: map[string]Exposed{"pi.b.boxes.example.com": {TokenHash: hex.EncodeToString(sum[:]), Port: 80}},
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
