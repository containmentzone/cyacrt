// Package proxy is the HTTP front door. It is closed by default: a request
// reaches a box only if its Host is one of the hosts of a box exposed with
// `cyac expose` (see Hosts), and it carries that host's token; a browser
// without one gets a page asking for it (see askToken). The root domain
// itself gets a splash page.
//
// Every host sits under one root domain, so to a browser they are all the
// same site: cookies can be scoped to the root, and SameSite does nothing
// between boxes. The proxy can't make the root a public suffix, so it
// stands in for one where it can: it refuses cookie-authenticated requests
// that another host started (see fromElsewhere), keeps its own cookie on
// one host (__Host-), and keeps boxes' cookies on their own host too.
package proxy

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containmentzone/cyacrt/internal/conf"
	"github.com/containmentzone/cyacrt/internal/lease"
)

const (
	// cookieName's __Host- prefix makes browsers refuse it with a Domain,
	// so no other host can set or shadow it.
	cookieName = "__Host-cyac_token"
	loginPath  = "/__cyac/login"
)

// splash is what the bare root domain shows.
//
//go:embed splash.html
var splash []byte

// Route exposes a box's named ports. Nothing is reachable without one.
type Route struct {
	// Ports maps names to ports in the box; see Hosts.
	Ports map[string]int `json:"ports,omitempty"`
	// Tokens maps the same names to their bearer tokens, kept until
	// regenerated (the route file is root's, 0600). A name without one
	// isn't served.
	Tokens map[string]string `json:"tokens,omitempty"`
}

// Hosts returns the hosts box answers at under domain, with their ports:
// <name>.<box>.<domain> for each named port.
func Hosts(box, domain string, r Route) map[string]int {
	hosts := map[string]int{}
	for name, port := range r.Ports {
		hosts[Host(name, box, domain)] = port
	}
	return hosts
}

// Host is where port name of box answers: <name>.<box>.<domain>.
func Host(name, box, domain string) string {
	return strings.ToLower(name + "." + box + "." + domain)
}

// Target is where an exposed host goes: a port on a box's own address,
// and the hash of the host's token.
type Target struct {
	Box       string
	Addr      netip.AddrPort
	TokenHash string
}

// Table is the daemon's list of exposed hosts, from the routes, the conf
// and the leases. The proxy only ever sees the hosts and their token
// hashes, and reaches a box by asking the daemon for a host (see
// ServeBroker), so it can't reach anything that isn't exposed.
type Table struct {
	Conf   string // conf dir: where boxes come from
	Leases string // lease dir: where their addresses come from (see package lease)
	Routes string // route dir (see SaveRoute)
	// Domain is the root domain; port p of box b answers at <p>.<b>.<Domain>.
	Domain string

	reloadMu sync.Mutex // one Reload at a time, so an older read can't publish last
	mu       sync.RWMutex
	hosts    map[string]Target // by lowercased host
}

// Reload rebuilds the table from the routes and the conf. A route whose
// box is gone from the conf is kept on disk but not served.
func (t *Table) Reload() error {
	t.reloadMu.Lock()
	defer t.reloadMu.Unlock()
	c, _, err := conf.Load(t.Conf)
	if err != nil {
		return err
	}
	if err := lease.Read(t.Leases, c); err != nil {
		return err
	}
	saved, err := LoadRoutes(t.Routes)
	if err != nil {
		return err
	}
	hosts := map[string]Target{}
	for name, r := range saved {
		b := c.Boxes[name]
		if b == nil || !b.Address.IsValid() { // gone, or never started
			continue
		}
		for pname, port := range r.Ports {
			tok := r.Tokens[pname]
			if tok == "" {
				continue
			}
			sum := sha256.Sum256([]byte(tok))
			hosts[Host(pname, name, t.Domain)] = Target{
				Box: name, Addr: netip.AddrPortFrom(b.Address, uint16(port)), TokenHash: hex.EncodeToString(sum[:]),
			}
		}
	}
	t.mu.Lock()
	t.hosts = hosts
	t.mu.Unlock()
	return nil
}

// Lookup returns where host goes, if it is exposed.
func (t *Table) Lookup(host string) (Target, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	tg, ok := t.hosts[hostname(host)]
	return tg, ok
}

// Exposed is what the proxy knows of an exposed host: its token hash,
// and the port behind it, which keeps connections to an old port out of
// the pool when it changes.
type Exposed struct {
	TokenHash string `json:"token_hash"`
	Port      uint16 `json:"port"`
}

// exposed returns every exposed host.
func (t *Table) exposed() map[string]Exposed {
	t.mu.RLock()
	defer t.mu.RUnlock()
	m := make(map[string]Exposed, len(t.hosts))
	for h, tg := range t.hosts {
		m[h] = Exposed{TokenHash: tg.TokenHash, Port: tg.Addr.Port()}
	}
	return m
}

// staleAfter is how long the proxy trusts the hosts it last got from the
// daemon: a few missed refreshes, so a token the daemon revoked can't
// outlive a daemon that stopped answering.
const staleAfter = 15 * time.Second

