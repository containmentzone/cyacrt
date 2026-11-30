package proxy

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// fakeIdP signs everyone in as sub "u1", in groups.
func fakeIdP(t *testing.T, groups ...string) *httptest.Server {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k"}}, nil)
	var nonce string
	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]any{
				"issuer": idp.URL, "authorization_endpoint": idp.URL + "/auth", "token_endpoint": idp.URL + "/token",
				"jwks_uri": idp.URL + "/jwks", "id_token_signing_alg_values_supported": []string{"RS256"},
			})
		case "/jwks":
			json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k", Algorithm: "RS256"}}})
		case "/auth":
			q := r.URL.Query()
			if q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != "https://boxes.test/__cyac/oidc/callback" {
				t.Errorf("auth request %v", q)
			}
			nonce = q.Get("nonce")
			http.Redirect(w, r, q.Get("redirect_uri")+"?code=c&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
		case "/token":
			if r.FormValue("code_verifier") == "" {
				t.Error("no PKCE verifier")
			}
			tok, _ := jwt.Signed(signer).Claims(map[string]any{
				"iss": idp.URL, "aud": "cid", "sub": "u1", "nonce": nonce,
				"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "groups": groups,
			}).Serialize()
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": tok})
		}
	}))
	t.Cleanup(idp.Close)
	return idp
}

