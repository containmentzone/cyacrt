package token

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestScope(t *testing.T) {
	tenant, box, port := Scope{Tenant: "default"}, Scope{Tenant: "default", Box: "b"}, Scope{Tenant: "default", Box: "b", Port: "pi"}
	for _, c := range []struct {
		s             Scope
		box, port     string
		tenantX, want bool
	}{
		{tenant, "a", "web", false, true},
		{tenant, "a", "web", true, false},
		{box, "b", "web", false, true},
		{box, "a", "web", false, false},
		{port, "b", "pi", false, true},
		{port, "b", "web", false, false},
		{port, "a", "pi", false, false},
	} {
		tn := "default"
		if c.tenantX {
			tn = "other"
		}
		if got := c.s.Covers(tn, c.box, c.port); got != c.want {
			t.Errorf("%v covers %s/%s/%s: %v", c.s, tn, c.box, c.port, got)
		}
	}
}

// Tokens list with their secrets, expire and go away.
func TestStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("store mode: %v %v", fi, err)
	}
	in := time.Now().Add(time.Hour)
	tok, err := s.Create(Scope{Tenant: DefaultTenant, Box: "b"}, "phone", in)
	if err != nil || len(tok.Secret) < 20 || tok.ID == 0 || tok.Format != Plain {
		t.Fatalf("create: %+v %v", tok, err)
	}
	if _, err := s.Add(Token{Scope: Scope{Tenant: DefaultTenant, Box: "b", Port: "pi"}, Secret: "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(Token{Scope: Scope{Tenant: DefaultTenant, Port: "pi"}, Secret: "x"}); err == nil {
		t.Error("added a port without a box")
	}
	if _, err := s.Add(Token{Scope: Scope{Tenant: DefaultTenant}, Secret: "old"}); err == nil {
		t.Error("added the same secret twice")
	}

	ts, err := s.List()
	if err != nil || len(ts) != 2 || ts[0].Note != "phone" || ts[0].Secret != tok.Secret || ts[1].Secret != "old" || !ts[0].Expires.Equal(in.Truncate(time.Second)) || !ts[1].Expires.IsZero() || ts[1].Port != "pi" {
		t.Fatalf("list: %+v %v", ts, err)
	}
	if !ts[0].Live(time.Now()) || ts[0].Live(in.Add(time.Second)) || !ts[1].Live(time.Now().AddDate(100, 0, 0)) {
		t.Error("live")
	}
	if err := s.Expire(ts[1].ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	// Expiring later never extends a token.
	if err := s.Expire(ts[1].ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ts[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ts[0].ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted twice: %v", err)
	}
	if err := s.Expire(99, time.Time{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired a token that isn't: %v", err)
	}
	ts, _ = s.List()
	if len(ts) != 1 || ts[0].Live(time.Now().Add(time.Second)) {
		t.Errorf("after expire and delete: %+v", ts)
	}
}
