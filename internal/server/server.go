// Package server is the cyac daemon's API. Boxes are what the conf
// defines and their units run; the server only looks at them, reaches
// into them (exec, console), asks systemd to start or stop them, and
// keeps the proxy's routes and tokens. See package api for the endpoints.
package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/net/idna"
	"golang.org/x/sys/unix"

	"github.com/containmentzone/cyacrt/internal/api"
	"github.com/containmentzone/cyacrt/internal/conf"
	"github.com/containmentzone/cyacrt/internal/lease"
	"github.com/containmentzone/cyacrt/internal/proxy"
	"github.com/containmentzone/cyacrt/internal/run"
	"github.com/containmentzone/cyacrt/internal/sh"
	"github.com/containmentzone/cyacrt/internal/token"
	"github.com/containmentzone/cyacrt/internal/units"
)

type Server struct {
	Conf   string      // conf dir; boxes are what it defines
	Leases string      // lease dir, for box addresses (see package lease)
	Run    *run.Runner // to see which boxes run, and reach them
	// Routes is where exposed routes are kept (see proxy.SaveRoute).
	Routes string
	// Domain is the root domain: port p of box b answers at <p>.<b>.<Domain>.
	Domain string
	// RoutesChanged is called after every route change (the route table's Reload).
	RoutesChanged func() error
	// Tokens is what opens exposed hosts (see token.Store); the proxy
	// picks up changes by itself.
	Tokens *token.Store

	mu sync.Mutex // serializes route changes

	stateMu sync.Mutex
	states  map[string]api.State // by kind/name, as supervisors report them
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/boxes", s.list)
	mux.HandleFunc("POST /v1/boxes/{name}/start", s.unit("start"))
	mux.HandleFunc("POST /v1/boxes/{name}/stop", s.unit("stop"))
	mux.HandleFunc("PUT /v1/boxes/{name}/route", s.expose)
	mux.HandleFunc("DELETE /v1/boxes/{name}/route", s.unexpose)
	mux.HandleFunc("POST /v1/boxes/{name}/exec", s.exec)
	mux.HandleFunc("POST /v1/boxes/{name}/console", s.console)
	mux.HandleFunc("POST /v1/boxes/{name}/reseed", s.reseed)
	mux.HandleFunc("PUT /v1/state/{kind}/{name}", s.report)
	mux.HandleFunc("GET /v1/tokens", s.listTokens)
	mux.HandleFunc("POST /v1/tokens", s.createToken)
	mux.HandleFunc("POST /v1/tokens/{id}/expire", s.expireToken)
	mux.HandleFunc("DELETE /v1/tokens/{id}", s.deleteToken)
	return logRequests(mux)
}

// statusWriter records the status code for logRequests. Unwrap keeps
// Hijack and Flush reachable through http.ResponseController.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack is only used by exec and console, which then answer 101 themselves.
func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.status = http.StatusSwitchingProtocols
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		h.ServeHTTP(sw, r)
		slog.Info("api", "method", r.Method, "path", r.URL.Path, "status", sw.status, "took", time.Since(start).Round(time.Millisecond))
	})
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		v = api.Error{Error: err.Error()}
	}
	json.NewEncoder(w).Encode(v)
}

// box returns the box the conf defines as name.
func (s *Server) box(name string) (*conf.Box, error) {
	c, probs, err := conf.Load(s.Conf)
	if err != nil {
		return nil, err
	}
	for _, p := range probs {
		if p.Kind == conf.KindBox && p.Name == name {
			return nil, fmt.Errorf("%s: %w", conf.Path(s.Conf, p.Kind, p.Name), p.Err)
		}
	}
	if b := c.Boxes[name]; b != nil {
		return b, nil
	}
	return nil, fmt.Errorf("no box %q (no %s)", name, conf.Path(s.Conf, conf.KindBox, name))
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	c, _, err := conf.Load(s.Conf)
	if err != nil {
		reply(w, nil, err)
		return
	}
	if err := lease.Read(s.Leases, c); err != nil {
		reply(w, nil, err)
		return
	}
	routes, err := proxy.LoadRoutes(s.Routes)
	if err != nil {
		reply(w, nil, err)
		return
	}
	out := []api.Box{}
	for _, name := range conf.Sorted(c.Boxes) {
		b := c.Boxes[name]
		v := api.Box{Name: name, Image: b.Workload.Image, Network: b.Network, State: s.state(conf.KindBox, name)}
		if b.Address.IsValid() {
			v.IP = b.Address.String()
		}
		if rt, ok := routes[name]; ok {
			v.Route = &api.Route{Hosts: proxy.Hosts(name, s.Domain, rt)}
		}
		out = append(out, v)
	}
	reply(w, out, nil)
}

