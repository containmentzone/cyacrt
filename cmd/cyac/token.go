package main

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/containmentzone/cyacrt/internal/api"
	"github.com/containmentzone/cyacrt/internal/client"
	"github.com/containmentzone/cyacrt/internal/token"
)

// defaultExpiry is how long a new token works unless --expires says.
const defaultExpiry = "90d"

// tokenCmd is `cyac token <sub>`.
func tokenCmd(c *client.Client, sub string, args []string) error {
	fs := flag.NewFlagSet("token "+sub, flag.ExitOnError)
	switch sub {
	case "ls":
		pos := positional(fs, args)
		if len(pos) > 2 {
			return errors.New("usage: cyac token ls [<box> [<pname>]]")
		}
		q := url.Values{}
		if len(pos) > 0 {
			q.Set("box", pos[0])
		}
		if len(pos) > 1 {
			q.Set("port", pos[1])
		}
		var toks []api.Token
		if err := c.Do("GET", "/v1/tokens?"+q.Encode(), nil, &toks); err != nil {
			return err
		}
		for i, t := range toks {
			if i > 0 {
				fmt.Println()
			}
			printToken(t)
		}
		return nil

	case "create":
		expires := fs.String("expires", defaultExpiry, "how long it works: <n>d, <n>h (any Go duration), or never")
		note := fs.String("note", "", "what it's for, shown by ls")
		tenant := fs.Bool("tenant", false, "open every box of the tenant")
		pos := positional(fs, args)
		if *tenant == (len(pos) > 0) || len(pos) > 2 {
			return errors.New("usage: cyac token create [--expires <in>] [--note <text>] (--tenant | <box> [<pname>])")
		}
		req := api.NewToken{Tenant: token.DefaultTenant, Note: *note}
		if len(pos) > 0 {
			req.Box = pos[0]
		}
		if len(pos) > 1 {
			req.Port = pos[1]
		}
		var err error
		if req.Expires, err = expiry(*expires); err != nil {
			return err
		}
		var t api.Token
		if err := c.Do("POST", "/v1/tokens", req, &t); err != nil {
			return err
		}
		printToken(t)
		return nil

	case "expire":
		pos := positional(fs, args)
		if len(pos) < 1 || len(pos) > 2 {
			return errors.New("usage: cyac token expire <id> [<in>]")
		}
		var at time.Time
		if len(pos) == 2 {
			var err error
			if at, err = expiry(pos[1]); err != nil || at.IsZero() {
				return fmt.Errorf("bad time %q, want <n>d or <n>h", pos[1])
			}
		}
		return c.Do("POST", "/v1/tokens/"+tokenID(pos[0])+"/expire", api.Expire{At: at}, nil)

	case "rm":
		return c.Do("DELETE", "/v1/tokens/"+tokenID(parse(fs, args, 1)[0]), nil, nil)
	}
	fmt.Fprint(os.Stderr, usage)
	os.Exit(2)
	return nil
}

// tokenID takes "3" or "#3", as ls prints it.
func tokenID(s string) string {
	s = strings.TrimPrefix(s, "#")
	if _, err := strconv.ParseInt(s, 10, 64); err != nil {
		fmt.Fprintf(os.Stderr, "cyac: bad token id %q\n", s)
		os.Exit(2)
	}
	return s
}

// expiry turns "90d", "12h" or "never" into a time from now (zero for
// never).
func expiry(s string) (time.Time, error) {
	if s == "never" {
		return time.Time{}, nil
	}
	var d time.Duration
	var err error
	if n, ok := strings.CutSuffix(s, "d"); ok {
		var days int
		days, err = strconv.Atoi(n)
		d = time.Duration(days) * 24 * time.Hour
	} else {
		d, err = time.ParseDuration(s)
	}
	if err != nil || d <= 0 {
		return time.Time{}, fmt.Errorf("bad expiry %q, want <n>d, <n>h or never", s)
	}
	return time.Now().Add(d), nil
}

func printToken(t api.Token) {
	scope := "tenant " + t.Tenant
	switch {
	case t.Port != "":
		scope = "port " + t.Port + "." + t.Box
	case t.Box != "":
		scope = "box " + t.Box
	}
	exp := "never expires"
	switch {
	case t.Expires.IsZero():
	case time.Now().After(t.Expires):
		exp = "EXPIRED " + t.Expires.Local().Format("2006-01-02 15:04")
	default:
		exp = "expires " + t.Expires.Local().Format("2006-01-02 15:04") + " (" + until(t.Expires) + ")"
	}
	fmt.Printf("#%d  %s  %s", t.ID, scope, exp)
	if t.Note != "" {
		fmt.Printf("  %q", t.Note)
	}
	fmt.Println()
	fmt.Printf("  token: %s\n  login: %s\n", t.Secret, t.Login)
	for _, h := range t.Hosts {
		fmt.Printf("  opens: %s\n", h)
	}
}

func until(t time.Time) string {
	d := time.Until(t)
	if d >= 48*time.Hour {
		return fmt.Sprintf("in %dd", int(d.Hours()/24))
	}
	return "in " + d.Round(time.Minute).String()
}
