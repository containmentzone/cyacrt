package render

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// TunnelCredential is what a wireguard gateway's wg-quick file is called
// in its unit's $CREDENTIALS_DIRECTORY (LoadCredential=).
const TunnelCredential = "wireguard"

// Tunnel is a wireguard gateway's tunnel, read from its wg-quick file.
type Tunnel struct {
	// SetConf is the file without wg-quick's own keys, which is what
	// wg setconf reads. It holds the private key.
	SetConf string
	Address []netip.Prefix // IPv4 only: networks are IPv4-only
	MTU     int            // 0 leaves the kernel's default
	DNS     []string       // wg-quick's, for resolvconf; run checks it against the .cygateway
}

// ParseWGQuick reads a wg-quick(8) file. Address=, DNS= and MTU= are
// wg-quick's, so they come out of SetConf, as wg-quick strip does. The
// hooks (PreUp= and the like), Table= and SaveConfig= are refused: hooks
// are shell run as root, and the gateway owns its routes. Everything
// else, [Peer] sections included, goes to wg setconf as it is, which
// checks it.
func ParseWGQuick(data string) (*Tunnel, error) {
	t := &Tunnel{}
	var conf strings.Builder
	section := ""
	for i, line := range strings.Split(data, "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			section = strings.ToLower(line)
			if section != "[interface]" && section != "[peer]" {
				return nil, fmt.Errorf("line %d: unknown section %s", i+1, line)
			}
			conf.WriteString(line + "\n")
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || section == "" {
			return nil, fmt.Errorf("line %d: want Key = Value in [Interface] or [Peer]", i+1)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if section == "[peer]" {
			conf.WriteString(k + " = " + v + "\n")
			continue
		}
		switch strings.ToLower(k) {
		case "address":
			for _, a := range strings.Split(v, ",") {
				a = strings.TrimSpace(a)
				p, err := netip.ParsePrefix(a)
				if err != nil {
					addr, aerr := netip.ParseAddr(a)
					if aerr != nil {
						return nil, fmt.Errorf("line %d: Address = %s: %v", i+1, a, err)
					}
					p = netip.PrefixFrom(addr, addr.BitLen())
				}
				if p.Addr().Is4() {
					t.Address = append(t.Address, p)
				}
			}
		case "dns":
			for _, d := range strings.Split(v, ",") {
				t.DNS = append(t.DNS, strings.TrimSpace(d))
			}
		case "mtu":
			mtu, err := strconv.Atoi(v)
			if err != nil || mtu < 576 || mtu > 65535 {
				return nil, fmt.Errorf("line %d: MTU = %s: want 576 to 65535", i+1, v)
			}
			t.MTU = mtu
		case "table", "preup", "postup", "predown", "postdown", "saveconfig":
			return nil, fmt.Errorf("line %d: %s= is not supported in a cyac gateway", i+1, k)
		default:
			conf.WriteString(k + " = " + v + "\n")
		}
	}
	if len(t.Address) == 0 {
		return nil, fmt.Errorf("[Interface] needs an IPv4 Address=")
	}
	t.SetConf = conf.String()
	return t, nil
}
