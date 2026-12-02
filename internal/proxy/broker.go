package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// The broker is how the proxy, which runs unprivileged and on no box's
// network, reaches boxes: the daemon listens on a unix socket only the
// proxy's group can open, and answers one request per connection, a line
// of JSON:
//
//	{"op":"state"}              a line of JSON: every exposed host and live
//	                            token (see State)
//	{"op":"dial","host":"<h>","port":<p>}
//	                            "OK" with a connection to h's box and port
//	                            passed along (SCM_RIGHTS), or "ERR <reason>";
//	                            p is the port the proxy last heard of, and a
//	                            host whose port has changed since is refused,
//	                            so a connection never lands in the proxy's
//	                            pool under another port's key
//
// The daemon opens the connection from inside the box (see
// driver.Runtime.Dial) and hands it over; it never carries the traffic.
// The proxy can only name hosts, so it reaches exposed ports and nothing
// else, not the VMs' exec agents either.
// DefaultBroker is where the daemon serves the proxy.
const DefaultBroker = "/run/cyac/proxy.sock"

type brokerRequest struct {
	Op   string `json:"op"`
	Host string `json:"host,omitempty"`
	Port uint16 `json:"port,omitempty"`
}

// ServeBroker answers the proxy on ln from t, opening connections with
// dial.
func ServeBroker(ln *net.UnixListener, t *Table, dial func(Target) (net.Conn, error)) error {
	for {
		c, err := ln.AcceptUnix()
		if err != nil {
			return err
		}
		go func() {
			defer c.Close()
			if err := broker(c, t, dial); err != nil {
				slog.Warn("proxy broker", "err", err)
			}
		}()
	}
}

func broker(c *net.UnixConn, t *Table, dial func(Target) (net.Conn, error)) error {
	c.SetDeadline(time.Now().Add(30 * time.Second))
	// A request is a short line; the proxy is not trusted with more.
	line, err := bufio.NewReader(io.LimitReader(c, 1024)).ReadBytes('\n')
	if err != nil {
		return err
	}
	var req brokerRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return err
	}
	switch req.Op {
	case "state":
		st, err := t.state()
		if err != nil {
			fmt.Fprintf(c, "ERR %v\n", err)
			return err
		}
		return json.NewEncoder(c).Encode(st)
	case "dial":
		tg, ok := t.Lookup(req.Host)
		if !ok {
			_, err := fmt.Fprintf(c, "ERR %s isn't exposed\n", req.Host)
			return err
		}
		if tg.Addr.Port() != req.Port {
			_, err := fmt.Fprintf(c, "ERR %s is on port %d now, not %d\n", req.Host, tg.Addr.Port(), req.Port)
			return err
		}
		conn, err := dial(tg)
		if err != nil {
			fmt.Fprintf(c, "ERR %v\n", err)
			return fmt.Errorf("%s: %w", req.Host, err)
		}
		defer conn.Close()
		f, err := conn.(interface{ File() (*os.File, error) }).File()
		if err != nil {
			fmt.Fprintf(c, "ERR %v\n", err)
			return err
		}
		defer f.Close()
		_, _, err = c.WriteMsgUnix([]byte("OK\n"), unix.UnixRights(int(f.Fd())), nil)
		return err
	default:
		return fmt.Errorf("unknown request %q", req.Op)
	}
}

func brokerCall(ctx context.Context, sock string, req brokerRequest) (*net.UnixConn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(30 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	c.SetDeadline(deadline)
	if err := json.NewEncoder(c).Encode(req); err != nil {
		c.Close()
		return nil, err
	}
	return c.(*net.UnixConn), nil
}

// fetchState asks the daemon for the exposed hosts and live tokens.
func fetchState(sock string) (State, error) {
	var st State
	c, err := brokerCall(context.Background(), sock, brokerRequest{Op: "state"})
	if err != nil {
		return st, err
	}
	defer c.Close()
	return st, json.NewDecoder(c).Decode(&st)
}

// dialBroker asks the daemon for a connection to host's box, on port.
func dialBroker(ctx context.Context, sock, host string, port uint16) (net.Conn, error) {
	c, err := brokerCall(ctx, sock, brokerRequest{Op: "dial", Host: host, Port: port})
	if err != nil {
		return nil, err
	}
	defer c.Close()
	buf, oob := make([]byte, 512), make([]byte, unix.CmsgSpace(4))
	n, oobn, _, _, err := c.ReadMsgUnix(buf, oob)
	if err != nil {
		return nil, err
	}
	var fds []int
	if msgs, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil {
		for _, m := range msgs {
			if rights, err := unix.ParseUnixRights(&m); err == nil {
				fds = append(fds, rights...)
			}
		}
	}
	files := make([]*os.File, len(fds))
	for i, fd := range fds {
		files[i] = os.NewFile(uintptr(fd), host)
		defer files[i].Close()
	}
	line := strings.TrimSpace(string(buf[:n]))
	if line != "OK" || len(files) != 1 {
		if r, ok := strings.CutPrefix(line, "ERR "); ok {
			return nil, errors.New(r)
		}
		return nil, fmt.Errorf("broker answered %q with %d fds", line, len(files))
	}
	return net.FileConn(files[0]) // its own copy of the fd
}
