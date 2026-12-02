// Package token keeps the proxy's tokens: secrets that open exposed
// hosts, scoped to one named port, a box, or a whole tenant. The daemon
// holds them in sqlite; the proxy only ever gets their SHA-256.
//
// Secrets are stored as they are (Format "plain"), so the CLI can print
// them again. Format is there so they can be hashed later.
package token

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// DefaultTenant is the only tenant for now: every box belongs to it.
// Separating users is what tenants are for, later.
const DefaultTenant = "default"

// Scope is what a token opens: every exposed port of the tenant's boxes,
// or of one box (Box), or one named port of it (Box and Port).
type Scope struct {
	Tenant string `json:"tenant"`
	Box    string `json:"box,omitempty"`
	Port   string `json:"port,omitempty"`
}

// Covers reports whether s opens named port port of box, in tenant.
func (s Scope) Covers(tenant, box, port string) bool {
	return s.Tenant == tenant && (s.Box == "" || s.Box == box && (s.Port == "" || s.Port == port))
}

// Kind is "tenant", "box" or "port".
func (s Scope) Kind() string {
	switch {
	case s.Box == "":
		return "tenant"
	case s.Port == "":
		return "box"
	}
	return "port"
}

// String names s like its hosts: the tenant, the box, or <port>.<box>.
func (s Scope) String() string {
	switch s.Kind() {
	case "tenant":
		return "tenant " + s.Tenant
	case "box":
		return "box " + s.Box
	}
	return "port " + s.Port + "." + s.Box
}

// Token is a token and what it opens.
type Token struct {
	ID int64 `json:"id"`
	Scope
	Secret  string    `json:"secret,omitempty"`
	Format  string    `json:"format,omitempty"` // how Secret is stored: "plain"
	Note    string    `json:"note,omitempty"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires,omitzero"` // zero: never
}

// Live reports whether t still works at now.
func (t Token) Live(now time.Time) bool {
	return t.Expires.IsZero() || now.Before(t.Expires)
}

// Plain is the only Format: the secret as it is.
const Plain = "plain"

// Hash is what the proxy gets of secret.
func Hash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// Store is the daemon's token database.
type Store struct{ db *sql.DB }

const schema = `CREATE TABLE IF NOT EXISTS tokens (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	tenant  TEXT NOT NULL,
	box     TEXT NOT NULL DEFAULT '',
	port    TEXT NOT NULL DEFAULT '',
	secret  TEXT NOT NULL UNIQUE,
	format  TEXT NOT NULL,     -- how secret is stored: 'plain'
	note    TEXT NOT NULL DEFAULT '',
	created INTEGER NOT NULL,  -- unix seconds
	expires INTEGER            -- unix seconds; NULL: never
)`

// Open opens the store at path, making it (root's, 0600) if need be.
func Open(path string) (*Store, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Create makes a token for scope with a new secret.
func (s *Store) Create(scope Scope, note string, expires time.Time) (Token, error) {
	return s.Add(Token{Scope: scope, Secret: rand.Text(), Note: note, Expires: expires})
}

// Add stores t, whose secret someone else made, and returns it with its
// ID. Created is now if zero.
func (s *Store) Add(t Token) (Token, error) {
	if t.Tenant == "" || t.Box == "" && t.Port != "" || t.Secret == "" {
		return t, fmt.Errorf("bad token for %+v", t.Scope)
	}
	t.Format = Plain
	if t.Created.IsZero() {
		t.Created = time.Now()
	}
	t.Created = t.Created.Truncate(time.Second)
	t.Expires = t.Expires.Truncate(time.Second)
	res, err := s.db.Exec(`INSERT INTO tokens (tenant, box, port, secret, format, note, created, expires) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		t.Tenant, t.Box, t.Port, t.Secret, t.Format, t.Note, t.Created.Unix(), unix(t.Expires))
	if err != nil {
		return t, err
	}
	t.ID, err = res.LastInsertId()
	return t, err
}

// List returns every token, expired ones too, oldest first.
func (s *Store) List() ([]Token, error) {
	rows, err := s.db.Query(`SELECT id, tenant, box, port, secret, format, note, created, expires FROM tokens ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ts []Token
	for rows.Next() {
		var t Token
		var created int64
		var expires sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Tenant, &t.Box, &t.Port, &t.Secret, &t.Format, &t.Note, &created, &expires); err != nil {
			return nil, err
		}
		t.Created = time.Unix(created, 0)
		if expires.Valid {
			t.Expires = time.Unix(expires.Int64, 0)
		}
		ts = append(ts, t)
	}
	return ts, rows.Err()
}

// ErrNotFound is what Expire and Delete return for an ID they don't know.
var ErrNotFound = errors.New("no such token")

// Expire makes token id stop working at at (now, if zero), unless it
// already expires sooner: expiring never extends a token. It stays listed
// until deleted.
func (s *Store) Expire(id int64, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	return one(s.db.Exec(`UPDATE tokens SET expires = MIN(COALESCE(expires, ?1), ?1) WHERE id = ?2`, at.Unix(), id))
}

// DropPorts deletes box's port tokens for every port not in keep. Its box
// and tenant tokens stay.
func (s *Store) DropPorts(box string, keep []string) (int64, error) {
	q := `DELETE FROM tokens WHERE box = ? AND port != '' AND port NOT IN (` + strings.TrimSuffix(strings.Repeat("?,", len(keep)), ",") + `)`
	args := []any{box}
	for _, k := range keep {
		args = append(args, k)
	}
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Delete removes token id.
func (s *Store) Delete(id int64) error {
	return one(s.db.Exec(`DELETE FROM tokens WHERE id = ?`, id))
}

func one(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		err = ErrNotFound
	}
	return err
}

func unix(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Unix()
}
