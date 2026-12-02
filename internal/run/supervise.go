package run

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/containmentzone/cyacrt/internal/api"
	"github.com/containmentzone/cyacrt/internal/conf"
)

// A workload's supervisor is its unit's `cyac run start`: it knows what
// the workload is doing (api.State), tells the daemon of every change
// (Runner.Report), and answers GET /state on a socket next to its record,
// so a daemon that restarts can ask (see Supervised). Its ExecStopPost,
// `cyac run stop`, reports the cleanup and the end the same way, without
// a socket.
type supervisor struct {
	kind, name string
	report     func(kind, name string, st api.State) error

	mu sync.Mutex
	st api.State

	kick chan struct{} // a change to report; holds one
	done chan struct{} // the reporter has stopped
	ln   net.Listener
}

// supervise starts reporting kind/name's state.
func (r *Runner) supervise(kind, name string) *supervisor {
	s := &supervisor{kind: kind, name: name, report: r.Report, kick: make(chan struct{}, 1), done: make(chan struct{})}
	if s.report == nil {
		s.report = func(string, string, api.State) error { return nil }
	}
	go s.reporter()
	return s
}

// reporter sends the latest state after every change. A change made while
// a report is on its way goes in the next one; states in between are
// skipped. A report that fails is sent again every few seconds until one
// gets through. It stops once kick is closed and the last report is sent,
// or has failed once more.
func (s *supervisor) reporter() {
	defer close(s.done)
	var retry <-chan time.Time
	failing := false
	for {
		open := true
		select {
		case _, open = <-s.kick:
		case <-retry:
		}
		if !open && !failing {
			return
		}
		st := s.state()
		err := s.report(s.kind, s.name, st)
		if err != nil && !failing {
			log.Printf("telling the daemon %s is %s: %v", s.name, st.Phase, err)
		}
		failing, retry = err != nil, nil
		if !open {
			return
		}
		if failing {
			retry = time.After(2 * time.Second)
		}
	}
}

func (s *supervisor) state() api.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

func (s *supervisor) update(fn func(st *api.State)) {
	if s == nil {
		return // a gateway's or network's run
	}
	s.mu.Lock()
	old := s.st
	fn(&s.st)
	if s.st.Phase != old.Phase || s.st.Op != old.Op {
		s.st.Since = time.Now()
	}
	s.mu.Unlock()
	select {
	case s.kick <- struct{}{}:
	default: // one is pending already
	}
}

// set moves to phase, busy with op.
func (s *supervisor) set(phase, op string) {
	s.update(func(st *api.State) { st.Phase, st.Op = phase, op })
}

// op is the Op of the current phase, for box.Store.Op.
func (s *supervisor) op(op string) {
	s.update(func(st *api.State) { st.Op = op })
}

func (s *supervisor) running(runtime string) {
	s.update(func(st *api.State) { st.Phase, st.Op, st.Runtime = api.Running, "", runtime })
}

// fail records err, if any, as why the workload is stopping.
func (s *supervisor) fail(err error) {
	if err != nil {
		s.update(func(st *api.State) { st.Error = err.Error() })
	}
}

// serve answers GET /state on path, until close.
func (s *supervisor) serve(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	os.Remove(path) // left by a supervisor that died; only one runs per unit
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	s.ln = ln
	mux := http.NewServeMux()
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s.state())
	})
	go http.Serve(ln, mux)
	return nil
}

// close stops serving, and gives the reports still to go out time to:
// one in flight and the last, each within the client's timeout. A daemon
// that isn't running fails them at once.
func (s *supervisor) close() {
	if s.ln != nil {
		s.ln.Close() // removes the socket file
	}
	close(s.kick)
	select {
	case <-s.done:
	case <-time.After(12 * time.Second):
		log.Printf("gave up telling the daemon %s is %s", s.name, s.state().Phase)
	}
}

func (r *Runner) socket(kind, name string) string {
	return filepath.Join(r.Dir, name+"."+kind+".sock")
}

func isWorkload(kind string) bool { return kind == conf.KindBox || kind == conf.KindService }

// Supervised asks every supervisor that answers on its socket for its
// state, and calls fn with each. A socket nobody answers on is a
// supervisor that died, whose unit's cleanup reports the end.
func (r *Runner) Supervised(fn func(kind, name string, st api.State)) error {
	socks, err := filepath.Glob(filepath.Join(r.Dir, "*.sock"))
	if err != nil {
		return err
	}
	for _, path := range socks {
		name, kind, _ := strings.Cut(strings.TrimSuffix(filepath.Base(path), ".sock"), ".")
		if !isWorkload(kind) || !conf.ValidName(name) {
			continue
		}
		st, err := askState(path)
		if err != nil {
			continue
		}
		fn(kind, name, st)
	}
	return nil
}

func askState(path string) (api.State, error) {
	var st api.State
	c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}}
	resp, err := c.Get("http://supervisor/state")
	if err != nil {
		return st, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return st, errors.New(resp.Status)
	}
	return st, json.NewDecoder(resp.Body).Decode(&st)
}
