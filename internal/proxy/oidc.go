package proxy

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// Signing in with OpenID Connect (authorization code flow with PKCE).
// There is one client, and its one redirect URI is on the root domain:
//
//  1. A box host without a session sets a nonce cookie on itself and
//     sends the browser to the root domain's oidcLogin, with only the
//     nonce's hash.
//  2. The root domain keeps the flow (state, PKCE verifier, where to go
//     back, the nonce's hash) in a cookie of its own, and sends the
//     browser to the issuer.
//  3. The issuer comes back to the root domain's oidcCallback, which
//     checks the ID token and the group and sends the browser back to the
//     box host with a ticket for that host and nonce hash.
//  4. The box host's oidcFinish takes the ticket only with the nonce
//     cookie it set in 1, and trades both for its own session cookie.
//
// So a ticket is good for one host, for one minute, in the browser that
// asked for it, and once: a leaked URL alone gets no one in. Every
// cookie is __Host-, so no other host can set or read it, and a session
// is checked like the token cookie (see fromElsewhere).
//
// Everything the proxy hands the browser is HMAC-signed with a key in its
// state dir, not stored; sessions last sessionTTL, so taking someone out
// of the group takes that long to lock them out (or replace the key).
const (
	oidcPrefix    = "/__cyac/oidc/"
	flowCookie    = "__Host-cyac_oidc_" // + state, on the root domain, one per login
	nonceCookie   = "__Host-cyac_oidc"  // on a box host, for one login
	sessionCookie = "__Host-cyac_session"
	sessionTTL    = 12 * time.Hour
	flowTTL       = 10 * time.Minute
	groupsClaim   = "groups"
)

// issuerClient talks to the issuer: discovery, its keys and the code
// exchange. A hung issuer mustn't hold sign-ins forever.
var issuerClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if err := checkHTTPS(r.URL.String()); err != nil {
			return err
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	},
}

// InsecureIssuerEnv, set to 1, lets the issuer be plain http. The client
// secret, codes, ID tokens and the keys that sign them then cross the
// network in the clear, so anyone on the path can sign in as anyone.
const InsecureIssuerEnv = "CYAC_OIDC_INSECURE_HTTP_ISSUER_SENDS_CLIENT_SECRET_IN_CLEARTEXT"

// checkHTTPS refuses a URL of the issuer's that isn't https, unless
// InsecureIssuerEnv says otherwise.
func checkHTTPS(u string) error {
	if strings.HasPrefix(u, "https://") || os.Getenv(InsecureIssuerEnv) == "1" {
		return nil
	}
	return fmt.Errorf("oidc: %q is not https (see %s)", u, InsecureIssuerEnv)
}

// OIDC is the proxy's one OpenID Connect client. Anyone in Group may use
// every exposed host.
type OIDC struct {
	Issuer, ClientID, ClientSecret string
	// Group is who gets in: a member of the groups claim. Keycloak's
	// "full group path" gives "/name"; a leading slash on either side is
	// ignored.
	Group string
	// Key signs flows, tickets and sessions.
	Key []byte

	// Discovered on first use, not at start, so the proxy serves tokens
	// while the issuer is down.
	mu       sync.Mutex
	endpoint oauth2.Endpoint
	verifier *oidc.IDTokenVerifier
}

// LoadOrCreateKey reads the signing key at path, making one on first use.
func LoadOrCreateKey(path string) ([]byte, error) {
	if k, err := os.ReadFile(path); err == nil && len(k) == 32 {
		return k, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	k := make([]byte, 32)
	rand.Read(k)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return k, os.WriteFile(path, k, 0o600)
}

func (o *OIDC) discover(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.verifier != nil {
		return nil
	}
	if err := checkHTTPS(o.Issuer); err != nil {
		return err
	}
	// The provider keeps the client for fetching keys later.
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, issuerClient), o.Issuer)
	if err != nil {
		return err
	}
	// The secret goes to the token endpoint, and the keys decide who is
	// who; the browser goes to the auth endpoint.
	var meta struct {
		JWKS string `json:"jwks_uri"`
	}
	if err := p.Claims(&meta); err != nil {
		return err
	}
	for _, u := range []string{p.Endpoint().TokenURL, p.Endpoint().AuthURL, meta.JWKS} {
		if err := checkHTTPS(u); err != nil {
			return err
		}
	}
	o.endpoint, o.verifier = p.Endpoint(), p.Verifier(&oidc.Config{ClientID: o.ClientID})
	return nil
}

