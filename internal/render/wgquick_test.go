package render

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestParseWGQuick(t *testing.T) {
	tun, err := ParseWGQuick(`[Interface]
privatekey=KEY # comment
Address = 10.64.0.2/32,fc00::2/128
Address = 10.65.0.2
DNS = 10.64.0.1, 10.64.0.2
MTU = 1380
ListenPort = 51820

[Peer]
PublicKey = PUB
AllowedIPs = 0.0.0.0/0
Endpoint = vpn.example.net:51820
`)
	if err != nil {
		t.Fatal(err)
	}
	want := "[Interface]\nprivatekey = KEY\nListenPort = 51820\n[Peer]\nPublicKey = PUB\nAllowedIPs = 0.0.0.0/0\nEndpoint = vpn.example.net:51820\n"
	if tun.SetConf != want {
		t.Errorf("SetConf:\n%s\nwant:\n%s", tun.SetConf, want)
	}
	addrs := []netip.Prefix{netip.MustParsePrefix("10.64.0.2/32"), netip.MustParsePrefix("10.65.0.2/32")}
	if !slices.Equal(tun.Address, addrs) {
		t.Errorf("Address = %v, want %v", tun.Address, addrs)
	}
	if !slices.Equal(tun.DNS, []string{"10.64.0.1", "10.64.0.2"}) || tun.MTU != 1380 {
		t.Errorf("DNS = %v, MTU = %d", tun.DNS, tun.MTU)
	}
}

func TestParseWGQuickRejects(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"[Interface]\nPrivateKey = K\n", "needs an IPv4 Address="},
		{"[Interface]\nAddress = fc00::2/128\n", "needs an IPv4 Address="},
		{"[Interface]\nAddress = 10.0.0.2/32\nPostUp = iptables -F\n", "PostUp= is not supported"},
		{"[Interface]\nAddress = 10.0.0.2/32\nTable = off\n", "Table= is not supported"},
		{"[Interface]\nAddress = 10.0.0.2/32\nSaveConfig = true\n", "SaveConfig= is not supported"},
		{"[Interface]\nAddress = nope\n", "Address = nope"},
		{"[Interface]\nAddress = 10.0.0.2/32\nMTU = big\n", "MTU = big"},
		{"PrivateKey = K\n", "line 1: want Key = Value"},
		{"[Wat]\n", "unknown section [Wat]"},
	} {
		_, err := ParseWGQuick(tc.in)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: got %v, want %q", tc.in, err, tc.want)
		}
	}
}
