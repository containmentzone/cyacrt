// Package client talks to the cyac daemon over its unix socket.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"golang.org/x/term"

	"github.com/containmentzone/cyacrt/internal/api"
)

type Client struct {
	Socket string
	http   *http.Client
}

func New(socket string) *Client {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}
	return &Client{Socket: socket, http: &http.Client{Transport: &http.Transport{DialContext: dial}}}
}

// WithTimeout is c with a limit on each whole request, for callers that
// mustn't hang on a stuck daemon. Not for exec and console streams.
func (c *Client) WithTimeout(d time.Duration) *Client {
	h := *c.http
	h.Timeout = d
	return &Client{Socket: c.Socket, http: &h}
}

// Do sends in (if non-nil) as JSON and decodes the reply into out (if non-nil).
func (c *Client) Do(method, path string, in, out any) error {
	req, err := request(method, path, in)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return apiError(resp)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Exec runs args in the box with the local terminal attached.
func (c *Client) Exec(name string, args []string, root bool) error {
	req := api.Exec{Args: args, Root: root}
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		if w, h, err := term.GetSize(fd); err == nil {
			req.Cols, req.Rows = uint16(w), uint16(h)
		}
		req.Term = os.Getenv("TERM")
	}
	conn, br, err := c.upgrade("/v1/boxes/"+name+"/exec", api.ExecUpgrade, req)
	if err != nil {
		return fmt.Errorf("exec: %w", err)
	}
	defer conn.Close()
	defer rawTerminal()()
	go io.Copy(conn, os.Stdin)
	_, err = io.Copy(os.Stdout, br) // ends when the command exits
	return err
}

// DetachKey ends a console session: Ctrl-], as in telnet. So does ~. at
// the start of a line, as in ssh, for keyboards where Ctrl-] is awkward.
// Ctrl-C and Ctrl-D go to the box.
const DetachKey = 0x1d

// Console attaches the local terminal to the box's console until the user
// detaches.
func (c *Client) Console(name string) error {
	conn, br, err := c.upgrade("/v1/boxes/"+name+"/console", api.ConsoleUpgrade, nil)
	if err != nil {
		return fmt.Errorf("console: %w", err)
	}
	defer conn.Close()
	fmt.Fprintf(os.Stderr, "attached to %s's console; Ctrl-] or Enter ~ . detaches\n", name)
	defer rawTerminal()()

	detached := make(chan struct{})
	go func() {
		p := make([]byte, 1024)
		esc := escaper{lineStart: true}
		for {
			n, err := os.Stdin.Read(p)
			out, detach := esc.filter(p[:n])
			if _, werr := conn.Write(out); detach {
				close(detached)
				conn.Close()
				return
			} else if err != nil || werr != nil {
				return
			}
		}
	}()
	_, err = io.Copy(os.Stdout, br)
	select {
	case <-detached:
		return nil
	default:
		return err
	}
}

// escaper finds the detach sequences in console input.
type escaper struct {
	lineStart bool // the last byte ended a line
	tilde     bool // holding a ~ typed at the start of a line
}

// filter returns the bytes to send and whether the user asked to detach.
// After a held ~, . detaches, ~ sends one ~, and anything else sends both.
func (e *escaper) filter(in []byte) (out []byte, detach bool) {
	for _, b := range in {
		switch {
		case b == DetachKey:
			return out, true
		case e.tilde:
			e.tilde = false
			if b == '.' {
				return out, true
			}
			if b != '~' {
				out = append(out, '~')
			}
		case e.lineStart && b == '~':
			e.tilde = true
			continue
		}
		out = append(out, b)
		e.lineStart = b == '\r' || b == '\n'
	}
	return out, false
}

// rawTerminal puts stdin in raw mode if it is a terminal and returns the
// function that restores it.
func rawTerminal() func() {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return func() {}
	}
	old, err := term.MakeRaw(fd)
	if err != nil {
		return func() {}
	}
	return func() { term.Restore(fd, old) }
}

// upgrade POSTs body (if non-nil) to path asking to switch to token, and
// returns the raw connection once the daemon answers 101.
func (c *Client) upgrade(path, token string, body any) (net.Conn, *bufio.Reader, error) {
	req, err := request("POST", path, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", token)

	conn, err := net.Dial("unix", c.Socket)
	if err != nil {
		return nil, nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := func() (*http.Response, error) {
		if err := req.Write(conn); err != nil {
			return nil, err
		}
		return http.ReadResponse(br, req)
	}()
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer conn.Close()
		return nil, nil, apiError(resp)
	}
	return conn, br, nil
}

// request is a request to the daemon with body (if non-nil) as JSON.
func request(method, path string, body any) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	return http.NewRequest(method, "http://cyac"+path, r)
}

// apiError is the error a failed response carries, or its status.
func apiError(resp *http.Response) error {
	var e api.Error
	if json.NewDecoder(resp.Body).Decode(&e) != nil || e.Error == "" {
		return errors.New(resp.Status)
	}
	return errors.New(e.Error)
}
