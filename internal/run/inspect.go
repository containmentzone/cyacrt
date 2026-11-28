package run

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"

	"github.com/containmentzone/cyacrt/internal/box"
	"github.com/containmentzone/cyacrt/internal/conf"
	"github.com/containmentzone/cyacrt/internal/driver"
	"github.com/containmentzone/cyacrt/internal/render"
)

// What the daemon needs to see of a workload that a unit runs: whether it
// is up and under which runtime, and where its console is. None of this
// changes anything.

// Running returns the runtime kind/name runs under and the machine to
// reach it through, or nil if it isn't running.
func (r *Runner) Running(kind, name string) (driver.Runtime, *driver.Machine) {
	m := r.bare(kind, name)
	rtName, err := os.ReadFile(filepath.Join(m.RunDir, "runtime"))
	if err != nil {
		return nil, nil
	}
	for _, rt := range r.Runtimes {
		if rt.Name() == string(rtName) && rt.Running(m) {
			return rt, m
		}
	}
	return nil, nil
}

// Dial connects to port on the running box name, from inside it (see
// driver.Runtime.Dial); addr is its address.
func (r *Runner) Dial(name string, addr netip.AddrPort) (net.Conn, error) {
	rt, m := r.Running(conf.KindBox, name)
	if rt == nil {
		return nil, fmt.Errorf("box %s isn't running", name)
	}
	m.Link.Netns = render.NetnsPath(render.BoxNetns(name)) // runc's
	return rt.Dial(m, addr)
}

// Image returns the image defaults saved when kind/name's disk was
// seeded, or nil before the first start.
func (r *Runner) Image(kind, name string) *box.Box {
	b, err := loadImage(imagePath(r.store(kind), name))
	if err != nil {
		return nil
	}
	return b
}

// Console returns the paths of kind/name's console log and input FIFO.
func (r *Runner) Console(kind, name string) (log, in string) {
	m := r.bare(kind, name)
	return m.ConsoleLog, m.ConsoleIn
}