// report takes a supervisor's word for what its workload is doing.
func (s *Server) report(w http.ResponseWriter, r *http.Request) {
	if uid, ok := r.Context().Value(peerUID{}).(uint32); !ok || uid != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(api.Error{Error: "only root's supervisors report states"})
		return
	}
	var st api.State
	if err := json.NewDecoder(r.Body).Decode(&st); err != nil {
		reply(w, nil, err)
		return
	}
	kind, name := r.PathValue("kind"), r.PathValue("name")
	if kind != conf.KindBox && kind != conf.KindService || !conf.ValidName(name) {
		reply(w, nil, fmt.Errorf("no workload %s %s", kind, name))
		return
	}
	s.setState(kind, name, st, true)
	reply(w, struct{}{}, nil)
}

// Recovered takes a state the daemon asked a supervisor for when it
// started (see run.Runner.Supervised). A report that arrived meanwhile is
// newer, so it wins.
func (s *Server) Recovered(kind, name string, st api.State) { s.setState(kind, name, st, false) }

// setState records st for kind/name; a recovered one only if there is
// none yet. An Error stays while the workload stops, until it starts
// again.
func (s *Server) setState(kind, name string, st api.State, reported bool) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.states == nil {
		s.states = map[string]api.State{}
	}
	old, ok := s.states[kind+"/"+name]
	if ok && !reported {
		return
	}
	if st.Error == "" && (st.Phase == api.Stopping || st.Phase == api.Stopped) {
		st.Error = old.Error
	}
	if st.Phase != old.Phase {
		slog.Info("state", "kind", kind, "name", name, "phase", st.Phase, "error", st.Error)
	}
	s.states[kind+"/"+name] = st
}

// state is kind/name's last reported state. One no supervisor has spoken
// for is stopped, unless its runtime says it runs: a workload started
// before its supervisor could report.
func (s *Server) state(kind, name string) api.State {
	s.stateMu.Lock()
	st, ok := s.states[kind+"/"+name]
	s.stateMu.Unlock()
	if ok {
		return st
	}
	if rt, _ := s.Run.Running(kind, name); rt != nil {
		return api.State{Phase: api.Running, Runtime: rt.Name()}
	}
	return api.State{Phase: api.Stopped}
}

type peerUID struct{}

// ConnContext is the API server's http.Server.ConnContext: it notes the
// uid of the process on the other end of the socket, for what only root
// may do.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return ctx
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return ctx
	}
	var cred *unix.Ucred
	raw.Control(func(fd uintptr) {
		cred, err = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if err != nil || cred == nil {
		return ctx
	}
	return context.WithValue(ctx, peerUID{}, cred.Uid)
}

// unit starts or stops the box's unit; systemd does the rest.
func (s *Server) unit(verb string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if _, err := s.box(name); err != nil {
			reply(w, nil, err)
			return
		}
		reply(w, struct{}{}, sh.Run("systemctl", verb, units.Name(conf.KindBox, name)))
	}
}

// reseed asks for the box's disk to be seeded again on its next start,
// and restarts it if it runs, so that is now.
func (s *Server) reseed(w http.ResponseWriter, r *http.Request) {
	var req api.Reseed
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		reply(w, nil, err)
		return
	}
	name := r.PathValue("name")
	if _, err := s.box(name); err != nil {
		reply(w, nil, err)
		return
	}
	if err := s.Run.MarkReseed(name, req.Force); err != nil {
		reply(w, nil, err)
		return
	}
	reply(w, struct{}{}, sh.Run("systemctl", "try-restart", units.Name(conf.KindBox, name)))
}