func (o *OIDC) config(domain string) *oauth2.Config {
	return &oauth2.Config{
		ClientID: o.ClientID, ClientSecret: o.ClientSecret, Endpoint: o.endpoint,
		RedirectURL: "https://" + domain + oidcPrefix + "callback",
		Scopes:      []string{oidc.ScopeOpenID},
	}
}

// sealed is what the proxy hands the browser: a flow, a ticket or a
// session, told apart by Kind.
type sealed struct {
	Kind     string `json:"k"`
	Host     string `json:"h"`            // the box host it is for
	Next     string `json:"n,omitempty"`  // flow, ticket: path to go back to
	Nonce    string `json:"nh,omitempty"` // flow, ticket: hash of the box host's nonce cookie
	Verifier string `json:"v,omitempty"`  // flow: PKCE
	Sub      string `json:"s,omitempty"`  // ticket, session
	Exp      int64  `json:"x"`
}

func (o *OIDC) seal(c sealed, ttl time.Duration) string {
	c.Exp = time.Now().Add(ttl).Unix()
	b, _ := json.Marshal(c)
	p := base64.RawURLEncoding.EncodeToString(b)
	return p + "." + base64.RawURLEncoding.EncodeToString(o.mac(p))
}

func (o *OIDC) open(s, kind string) (c sealed, ok bool) {
	p, sig, _ := strings.Cut(s, ".")
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, o.mac(p)) {
		return c, false
	}
	b, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil || json.Unmarshal(b, &c) != nil {
		return c, false
	}
	return c, c.Kind == kind && time.Now().Unix() < c.Exp
}

