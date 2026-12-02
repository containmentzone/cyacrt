package server

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/containmentzone/cyacrt/internal/api"
	"github.com/containmentzone/cyacrt/internal/box"
	"github.com/containmentzone/cyacrt/internal/proxy"
	"github.com/containmentzone/cyacrt/internal/run"
	"github.com/containmentzone/cyacrt/internal/token"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	confDir := t.TempDir()
	for name, content := range map[string]string{
		"dev.cynetwork": "[Network]\n",
		"a.cybox":       "[Box]\nImage=i\nNetwork=dev\n",
		"b.cybox":       "[Box]\nImage=i\nNetwork=dev\n",
	} {
		if err := os.WriteFile(filepath.Join(confDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store, err := token.Open(filepath.Join(t.TempDir(), "tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return &Server{
		Conf: confDir, Routes: filepath.Join(t.TempDir(), "routes"), Domain: "X.test", Tokens: store,
		Run: &run.Runner{State: t.TempDir()}, RoutesChanged: func() error { return nil },
	}
}

func call(t *testing.T, h http.Handler, method, path string, in, out any) int {
	t.Helper()
	var body bytes.Buffer
	if in != nil {
		json.NewEncoder(&body).Encode(in)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, &body))
	if out != nil && w.Code == 200 {
		if err := json.NewDecoder(w.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code
}

// Tokens are made for a scope, listed with their secret, their login
// link and the hosts they open, and expire or go away.
func TestTokens(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	for box, ports := range map[string]map[string]int{"a": {"web": 80, "api": 3000}, "b": {"web": 80}} {
		if _, err := s.addRoute(box, api.Expose{Ports: ports}); err != nil {
			t.Fatal(err)
		}
	}
	var e api.Exposed
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80, "api": 3000}}, &e); code != 200 || e.Hosts["web.a.x.test"].Tokens != 0 {
		t.Errorf("expose without tokens: %d %+v", code, e)
	}

	in := time.Now().Add(time.Hour)
	var port, box, tenant api.Token
	if call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Port: "web", Expires: in}, &port) != 200 ||
		call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Note: "phone"}, &box) != 200 ||
		call(t, h, "POST", "/v1/tokens", api.NewToken{Tenant: "default"}, &tenant) != 200 {
		t.Fatal("create")
	}
	if port.Secret == "" || port.Login != "https://x.test/__cyac/login?to=web.a.x.test&token="+port.Secret ||
		!slices.Equal(port.Hosts, []string{"https://web.a.x.test"}) || !port.Expires.Equal(in.Truncate(time.Second)) {
		t.Errorf("port token %+v", port)
	}
	if box.Login != "https://x.test/__cyac/login?token="+box.Secret || !slices.Equal(box.Hosts, []string{"https://api.a.x.test", "https://web.a.x.test"}) || box.Note != "phone" {
		t.Errorf("box token %+v", box)
	}
	if tenant.Tenant != token.DefaultTenant || len(tenant.Hosts) != 3 {
		t.Errorf("tenant token %+v", tenant)
	}
	for _, bad := range []api.NewToken{
		{}, {Port: "web"}, {Box: "nope"}, {Box: "a", Port: "Not valid"}, {Tenant: "other"}, {Box: "a", Expires: time.Now().Add(-time.Hour)},
	} {
		if call(t, h, "POST", "/v1/tokens", bad, nil) == 200 {
			t.Errorf("made %+v", bad)
		}
	}
	if call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80, "api": 3000}}, &e); e.Hosts["web.a.x.test"].Tokens != 3 || e.Hosts["api.a.x.test"].Tokens != 2 {
		t.Errorf("expose counts %+v", e)
	}

	ids := func(q string) []int64 {
		var ts []api.Token
		if code := call(t, h, "GET", "/v1/tokens"+q, nil, &ts); code != 200 {
			t.Fatalf("ls%s: %d", q, code)
		}
		var ids []int64
		for _, t := range ts {
			ids = append(ids, t.ID)
		}
		return ids
	}
	all := []int64{port.ID, box.ID, tenant.ID}
	for q, want := range map[string][]int64{
		"": all, "?box=a": all, "?box=a&port=web": all, "?box=a&port=api": {box.ID, tenant.ID}, "?box=b": {tenant.ID},
	} {
		if got := ids(q); !slices.Equal(got, want) {
			t.Errorf("ls%s: %v, want %v", q, got, want)
		}
	}

	if call(t, h, "POST", "/v1/tokens/"+itoa(box.ID)+"/expire", api.Expire{}, nil) != 200 ||
		call(t, h, "DELETE", "/v1/tokens/"+itoa(port.ID), nil, nil) != 200 {
		t.Fatal("expire, rm")
	}
	if call(t, h, "DELETE", "/v1/tokens/"+itoa(port.ID), nil, nil) == 200 || call(t, h, "DELETE", "/v1/tokens/x", nil, nil) == 200 {
		t.Error("removed what isn't there")
	}
	if got := ids(""); !slices.Equal(got, []int64{box.ID, tenant.ID}) {
		t.Errorf("after rm: %v", got)
	}
	if call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80, "api": 3000}}, &e); e.Hosts["web.a.x.test"].Tokens != 1 {
		t.Errorf("expired token counted: %+v", e)
	}

	// Exposing fewer ports drops the tokens of the others; unexposing
	// drops the box's port tokens, and only those.
	var p2, p3 api.Token
	call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Port: "api"}, &p2)
	call(t, h, "POST", "/v1/tokens", api.NewToken{Box: "a", Port: "web"}, &p3)
	if code := call(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}}, nil); code != 200 {
		t.Fatalf("expose: %d", code)
	}
	if got := ids(""); !slices.Equal(got, []int64{box.ID, tenant.ID, p3.ID}) {
		t.Errorf("after dropping api: %v", got)
	}
	if code := call(t, h, "DELETE", "/v1/boxes/a/route", nil, nil); code != 200 {
		t.Fatalf("unexpose: %d", code)
	}
	if got := ids(""); !slices.Equal(got, []int64{box.ID, tenant.ID}) {
		t.Errorf("after unexpose: %v", got)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// A stale report doesn't overwrite a newer one, and an error stays until
// the next start.
func TestSetState(t *testing.T) {
	s := &Server{Run: &run.Runner{State: t.TempDir()}}
	if st := s.state("cybox", "a"); st.Phase != api.Stopped {
		t.Errorf("unreported: %+v", st)
	}
	report := func(st api.State) { s.setState("cybox", "a", st, true) }
	report(api.State{Phase: api.Stopping, Op: api.OpCleanup, Error: "boom"})
	s.Recovered("cybox", "a", api.State{Phase: api.Running})
	report(api.State{Phase: api.Stopped})
	if st := s.state("cybox", "a"); st.Phase != api.Stopped || st.Error != "boom" {
		t.Errorf("after stop: %+v", st)
	}
	// Starting was skipped: the next start's first report is Running.
	report(api.State{Phase: api.Running})
	if st := s.state("cybox", "a"); st.Error != "" {
		t.Errorf("error outlived a start: %+v", st)
	}
}

// seeded saves what seeding box a from an image exposing ports would.
func seeded(t *testing.T, s *Server, ports map[string]int) {
	t.Helper()
	data, err := json.Marshal(box.Box{Name: "a", Defaults: box.Defaults{Expose: ports}})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.Run.State, "disks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func savedRoute(t *testing.T, s *Server) proxy.Route {
	t.Helper()
	routes, err := proxy.LoadRoutes(s.Routes)
	if err != nil {
		t.Fatal(err)
	}
	return routes["a"]
}

// A reseed onto an image with other expose labels changes the route's
// image expositions; the user's stay on top, and a port that goes loses
// its tokens.
func TestSyncRoutesFollowsImage(t *testing.T) {
	s := testServer(t)
	seeded(t, s, map[string]int{"pi": 8787, "web": 80})
	if _, err := s.addRoute("a", api.Expose{Ports: map[string]int{"web": 3000, "api": 9000}}); err != nil {
		t.Fatal(err)
	}
	var tok api.Token
	if call(t, s.Handler(), "POST", "/v1/tokens", api.NewToken{Box: "a", Port: "pi", Expires: time.Now().Add(time.Hour)}, &tok) != 200 {
		t.Fatal("create")
	}

	seeded(t, s, map[string]int{"pi": 8790, "public": 8788, "web": 80})
	if err := s.SyncRoutes(); err != nil {
		t.Fatal(err)
	}
	if got, want := savedRoute(t, s).Ports, map[string]int{"pi": 8790, "public": 8788, "web": 3000, "api": 9000}; !maps.Equal(got, want) {
		t.Errorf("ports %v, want %v", got, want)
	}
	if toks, _ := s.Tokens.List(); len(toks) != 1 {
		t.Errorf("pi's token went with a port change: %v", toks)
	}

	seeded(t, s, map[string]int{"web": 80})
	if err := s.SyncRoutes(); err != nil {
		t.Fatal(err)
	}
	if got, want := savedRoute(t, s).Ports, map[string]int{"web": 3000, "api": 9000}; !maps.Equal(got, want) {
		t.Errorf("after the image dropped labels: ports %v, want %v", got, want)
	}
	if toks, _ := s.Tokens.List(); len(toks) != 0 {
		t.Errorf("dropped port kept its token: %v", toks)
	}

	if _, err := s.addRoute("a", api.Expose{}); err != nil {
		t.Fatal(err)
	}
	seeded(t, s, nil)
	if err := s.SyncRoutes(); err != nil {
		t.Fatal(err)
	}
	if r := savedRoute(t, s); len(r.Ports) != 0 {
		t.Errorf("after the image dropped its last label: %+v", r)
	}
}

// A route saved before user and image expositions were kept apart counts
// the ports that differ from the image's as the user's.
func TestSyncRoutesOldRoute(t *testing.T) {
	s := testServer(t)
	seeded(t, s, map[string]int{"pi": 8787, "public": 8788})
	if err := os.MkdirAll(s.Routes, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Routes, "a.json"), []byte(`{"ports":{"pi":8787,"api":9000}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncRoutes(); err != nil {
		t.Fatal(err)
	}
	r := savedRoute(t, s)
	if want := map[string]int{"pi": 8787, "public": 8788, "api": 9000}; !maps.Equal(r.Ports, want) {
		t.Errorf("ports %v, want %v", r.Ports, want)
	}
	if want := map[string]int{"api": 9000}; !maps.Equal(r.UserExpositions, want) {
		t.Errorf("user expositions %v, want %v", r.UserExpositions, want)
	}
	if want := map[string]int{"pi": 8787, "public": 8788}; !maps.Equal(r.ImageExpositions, want) {
		t.Errorf("image expositions %v, want %v", r.ImageExpositions, want)
	}
}