func (s *Server) expose(w http.ResponseWriter, r *http.Request) {
	var req api.Expose
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		reply(w, nil, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	name := r.PathValue("name")
	route, err := s.addRoute(name, req)
	reply(w, s.exposed(name, route), err)
}

// addRoute exposes the image's default ports and req's on top, replacing
// any earlier route.
func (s *Server) addRoute(name string, req api.Expose) (*proxy.Route, error) {
	if _, err := s.box(name); err != nil {
		return nil, err
	}
	user := map[string]int{}
	maps.Copy(user, req.Ports)
	var image map[string]int
	if img := s.Run.Image(conf.KindBox, name); img != nil {
		image = img.Expose
	}
	if len(image) == 0 && len(user) == 0 {
		return nil, errors.New("no ports given, and the image exposes none")
	}
	route, err := s.route(name, image, user)
	if err != nil {
		return nil, err
	}
	if err := s.saveRoute(name, route); err != nil {
		return nil, err
	}
	slog.Info("exposed route", "box", name, "ports", route.Ports)
	return route, s.RoutesChanged()
}

// route is box name's route: the image's expositions with the user's on
// top.
func (s *Server) route(name string, image, user map[string]int) (*proxy.Route, error) {
	ports := map[string]int{}
	maps.Copy(ports, image)
	maps.Copy(ports, user)
	for n, p := range ports {
		if !conf.ValidName(n) {
			return nil, fmt.Errorf("invalid port name %q", n)
		}
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("%s: need a port between 1 and 65535", n)
		}
	}
	// autocert only serves hosts that pass the same check (no "--" in
	// positions 3 and 4, no trailing hyphen).
	for h := range proxy.Hosts(name, s.Domain, proxy.Route{Ports: ports}) {
		if _, err := idna.Lookup.ToASCII(h); err != nil {
			return nil, fmt.Errorf("%s can't get a certificate: %w", h, err)
		}
	}
	return &proxy.Route{Ports: ports, UserExpositions: user, ImageExpositions: image}, nil
}

// saveRoute replaces box name's route. Ports it no longer has lose their
// tokens first, so a failure here leaves the old route to try again with.
func (s *Server) saveRoute(name string, r *proxy.Route) error {
	if err := s.dropPortTokens(name, slices.Collect(maps.Keys(r.Ports))); err != nil {
		return err
	}
	return proxy.SaveRoute(s.Routes, name, r)
}

// SyncRoutes brings every route's image expositions up to date with its
// box's image, which changes when the box is reseeded from another one.
// The user's stay on top. A route saved before the two were kept apart
// counts the ports that differ from the image's as the user's.
func (s *Server) SyncRoutes() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	routes, err := proxy.LoadRoutes(s.Routes)
	if err != nil {
		return err
	}
	changed := false
	for _, name := range slices.Sorted(maps.Keys(routes)) {
		old := routes[name]
		img := s.Run.Image(conf.KindBox, name)
		if img == nil { // not seeded (yet): nothing to follow
			continue
		}
		user := old.UserExpositions
		if user == nil {
			user = map[string]int{}
			for n, p := range old.Ports {
				if img.Expose[n] != p {
					user[n] = p
				}
			}
		} else if maps.Equal(old.ImageExpositions, img.Expose) {
			continue
		}
		// An image that drops its last label leaves a route with no
		// ports, which serves nothing until exposed again.
		route, err := s.route(name, img.Expose, user)
		if err != nil {
			slog.Error("route can't follow the image", "box", name, "err", err)
			continue
		}
		if err := s.saveRoute(name, route); err != nil {
			return err
		}
		slog.Info("route follows the image", "box", name, "ports", route.Ports)
		changed = true
	}
	if !changed {
		return nil
	}
	return s.RoutesChanged()
}

// exposed is what expose answers: every host, with how many live tokens
// open it.
func (s *Server) exposed(name string, r *proxy.Route) *api.Exposed {
	if r == nil {
		return nil
	}
	toks, _ := s.Tokens.List()
	e := &api.Exposed{Hosts: map[string]api.Host{}}
	for n, port := range r.Ports {
		h := api.Host{Port: port}
		for _, t := range toks {
			if t.Live(time.Now()) && t.Covers(token.DefaultTenant, name, n) {
				h.Tokens++
			}
		}
		e.Hosts[proxy.Host(n, name, s.Domain)] = h
	}
	return e
}

func (s *Server) unexpose(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := r.PathValue("name")
	routes, err := proxy.LoadRoutes(s.Routes)
	if err == nil {
		if _, ok := routes[name]; !ok {
			err = fmt.Errorf("%s is not exposed", name)
		}
	}
	if err == nil { // tokens first, so a failure leaves the route to retry with
		err = s.dropPortTokens(name, nil)
	}
	if err == nil {
		err = proxy.SaveRoute(s.Routes, name, nil)
	}
	if err == nil {
		slog.Info("removed route", "box", name)
		err = s.RoutesChanged()
	}
	reply(w, struct{}{}, err)
}