// Server is the proxy. It runs as its own unprivileged user, on no box's
// network: the daemon tells it the exposed hosts and hands it
// connections to them (see ServeBroker).
type Server struct {
	Domain string // the root domain
	Broker string // the daemon's broker socket

	refreshMu sync.Mutex
	tried     time.Time // last refresh
	mu        sync.RWMutex
	fresh     time.Time          // last successful refresh
	hosts     map[string]Exposed // by lowercased host

	once      sync.Once
	transport *http.Transport
	// dial connects to an exposed host's port; the broker unless a test
	// says.
	dial func(ctx context.Context, host string, port uint16) (net.Conn, error)
}

// Refresh fetches the exposed hosts from the daemon.
func (s *Server) Refresh() error {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	return s.refresh()
}

func (s *Server) refresh() error {
	s.tried = time.Now()
	hosts, err := fetchHosts(s.Broker)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.hosts, s.fresh = hosts, s.tried
	s.mu.Unlock()
	return nil
}

// LoadRoutes reads the routes in dir, one <box>.json each.
func LoadRoutes(dir string) (map[string]Route, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	routes := map[string]Route{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var r Route
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		routes[strings.TrimSuffix(filepath.Base(f), ".json")] = r
	}
	return routes, nil
}

// SaveRoute stores box name's route in dir, or removes it if r is nil.
func SaveRoute(dir, name string, r *Route) error {
	if !conf.ValidName(name) {
		return fmt.Errorf("invalid box name %q", name)
	}
	path := filepath.Join(dir, name+".json")
	if r == nil {
		return os.Remove(path)
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func hostname(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(host)
}

func (s *Server) isRoot(host string) bool {
	return hostname(host) == strings.ToLower(s.Domain)
}

// lookup returns host, if it is exposed. A host it doesn't know may have
// been exposed since the last refresh, so it asks the daemon again, at
// most once a second.
func (s *Server) lookup(host string) (Exposed, bool) {
	host = hostname(host)
	if h, ok := s.cached(host); ok || s.Broker == "" {
		return h, ok
	}
	s.refreshMu.Lock()
	if time.Since(s.tried) > time.Second {
		if err := s.refresh(); err != nil {
			log.Printf("proxy: %v", err)
		}
	}
	s.refreshMu.Unlock()
	return s.cached(host)
}

func (s *Server) cached(host string) (Exposed, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.Broker != "" && time.Since(s.fresh) > staleAfter {
		return Exposed{}, false
	}
	h, ok := s.hosts[host]
	return h, ok
}

// boxTransport reaches boxes through connections the daemon opens. Boxes
// are local, so connecting is quick or not happening; a box gets a
// minute to start answering, and once it does, bodies (uploads, streams,
// websockets) take as long as they take.
func (s *Server) boxTransport() *http.Transport {
	s.once.Do(func() {
		dial := s.dial
		if dial == nil {
			dial = func(ctx context.Context, host string, port uint16) (net.Conn, error) {
				return dialBroker(ctx, s.Broker, host, port)
			}
		}
		s.transport = &http.Transport{
			Proxy: nil, // never an outbound proxy from the environment
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				p, err := strconv.ParseUint(port, 10, 16)
				if err != nil {
					return nil, err
				}
				return dial(ctx, host, uint16(p))
			},
			ResponseHeaderTimeout: time.Minute,
			ExpectContinueTimeout: time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   16,
		}
	})
	return s.transport
}

// HostPolicy only lets ACME issue certificates for the root domain and
// exposed hosts.
func (s *Server) HostPolicy(_ context.Context, host string) error {
	if _, ok := s.lookup(host); !ok && !s.isRoot(host) {
		return errors.New("unknown host")
	}
	return nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Opt every host out of document.domain and into its own agent cluster.
	w.Header().Set("Origin-Agent-Cluster", "?1")
	if s.isRoot(r.Host) && r.URL.Path == "/" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(splash)
		return
	}
	h, ok := s.lookup(r.Host)
	if !ok {
		http.NotFound(w, r)
		return
	}

	if r.URL.Path == loginPath {
		s.login(w, r, h.TokenHash)
		return
	}

	tok, src := tokenFrom(r, h.TokenHash)
	if !validToken(h.TokenHash, tok) {
		askToken(w, r, r.URL.RequestURI(), tok != "")
		return
	}
	// Browsers add the cookie, and remembered basic auth, to requests from
	// any host under the root, box or not; only this host's own pages may
	// use them. A bearer token is never added for you.
	if (src == fromCookie || src == fromBasic) && fromElsewhere(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}

	rp := &httputil.ReverseProxy{
		Transport: s.boxTransport(),
		Rewrite: func(pr *httputil.ProxyRequest) {
			// The transport asks the daemon for this host and port (see
			// ServeBroker), and the port keys its connection pool.
			pr.SetURL(&url.URL{Scheme: "http", Host: net.JoinHostPort(hostname(pr.In.Host), strconv.Itoa(int(h.Port)))})
			pr.Out.Host = pr.In.Host // apps see the public hostname
			pr.SetXForwarded()
			for k := range pr.Out.Header {
				if strings.HasPrefix(http.CanonicalHeaderKey(k), "X-Cyac-") {
					pr.Out.Header.Del(k)
				}
			}
			// Our credentials are for the proxy, not the box. An
			// Authorization header that wasn't our token is the app's.
			pr.Out.Header.Del(exeHeader)
			if src == fromBasic || src == fromBearer {
				pr.Out.Header.Del("Authorization")
			}
			stripCookies(pr.Out, cookieName)
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Origin-Agent-Cluster") // ours is already set
			// What we let through depends on fetch metadata, so a browser
			// mustn't hand a sibling what it cached for this host's pages.
			resp.Header.Add("Vary", "Sec-Fetch-Site, Sec-Fetch-Mode, Sec-Fetch-Dest")
			for i, c := range resp.Header["Set-Cookie"] {
				resp.Header["Set-Cookie"][i] = hostOnly(c)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("proxy %s: %v", r.Host, err)
			boxUnavailable(w, r)
		},
	}
	rp.ServeHTTP(w, r)
}

// login trades a token for a cookie, so browsers needn't send it again:
// from the token page's form (POST token and next), or from a link
// (GET ?token=, as `cyac expose` prints).
func (s *Server) login(w http.ResponseWriter, r *http.Request, hash string) {
	var tok, next string
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		tok, next = r.URL.Query().Get("token"), "/"
	case http.MethodPost:
		// Only this host's own page may post here; a page elsewhere could
		// otherwise sign the browser in with a token of its choosing.
		if fromElsewhere(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		tok, next = r.PostForm.Get("token"), r.PostForm.Get("next")
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !validToken(hash, tok) {
		askToken(w, r, next, tok != "")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: tok, Path: "/",
		MaxAge:   30 * 24 * 3600, // the token outlives browser restarts; regen revokes it
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, localPath(next), http.StatusSeeOther)
}

// Where a token came from. Browsers add the cookie and remembered basic
// auth for you; bearer tokens and our own headers they never do.
const (
	fromCookie = iota
	fromBasic  // Authorization: Basic
	fromBearer // Authorization: Bearer
	fromHeader // X-Cyac-Authorization or X-Exedev-Authorization
)

// The headers that carry only our token, so Authorization can stay the
// app's: ours, and exe.dev's, so clients written for it work unchanged.
const (
	cyacHeader = "X-Cyac-Authorization"
	exeHeader  = "X-Exedev-Authorization"
)

// tokenFrom finds the token for a host whose token hashes to hash: a
// bearer token in X-Cyac-Authorization or X-Exedev-Authorization, else a
// bearer token or basic-auth password in Authorization if it is this
// host's token (otherwise it belongs to the app), else the cookie.
func tokenFrom(r *http.Request, hash string) (tok string, src int) {
	for _, k := range []string{cyacHeader, exeHeader} {
		if v := r.Header.Get(k); v != "" {
			v, _ = strings.CutPrefix(v, "Bearer ")
			return v, fromHeader
		}
	}
	if v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && validToken(hash, v) {
		return v, fromBearer
	}
	if _, pw, ok := r.BasicAuth(); ok && validToken(hash, pw) {
		return pw, fromBasic
	}
	if c, err := r.Cookie(cookieName); err == nil {
		return c.Value, fromCookie
	}
	return "", fromCookie
}

func validToken(hash, tok string) bool {
	if tok == "" || hash == "" {
		return false
	}
	sum := sha256.Sum256([]byte(tok))
	return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(hash)) == 1
}

// fromElsewhere reports whether a page on another origin started r, such
// as another box's page fetching from or opening a websocket to this one.
// A link or redirect from elsewhere may still open a page here, but not
// inside a frame.
func fromElsewhere(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return false
	case "":
		// Not a browser, or one too old to say: go by Origin, which
		// browsers send with websockets and anything but GET and HEAD.
		o := r.Header.Get("Origin")
		if o == "" {
			return false
		}
		u, err := url.Parse(o)
		return err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, r.Host)
	default:
		safe := r.Method == http.MethodGet || r.Method == http.MethodHead
		return !safe || r.Header.Get("Sec-Fetch-Mode") != "navigate" ||
			r.Header.Get("Sec-Fetch-Dest") != "document"
	}
}

// hostOnly drops the Domain attribute from a Set-Cookie value, so a box
// can't set cookies for its siblings or the root.
func hostOnly(setCookie string) string {
	parts := strings.Split(setCookie, ";")
	kept := parts[:1]
	for _, p := range parts[1:] {
		name, _, _ := strings.Cut(p, "=")
		if !strings.EqualFold(strings.TrimSpace(name), "domain") {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, ";")
}

func stripCookies(r *http.Request, names ...string) {
	cookies := r.Cookies()
	r.Header.Del("Cookie")
	for _, c := range cookies {
		if !slices.Contains(names, c.Name) {
			r.AddCookie(c)
		}
	}
}