// oidcSetup runs a proxy for boxes.test with OIDC on: web.a.boxes.test
// and other.a.boxes.test take no token, tok.a.boxes.test takes "tok".
// The box echoes the cookies it gets. The client is a browser opening
// pages, which resolves *.test to the proxy.
func oidcSetup(t *testing.T, idp *httptest.Server) (*http.Client, *http.Client) {
	t.Setenv(InsecureIssuerEnv, "1") // the fake issuer is plain http
	box := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "box "+r.Header.Get("Cookie")+" "+r.Header.Get("Authorization"))
	}))
	t.Cleanup(box.Close)
	sum := sha256.Sum256([]byte("tok"))
	s := &Server{
		Domain: "boxes.test",
		hosts: map[string]Exposed{
			"web.a.boxes.test": {Port: 80}, "other.a.boxes.test": {Port: 80},
			"tok.a.boxes.test": {Port: 80, TokenHash: hex.EncodeToString(sum[:])},
		},
		OIDC: &OIDC{Issuer: idp.URL, ClientID: "cid", ClientSecret: "secret", Group: "cyac", Key: make([]byte, 32)},
		dial: func(context.Context, string, uint16) (net.Conn, error) {
			return net.Dial("tcp", box.Listener.Addr().String())
		},
	}
	front := httptest.NewTLSServer(s)
	t.Cleanup(front.Close)
	tr := front.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.ServerName = "example.com" // what httptest's certificate is for
	tr.DialContext = func(ctx context.Context, network, a string) (net.Conn, error) {
		if strings.HasSuffix(hostname(a), ".test") {
			a = front.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, a)
	}
	browser := http.RoundTripper(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Sec-Fetch-Dest") == "" {
			r.Header.Set("Sec-Fetch-Site", "none")
			r.Header.Set("Sec-Fetch-Mode", "navigate")
			r.Header.Set("Sec-Fetch-Dest", "document")
		}
		return tr.RoundTrip(r)
	}))
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, Transport: browser}
	noRedirect := &http.Client{Jar: jar, Transport: browser, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return c, noRedirect
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func do(t *testing.T, c *http.Client, method, u string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, u, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// A host without a token sends a browser through the issuer and back
// with a session for that host alone, which the box never sees and
// other hosts' pages can't use.
func TestOIDCSignIn(t *testing.T) {
	c, noRedirect := oidcSetup(t, fakeIdP(t, "/other", "/cyac"))
	u, _ := url.Parse("https://web.a.boxes.test/x?y=1")
	c.Jar.SetCookies(u, []*http.Cookie{{Name: "app", Value: "1"}})
	resp, body := do(t, c, "GET", u.String(), nil)
	if resp.StatusCode != 200 || body != "box app=1 " || resp.Request.URL.String() != u.String() {
		t.Fatalf("got %d %q at %s", resp.StatusCode, body, resp.Request.URL)
	}
	// Signed in, an Authorization header is the box's own.
	if resp, body := do(t, c, "GET", u.String(), map[string]string{"Authorization": "Bearer box-own"}); resp.StatusCode != 200 || body != "box app=1 Bearer box-own" {
		t.Errorf("box's own Authorization: %d %q", resp.StatusCode, body)
	}
	var sess *http.Cookie
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == sessionCookie {
			sess = ck
		}
	}
	if sess == nil {
		t.Fatal("no session cookie")
	}

	// Not on another host.
	other := &http.Client{Transport: noRedirect.Transport, CheckRedirect: noRedirect.CheckRedirect}
	req, _ := http.NewRequest("GET", "https://other.a.boxes.test/", nil)
	req.AddCookie(sess)
	if resp, err := other.Do(req); err != nil || resp.StatusCode != http.StatusSeeOther {
		t.Errorf("session replayed on another host: %v %v", resp.StatusCode, err)
	}
	// Not from another host's page.
	resp, _ = do(t, c, "GET", u.String(), map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty"})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("fetch from a sibling: %d", resp.StatusCode)
	}
	// Scripts and curl get a 401, not a redirect.
	resp, _ = do(t, other, "GET", "https://other.a.boxes.test/", map[string]string{"Sec-Fetch-Dest": "empty"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("fetch without a session: %d", resp.StatusCode)
	}
}

// A ticket is only good in the browser that started the login.
func TestOIDCTicket(t *testing.T) {
	_, noRedirect := oidcSetup(t, fakeIdP(t, "cyac"))
	next := "https://web.a.boxes.test/"
	for range 4 { // host → root login → issuer → root callback → host finish
		resp, _ := do(t, noRedirect, "GET", next, nil)
		loc, err := resp.Location()
		if err != nil {
			t.Fatalf("%s: %d, no redirect", next, resp.StatusCode)
		}
		next = loc.String()
	}
	if !strings.HasPrefix(next, "https://web.a.boxes.test"+oidcPrefix+"finish?t=") {
		t.Fatalf("ended at %s", next)
	}
	stranger, _ := oidcSetupClient(noRedirect)
	if resp, _ := do(t, stranger, "GET", next, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("ticket without the nonce cookie: %d", resp.StatusCode)
	}
	// Nor on another host, even with the cookie.
	if resp, _ := do(t, noRedirect, "GET", strings.Replace(next, "web.", "other.", 1), nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("ticket on another host: %d", resp.StatusCode)
	}
	resp, _ := do(t, noRedirect, "GET", next, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("finish: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	// Once.
	if resp, _ := do(t, noRedirect, "GET", next, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("ticket used twice: %d", resp.StatusCode)
	}
}

// oidcSetupClient is a browser like c without its cookies.
func oidcSetupClient(c *http.Client) (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	return &http.Client{Jar: jar, Transport: c.Transport, CheckRedirect: c.CheckRedirect}, err
}

// A plain http issuer is refused before anything is sent to it, unless
// the environment says otherwise.
func TestOIDCInsecureIssuer(t *testing.T) {
	c, _ := oidcSetup(t, fakeIdP(t, "cyac"))
	t.Setenv(InsecureIssuerEnv, "")
	if resp, _ := do(t, c, "GET", "https://web.a.boxes.test/", nil); resp.StatusCode != http.StatusBadGateway {
		t.Errorf("http issuer: %d", resp.StatusCode)
	}
	if err := checkHTTPS("https://sso.example.com/realms/x"); err != nil {
		t.Error(err)
	}
}

func TestOIDCRefuses(t *testing.T) {
	c, _ := oidcSetup(t, fakeIdP(t, "cyacx", "other"))
	if resp, _ := do(t, c, "GET", "https://web.a.boxes.test/", nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("not in the group: %d", resp.StatusCode)
	}
	for name, u := range map[string]string{
		"unexposed host": "https://boxes.test" + oidcPrefix + "login?host=nope.a.boxes.test&nonce=" + strings.Repeat("a", 43),
		"no nonce":       "https://boxes.test" + oidcPrefix + "login?host=web.a.boxes.test",
		"no flow":        "https://boxes.test" + oidcPrefix + "callback?code=c&state=s",
		"bad ticket":     "https://web.a.boxes.test" + oidcPrefix + "finish?t=x.y",
	} {
		if resp, _ := do(t, c, "GET", u, nil); resp.StatusCode < 400 {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
}

// A host with a token still takes it, and its token page offers sign-in
// too.
func TestOIDCWithToken(t *testing.T) {
	c, _ := oidcSetup(t, fakeIdP(t, "cyac"))
	resp, body := do(t, c, "GET", "https://tok.a.boxes.test/a", nil)
	if resp.StatusCode != 401 || !strings.Contains(body, `href="/__cyac/oidc/start?next=%2Fa"`) {
		t.Errorf("token page: %d\n%s", resp.StatusCode, body)
	}
	if resp, body := do(t, c, "GET", "https://tok.a.boxes.test/__cyac/oidc/start?next=/a", nil); resp.StatusCode != 200 || !strings.HasPrefix(body, "box ") {
		t.Errorf("sign-in: %d %q", resp.StatusCode, body)
	}
	if resp, body := do(t, c, "GET", "https://tok.a.boxes.test/", map[string]string{"Authorization": "Bearer tok"}); resp.StatusCode != 200 || body != "box  " {
		t.Errorf("token: %d %q", resp.StatusCode, body)
	}
}
