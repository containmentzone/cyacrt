package proxy

import (
	"bytes"
	"embed"
	"encoding/base64"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strings"
)

// The proxy's own pages: the token prompt and "box unavailable". Each is
// one response that loads and runs nothing; the one font they ship
// (Inter Bold for display, subset to ASCII, with its licence) is inlined.
//
//go:embed pages
var pageFS embed.FS

var (
	fontURL = func() template.URL {
		b, err := pageFS.ReadFile("pages/Inter-Bold.woff2")
		if err != nil {
			panic(err)
		}
		return template.URL("data:font/woff2;base64," + base64.StdEncoding.EncodeToString(b))
	}()
	tokenPage       = template.Must(template.ParseFS(pageFS, "pages/base.html", "pages/token.html"))
	unavailablePage = template.Must(template.ParseFS(pageFS, "pages/base.html", "pages/unavailable.html"))
)

// page is what the pages show.
type page struct {
	Font     template.URL
	Code     int // the status code and its text, which the decoration shows
	Status   string
	Host     string
	Action   string // token: where the form posts
	Next     string // token: where to go once in
	Rejected bool   // token: a token was given, and it was wrong
	SSO      string // token: where to sign in with OIDC instead, if on
	Retry    bool   // unavailable: reload on a timer (only after a GET)
}

// pageCSP lets a page use its inline styles and font and post its form to
// its own host, and nothing else; no one may frame it.
const pageCSP = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; " +
	"form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

func writePage(w http.ResponseWriter, code int, t *template.Template, p page) {
	p.Font, p.Code, p.Status = fontURL, code, http.StatusText(code)
	var buf bytes.Buffer
	if err := t.Execute(&buf, p); err != nil {
		log.Printf("proxy: page: %v", err)
		http.Error(w, http.StatusText(code), code)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", pageCSP)
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(code)
	w.Write(buf.Bytes())
}

// wantsPage reports whether r is a browser opening a page, as opposed to
// a script, an API client or curl, which get plain text.
func wantsPage(r *http.Request) bool {
	if d := r.Header.Get("Sec-Fetch-Dest"); d != "" {
		return d == "document"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// unauthorized answers a request to h without a valid token or session.
// Browsers get a form that posts the token to loginPath and comes back to
// next, with a link to sign in with OIDC if it is on, or go straight to
// signing in if h has no token. Nothing gets a basic-auth challenge, so
// browsers never open their own prompt.
func (s *Server) unauthorized(w http.ResponseWriter, r *http.Request, h Exposed, next string, rejected bool) {
	if wantsPage(r) && s.OIDC != nil && h.TokenHash == "" {
		s.oidcStart(w, r, next)
		return
	}
	w.Header().Set("WWW-Authenticate", `Bearer realm="cyac"`)
	if !wantsPage(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	p := page{Host: hostname(r.Host), Action: loginPath, Next: localPath(next), Rejected: rejected}
	if s.OIDC != nil {
		p.SSO = oidcPrefix + "start?" + url.Values{"next": {p.Next}}.Encode()
	}
	writePage(w, http.StatusUnauthorized, tokenPage, p)
}

// boxUnavailable answers a request the box didn't.
func boxUnavailable(w http.ResponseWriter, r *http.Request) {
	if !wantsPage(r) {
		http.Error(w, "box unavailable", http.StatusBadGateway)
		return
	}
	writePage(w, http.StatusBadGateway, unavailablePage, page{
		Host: hostname(r.Host), Retry: r.Method == http.MethodGet,
	})
}

// localPath returns p if it is a path on this host, and not one of the
// proxy's own, and "/" otherwise, so a login can't send the browser
// anywhere else.
func localPath(p string) string {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(p, "/__cyac/") {
		return "/"
	}
	for _, c := range []byte(p) {
		// Browsers read \ as / and drop tabs and newlines: "/\evil" and
		// "/\t/evil" both go to another host.
		if c == '\\' || c < 0x20 || c == 0x7f {
			return "/"
		}
	}
	return p
}
