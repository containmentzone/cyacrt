package driver

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"testing"
	"time"
)

// DialIn connects from inside a netns; this process's own will do, which
// still takes CAP_SYS_ADMIN.
func TestDialIn(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := DialIn("/proc/self/ns/net", netip.MustParseAddrPort(l.Addr().String()))
	if err != nil {
		t.Skip("no setns here:", err)
	}
	c.Close()

	// In another netns, the listener above isn't there.
	sleep := exec.Command("unshare", "-n", "sleep", "30")
	if err := sleep.Start(); err != nil {
		t.Skip("no unshare:", err)
	}
	defer sleep.Process.Kill()
	ns := fmt.Sprintf("/proc/%d/ns/net", sleep.Process.Pid)
	self, _ := os.Readlink("/proc/self/ns/net")
	for i := 0; ; i++ { // until it has unshared
		if other, _ := os.Readlink(ns); other != "" && other != self {
			break
		}
		if i == 100 {
			t.Fatal("unshare didn't")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if c, err := DialIn(ns, netip.MustParseAddrPort(l.Addr().String())); err == nil {
		c.Close()
		t.Error("reached the host's listener from another netns")
	}
	// And this goroutine's thread is still in ours.
	if c, err := net.Dial("tcp", l.Addr().String()); err != nil {
		t.Error(err)
	} else {
		c.Close()
	}
	if _, err := DialIn("/nonexistent", netip.MustParseAddrPort(l.Addr().String())); err == nil {
		t.Error("dialed from a netns that isn't there")
	}
}