func (o *OIDC) mac(p string) []byte {
	m := hmac.New(sha256.New, o.Key)
	m.Write([]byte(p))
	return m.Sum(nil)
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// session reports whether r carries a session for its own host. It is
// false on a nil *OIDC.
func (o *OIDC) session(r *http.Request) bool {
	if o == nil {
		return false
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	s, ok := o.open(c.Value, "session")
	return ok && s.Host == hostname(r.Host)
}

// oidcStart, on a box host, starts a login that comes back to next.
func (s *Server) oidcStart(w http.ResponseWriter, r *http.Request, next string) {
	n := rand.Text()
	http.SetCookie(w, &http.Cookie{
		Name: nonceCookie, Value: n, Path: "/", MaxAge: int(flowTTL.Seconds()),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	q := url.Values{"host": {hostname(r.Host)}, "next": {localPath(next)}, "nonce": {hash(n)}}
	http.Redirect(w, r, "https://"+s.Domain+oidcPrefix+"login?"+q.Encode(), http.StatusSeeOther)
}

// oidcRoot serves the root domain's part: login and callback.
func (s *Server) oidcRoot(w http.ResponseWriter, r *http.Request) {
	switch strings.TrimPrefix(r.URL.Path, oidcPrefix) {
	case "login":
		s.oidcLogin(w, r)
	case "callback":
		s.oidcCallback(w, r)
	default:
		http.NotFound(w, r)
	}
}

// oidcLogin, on the root domain, keeps the flow in a cookie and sends the
// browser to the issuer.
func (s *Server) oidcLogin(w http.ResponseWriter, r *http.Request) {
	o := s.OIDC
	q := r.URL.Query()
	host, nonce := hostname(q.Get("host")), q.Get("nonce")
	if _, ok := s.lookup(host); !ok || len(nonce) != 43 {
		http.Error(w, "bad login request", http.StatusBadRequest)
		return
	}
	if err := o.discover(r.Context()); err != nil {
		log.Printf("oidc: %v", err)
		http.Error(w, "sign-in is unavailable", http.StatusBadGateway)
		return
	}
	state, verifier := rand.Text(), oauth2.GenerateVerifier()
	http.SetCookie(w, &http.Cookie{
		Name:  flowCookie + state,
		Value: o.seal(sealed{Kind: "flow", Host: host, Next: localPath(q.Get("next")), Nonce: nonce, Verifier: verifier}, flowTTL),
		Path:  "/", MaxAge: int(flowTTL.Seconds()), HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, o.config(s.Domain).AuthCodeURL(state, oidc.Nonce(state), oauth2.S256ChallengeOption(verifier)), http.StatusSeeOther)
}

// oidcCallback, on the root domain, checks the issuer's answer and sends
// the browser back to its box host with a ticket.
func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	o := s.OIDC
	q := r.URL.Query()
	state := q.Get("state")
	c, err := r.Cookie(flowCookie + state)
	if err != nil || state == "" {
		http.Error(w, "no sign-in in progress", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: flowCookie + state, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true})
	f, ok := o.open(c.Value, "flow")
	if !ok {
		http.Error(w, "sign-in expired", http.StatusBadRequest)
		return
	}
	if e := q.Get("error"); e != "" {
		http.Error(w, "sign-in failed: "+e, http.StatusForbidden)
		return
	}
	if err := o.discover(r.Context()); err != nil {
		log.Printf("oidc: %v", err)
		http.Error(w, "sign-in is unavailable", http.StatusBadGateway)
		return
	}
	tok, err := o.config(s.Domain).Exchange(oidc.ClientContext(r.Context(), issuerClient), q.Get("code"), oauth2.VerifierOption(f.Verifier))
	if err != nil {
		log.Printf("oidc: exchange: %v", err)
		http.Error(w, "sign-in failed", http.StatusForbidden)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := o.verifier.Verify(r.Context(), raw)
	if err != nil || idt.Nonce != state {
		log.Printf("oidc: id token: %v", err)
		http.Error(w, "sign-in failed", http.StatusForbidden)
		return
	}
	var claims map[string]json.RawMessage
	var groups []string
	if err := idt.Claims(&claims); err != nil || json.Unmarshal(claims[groupsClaim], &groups) != nil ||
		!slices.ContainsFunc(groups, func(g string) bool { return strings.TrimPrefix(g, "/") == strings.TrimPrefix(o.Group, "/") }) {
		log.Printf("oidc: %s is not in group %q", idt.Subject, o.Group)
		http.Error(w, "not allowed", http.StatusForbidden)
		return
	}
	t := o.seal(sealed{Kind: "ticket", Host: f.Host, Next: f.Next, Nonce: f.Nonce, Sub: idt.Subject}, time.Minute)
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, "https://"+f.Host+oidcPrefix+"finish?t="+url.QueryEscape(t), http.StatusSeeOther)
}

// oidcFinish, on a box host, trades a ticket and the nonce cookie that
// started it for a session.
func (s *Server) oidcFinish(w http.ResponseWriter, r *http.Request) {
	o := s.OIDC
	t, ok := o.open(r.URL.Query().Get("t"), "ticket")
	n, err := r.Cookie(nonceCookie)
	if !ok || err != nil || t.Host != hostname(r.Host) || !hmac.Equal([]byte(hash(n.Value)), []byte(t.Nonce)) {
		http.Error(w, "sign-in failed", http.StatusForbidden)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: nonceCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true})
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: o.seal(sealed{Kind: "session", Host: t.Host, Sub: t.Sub}, sessionTTL),
		Path: "/", MaxAge: int(sessionTTL.Seconds()), HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, localPath(t.Next), http.StatusSeeOther)
}
