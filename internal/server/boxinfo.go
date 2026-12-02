package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/creack/pty"

	"github.com/containmentzone/cyacrt/internal/api"
	"github.com/containmentzone/cyacrt/internal/conf"
	"github.com/containmentzone/cyacrt/internal/proxy"
	"github.com/containmentzone/cyacrt/internal/render"
)

// writeBoxInfo replaces /run/cyac/box.json in a box with $1, unless it
// holds that already. It needs only a shell, so it works the same in
// every runtime, whatever the box's init. NixOS keeps its tools out of
// the PATH runc gives commands.
const writeBoxInfo = `PATH=$PATH:/run/current-system/sw/bin; [ "$(cat /run/cyac/box.json 2>/dev/null)" = "$1" ] || { mkdir -p /run/cyac && printf '%s\n' "$1" >/run/cyac/box.json.new && mv -f /run/cyac/box.json.new /run/cyac/box.json; }`

// boxInfoRefresh is how often a box gets its info again though it didn't
// change: a VM that reboots in place keeps running to the host but
// starts with an empty /run.
const boxInfoRefresh = time.Minute

// SyncBoxInfo writes each running box's api.BoxInfo into it, where it
// changed since the last write or that was boxInfoRefresh ago, so what runs in a box can find the hosts
// it answers at. The daemon calls it every few seconds, which also
// catches boxes that just started, and after every route change.
// A box that isn't up far enough to run a command yet gets it next time.
func (s *Server) SyncBoxInfo() {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	c, _, err := conf.Load(s.Conf)
	if err != nil {
		slog.Error("box info", "err", err)
		return
	}
	routes, err := proxy.LoadRoutes(s.Routes)
	if err != nil {
		slog.Error("box info", "err", err)
		return
	}
	if s.infoErrs == nil {
		s.infoErrs = map[string]string{}
	}
	for name := range c.Boxes {
		if s.state(conf.KindBox, name).Phase != api.Running {
			continue
		}
		data, err := json.Marshal(boxInfo(name, s.Domain, routes[name]))
		if err != nil {
			continue
		}
		s.stateMu.Lock()
		last := s.infos[name]
		same := last.data == string(data) && time.Since(last.at) < boxInfoRefresh
		s.stateMu.Unlock()
		if same {
			continue
		}
		if err := s.writeBoxInfo(name, string(data)); err != nil {
			// Booting boxes fail for a while; say so once per error.
			if s.infoErrs[name] != err.Error() {
				slog.Warn("box info not written", "box", name, "err", err)
			}
			s.infoErrs[name] = err.Error()
			continue
		}
		delete(s.infoErrs, name)
		if last.data != string(data) {
			slog.Info("wrote box info", "box", name)
		}
		s.stateMu.Lock()
		if s.infos == nil {
			s.infos = map[string]boxInfoWrite{}
		}
		s.infos[name] = boxInfoWrite{string(data), time.Now()}
		s.stateMu.Unlock()
	}
}

// boxInfoWrite is what SyncBoxInfo last wrote into a box, and when.
type boxInfoWrite struct {
	data string
	at   time.Time
}

// boxInfo is what box name learns about itself, with r its route.
func boxInfo(name, domain string, r proxy.Route) api.BoxInfo {
	info := api.BoxInfo{Name: name, Domain: domain, Internal: name + "." + render.Domain, Ports: map[string]api.BoxPort{}}
	for n, port := range r.Ports {
		h := proxy.Host(n, name, domain)
		info.Ports[n] = api.BoxPort{Port: port, Host: h, URL: "https://" + h + "/"}
	}
	return info
}

func (s *Server) writeBoxInfo(name, data string) error {
	cmd, err := s.command(name, []string{"sh", "-c", writeBoxInfo, "sh", data}, true, "")
	if err != nil {
		return err
	}
	// On a pty, as exec runs commands: runc's -t and the VM agent want one.
	tty, err := pty.Start(cmd)
	if err != nil {
		return err
	}
	defer tty.Close()
	stuck := time.AfterFunc(10*time.Second, func() { cmd.Process.Kill() })
	defer stuck.Stop()
	out, _ := io.ReadAll(io.LimitReader(tty, 4<<10)) // EIO once it exits
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}