// command returns a command that runs args inside the running box; start
// it with a terminal on its stdio. It runs as the image's login user, if
// it named one, unless root is set, with TERM set to term if given.
func (s *Server) command(name string, args []string, root bool, term string) (*exec.Cmd, error) {
	if _, err := s.box(name); err != nil {
		return nil, err
	}
	rt, m := s.Run.Running(conf.KindBox, name)
	if rt == nil {
		return nil, fmt.Errorf("%s is not running", name)
	}
	if img := s.Run.Image(conf.KindBox, name); img != nil && img.User != "" && !root {
		// A login shell, so the user's HOME, profile and MOTD apply. With
		// -c, runuser starts a new session, which would leave the shell
		// without a controlling terminal (no job control); --pty gives it one.
		args = []string{"runuser", "--pty", "-l", img.User, "-c", sh.Quote(args)}
	}
	if term != "" {
		// runuser -l keeps TERM.
		args = append([]string{"env", "TERM=" + term}, args...)
	}
	return rt.Command(m, args)
}

// exec runs a command on a pty in the box, then switches the connection to
// raw terminal bytes in both directions until the command exits.
// TODO: window resizes after start, exit status.
func (s *Server) exec(w http.ResponseWriter, r *http.Request) {
	var req api.Exec
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		reply(w, nil, err)
		return
	}
	name := r.PathValue("name")
	cmd, err := s.command(name, req.Args, req.Root, req.Term)
	if err != nil {
		reply(w, nil, err)
		return
	}
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: req.Rows, Cols: req.Cols})
	if err != nil {
		reply(w, nil, err)
		return
	}
	defer tty.Close()
	slog.Info("exec started", "box", name, "args", req.Args, "root", req.Root, "pid", cmd.Process.Pid)

	conn, buf, err := upgrade(w, api.ExecUpgrade)
	if err != nil {
		cmd.Process.Kill()
		return
	}
	defer conn.Close()

	go io.Copy(tty, buf) // client keystrokes; ends when the conn closes
	io.Copy(conn, tty)   // command output; ends when the command exits
	err = cmd.Wait()
	slog.Info("exec ended", "box", name, "pid", cmd.Process.Pid, "err", err)
}

// upgrade takes over the connection and answers 101 with token.
func upgrade(w http.ResponseWriter, token string) (net.Conn, *bufio.ReadWriter, error) {
	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, nil, err
	}
	fmt.Fprintf(buf, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", token)
	return conn, buf, buf.Flush()
}

// console streams the tail of the box's console log, then follows it, and
// writes what the client types into the console's input FIFO. When
// nothing reads that FIFO (a stopped box, or an init like systemd under
// runc that detaches from its stdio) it is output only.
func (s *Server) console(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := s.box(name); err != nil {
		reply(w, nil, err)
		return
	}
	logPath, inPath := s.Run.Console(conf.KindBox, name)
	log, err := os.Open(logPath)
	if err != nil {
		reply(w, nil, fmt.Errorf("%s has no console output yet", name))
		return
	}
	defer log.Close()
	if fi, err := log.Stat(); err == nil {
		log.Seek(max(0, fi.Size()-16<<10), io.SeekStart)
	}
	// Non-blocking, so this fails instead of hanging when nobody reads the
	// FIFO or it doesn't exist.
	var in io.Writer = io.Discard
	if f, err := os.OpenFile(inPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		defer f.Close()
		in = f
	}

	io.Copy(io.Discard, r.Body) // so a request body isn't taken for keystrokes
	conn, buf, err := upgrade(w, api.ConsoleUpgrade)
	if err != nil {
		return
	}
	defer conn.Close()
	if in == io.Discard {
		fmt.Fprintf(conn, "[output only: %s is stopped, or its init doesn't read the console]\r\n", name)
	}
	slog.Info("console attached", "box", name)
	defer slog.Info("console detached", "box", name)

	done := make(chan struct{})
	go func() {
		io.Copy(in, buf) // ends when the client detaches
		close(done)
	}()
	p := make([]byte, 32<<10)
	for {
		n, err := log.Read(p)
		if n > 0 {
			if _, err := conn.Write(p[:n]); err != nil {
				return
			}
		}
		if err == io.EOF {
			select {
			case <-done:
				return
			case <-time.After(200 * time.Millisecond):
			}
		} else if err != nil {
			return
		}
	}
}
