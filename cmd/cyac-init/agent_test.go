package main

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/containmentzone/cyacrt/internal/agent"
)

func TestSession(t *testing.T) {
	for _, tc := range []struct {
		script, want string
		status       int
	}{
		{"read l; echo got $l; exit 3", "got hello", 3},
		{"kill -9 $$", "", 137},
	} {
		host, guest := net.Pipe()
		go session(guest)
		if _, err := host.Write([]byte(`{"args":["sh","-c","` + tc.script + `"],"rows":24,"cols":80}` + "\nhello\n")); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		r := bufio.NewReader(host)
		for {
			typ, p, err := agent.ReadFrame(r)
			if err != nil {
				t.Fatalf("%q: %v (output %q)", tc.script, err, out.String())
			}
			if typ == agent.Output {
				out.Write(p)
				continue
			}
			if got := int(int32(binary.BigEndian.Uint32(p))); got != tc.status {
				t.Errorf("%q: status %d, want %d", tc.script, got, tc.status)
			}
			break
		}
		if !strings.Contains(out.String(), tc.want) {
			t.Errorf("%q: output %q, want %q", tc.script, out.String(), tc.want)
		}
		host.Close()
	}
}

// forward dials the address on the first line, says OK, and then passes
// bytes both ways, half-closes included; a bad address gets ERR.
func TestForward(t *testing.T) {
	app, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	go func() {
		c, err := app.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		b, _ := io.ReadAll(c) // until the host's half-close
		c.Write([]byte("echo " + string(b)))
	}()

	host, guest := socketPair(t)
	go forward(guest)
	host.Write([]byte(app.Addr().String() + "\nping"))
	r := bufio.NewReader(host)
	if line, _ := r.ReadString('\n'); line != "OK\n" {
		t.Fatalf("answer %q", line)
	}
	host.CloseWrite()
	if got, _ := io.ReadAll(r); string(got) != "echo ping" {
		t.Errorf("got %q", got)
	}

	host, guest = socketPair(t)
	go forward(guest)
	host.Write([]byte("nonsense\n"))
	if line, _ := bufio.NewReader(host).ReadString('\n'); !strings.HasPrefix(line, "ERR ") {
		t.Errorf("answer %q, want ERR", line)
	}
}

func socketPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) *net.UnixConn {
		f := os.NewFile(uintptr(fd), "pair")
		defer f.Close()
		c, err := net.FileConn(f)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c.(*net.UnixConn)
	}
	return conn(fds[0]), conn(fds[1])
}
