package render

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/containmentzone/cyacrt/internal/conf"
	"github.com/containmentzone/cyacrt/internal/lease"
)

var update = flag.Bool("update", false, "rewrite testdata/plans.golden")

func dump(b *strings.Builder, title string, p Plan) {
	fmt.Fprintf(b, "==> %s <==\n", title)
	for _, part := range []struct {
		name  string
		steps []Step
	}{{"up", p.Up}, {"down", p.Down}} {
		b.WriteString(part.name + ":\n")
		for _, s := range part.steps {
			if s.IfExists != "" {
				b.WriteString("  [if " + s.IfExists + "]")
			}
			b.WriteString("  " + strings.Join(s.Args, " ") + "\n")
			if s.Stdin != "" {
				b.WriteString("    <<<\n")
				for _, l := range strings.Split(strings.TrimSuffix(s.Stdin, "\n"), "\n") {
					b.WriteString("    " + l + "\n")
				}
				b.WriteString("    >>>\n")
			}
		}
	}
	b.WriteString("\n")
}

// load reads testdata/conf and gives everything in it fresh leases.
func load(t *testing.T) *conf.Config {
	t.Helper()
	c, probs, err := conf.Load("testdata/conf")
	if err != nil || len(probs) != 0 {
		t.Fatal(err, probs)
	}
	if err := lease.Assign(t.TempDir(), c, func(string, string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	return c
}

// tunnel is a gateway's tunnel: testdata/vpn.conf for every wireguard
// gateway, as run reads it from the gateway's Config=.
func tunnel(t *testing.T, g *conf.Gateway) *Tunnel {
	t.Helper()
	if g.Kind != "wireguard" {
		return nil
	}
	data, err := os.ReadFile("testdata/vpn.conf")
	if err != nil {
		t.Fatal(err)
	}
	tun, err := ParseWGQuick(string(data))
	if err != nil {
		t.Fatal(err)
	}
	return tun
}

// TestPlans renders every object in testdata/conf and compares the
// result with testdata/plans.golden, which is meant to be read in review.
func TestPlans(t *testing.T) {
	c := load(t)
	var b strings.Builder
	for _, name := range conf.Sorted(c.Gateways) {
		dump(&b, "cygateway "+name, Gateway(c, c.Gateways[name], tunnel(t, c.Gateways[name])))
	}
	for _, name := range conf.Sorted(c.Networks) {
		dump(&b, "cynetwork "+name, Network(c, c.Networks[name]))
	}
	for _, name := range conf.Sorted(c.Services) {
		dump(&b, "cyservice "+name, Service(c, c.Services[name]))
	}
	for _, name := range conf.Sorted(c.Boxes) {
		dump(&b, "cybox "+name+" (VM)", Box(c, c.Boxes[name], true))
		dump(&b, "cybox "+name+" (runc)", Box(c, c.Boxes[name], false))
		fmt.Fprintf(&b, "==> cybox %s networkd <==\n%s\n", name, Networkd(c, c.Boxes[name]))
	}

	golden := filepath.Join("testdata", "plans.golden")
	if *update {
		if err := os.WriteFile(golden, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if b.String() != string(want) {
		t.Errorf("output differs from %s; run go test ./internal/render -update and review the diff", golden)
	}
}

// Interface names must fit Linux's 15 bytes at the largest indexes.
func TestNameLengths(t *testing.T) {
	n := &conf.Network{Index: conf.MaxNetworkIndex}
	s := &conf.Service{Index: conf.MaxLinkIndex, Octets: map[string]byte{n.Name: conf.LastMember}}
	b := &conf.Box{Address: n.Prefix().Addr().Next()}
	for _, name := range []string{
		Bridge(n), Port(b),
		serviceLegName(s, n),
		fmt.Sprintf("s%d", s.Index),
		fmt.Sprintf("cynl%d", n.Index),
		fmt.Sprintf("cygw%d", conf.MaxLinkIndex),
		fmt.Sprintf("cywg%d", conf.MaxLinkIndex),
	} {
		if len(name) > 15 {
			t.Errorf("%q is longer than 15 bytes", name)
		}
	}
}

// TestNftSyntax checks every nft script in the plans with nft -c, which
// parses without touching the ruleset. nft -c still needs netlink, so
// unprivileged runs (CI) check inside a fresh user and network namespace.
// Skipped where neither works.
func TestNftSyntax(t *testing.T) {
	nft := nftChecker(t)
	c := load(t)
	var plans []Plan
	for _, g := range c.Gateways {
		plans = append(plans, Gateway(c, g, tunnel(t, g)))
	}
	for _, n := range c.Networks {
		plans = append(plans, Network(c, n))
	}
	for _, s := range c.Services {
		plans = append(plans, Service(c, s))
	}
	for _, b := range c.Boxes {
		plans = append(plans, Box(c, b, true))
	}
	for _, p := range plans {
		for _, s := range p.Up {
			if s.Stdin == "" || !slices.Contains(s.Args, "nft") {
				continue
			}
			if out, err := nft(s.Stdin); err != nil {
				t.Errorf("nft -c: %v\n%s\n%s", err, out, s.Stdin)
			}
		}
	}
}

// nftChecker returns a func running nft -c on a script, directly if that
// works and in a new user and network namespace otherwise.
func nftChecker(t *testing.T) func(string) ([]byte, error) {
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("nft not installed")
	}
	for _, argv := range [][]string{
		{"nft", "-c", "-f", "-"},
		{"unshare", "--user", "--map-root-user", "--net", "nft", "-c", "-f", "-"},
	} {
		run := func(script string) ([]byte, error) {
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Stdin = strings.NewReader(script)
			return cmd.CombinedOutput()
		}
		if _, err := run("table inet probe {\n}\n"); err == nil {
			return run
		}
	}
	t.Skip("nft -c needs netlink access, and no user namespace is available")
	return nil
}
