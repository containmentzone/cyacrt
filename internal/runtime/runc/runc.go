// Package runc is the container runtime: it runs a box's disk, mounted on the host,
// with its own init (usually systemd) as PID 1, or with cyac-init as PID 1
// for a box in command or pause mode.
//
// This is NOT a security boundary: systemd needs CAP_SYS_ADMIN and a
// writable cgroup subtree, so treat these boxes as trusted. A confined
// machine (a service) gets neither, nor CAP_NET_ADMIN, so it can't undo
// the no-forwarding table in its netns.
package runc

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/containmentzone/cyacrt/internal/agent"
	"github.com/containmentzone/cyacrt/internal/driver"
	"github.com/containmentzone/cyacrt/internal/sh"
)

// Runtime implements driver.Runtime.
type Runtime struct {
	Init string // static cyac-init binary, bind-mounted for command and pause mode
	// GVisor runs the same bundle under runsc instead: the workload talks
	// to gVisor's kernel, not the host's, and its network stack takes
	// over the interfaces in the netns. Not for systemd boxes.
	GVisor bool
}

var _ driver.Runtime = Runtime{}

func (r Runtime) Name() string            { return r.bin() }
func (Runtime) LinkKind() driver.LinkKind { return driver.Netns }

// containerID ends in a suffix rather than starting with a prefix:
// runsc resolves an ID by prefix, so "cyac-x" would also name
// "cyac-x-y", and every command on x fails as ambiguous once x-y exists.
// Names never hold a dot, so no ID is a prefix of another.
func containerID(m *driver.Machine) string { return m.Name + ".cyac" }

// legacyID is what containers started before containerID changed are
// called. They keep it until they stop, so find still looks for it.
func legacyID(m *driver.Machine) string   { return "cyac-" + m.Name }
func rootfs(m *driver.Machine) string     { return filepath.Join(m.RunDir, "rootfs") }
func initConfig(m *driver.Machine) string { return filepath.Join(m.RunDir, "init.json") }
func dataDir(m *driver.Machine) string    { return filepath.Join(m.RunDir, "data") }

// bin is the OCI runtime's binary, which is also this runtime's name.
func (r Runtime) bin() string {
	if r.GVisor {
		return "runsc"
	}
	return "runc"
}

// cmd is the argv for one runtime subcommand. runsc gets --overlay2=none
// so writes land in the disk, as under runc, instead of in gVisor's
// default overlay, which is thrown away when the sandbox ends.
func (r Runtime) cmd(args ...string) []string {
	if r.GVisor {
		args = append([]string{"--overlay2=none"}, args...)
	}
	return append([]string{r.bin()}, args...)
}

func (r Runtime) run(args ...string) error {
	argv := r.cmd(args...)
	return sh.Run(argv[0], argv[1:]...)
}

func (r Runtime) Available() error {
	_, err := exec.LookPath(r.bin())
	return err
}

func (r Runtime) Start(m *driver.Machine) error {
	if err := os.Mkdir(rootfs(m), 0o755); err != nil {
		return err
	}
	if err := sh.Run("mount", m.Disk, rootfs(m)); err != nil {
		return err
	}
	// The zvol may have grown since the last start (DiskSize). A container
	// can't be trusted with its block device, so the host grows the
	// filesystem, online; this does nothing if it already fills the zvol.
	if err := sh.Run("resize2fs", m.Disk); err != nil {
		return err
	}
	// The data disk holds the volumes the spec bind-mounts (see
	// containerSpec). FillVolumes grew it, if it had to.
	if m.Data != "" {
		if err := os.Mkdir(dataDir(m), 0o700); err != nil {
			return err
		}
		if err := sh.Run("mount", "-o", "discard", m.Data, dataDir(m)); err != nil {
			return err
		}
		if err := checkVolumes(dataDir(m), m.Volumes); err != nil {
			return err
		}
	}
	if err := agent.WriteNetConfig(rootfs(m), m.Init); err != nil {
		return err
	}
	if m.Init.Mode != "" {
		conf, err := json.Marshal(m.Init)
		if err != nil {
			return err
		}
		if err := os.WriteFile(initConfig(m), conf, 0o644); err != nil {
			return err
		}
	}
	spec, err := json.MarshalIndent(r.containerSpec(m), "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(m.RunDir, "config.json"), spec, 0o600); err != nil {
		return err
	}
	log, in, err := driver.OpenConsole(m)
	if err != nil {
		return err
	}
	defer log.Close()
	defer in.Close()
	// Detached: the container's stdio is the console log and FIFO, and
	// runc returns once init is running.
	argv := r.cmd("run", "--detach", "--bundle", m.RunDir, containerID(m))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, log, log
	return cmd.Run()
}

func (r Runtime) Stop(m *driver.Machine) error {
	// SIGRTMIN+3 (37 on Linux) asks systemd (or cyac-init) for a clean
	// halt; runc only takes it by number.
	id, _, err := r.find(m)
	if err != nil {
		return err
	}
	if err := r.run("kill", id, "37"); err != nil {
		return err
	}
	for range 60 {
		if !r.Running(m) {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return r.run("kill", id, "KILL")
}

// Running is false only once the runtime lists the container as
// something other than running, or not at all. If the runtime can't say,
// it counts as running: the supervisor must not walk away from a
// container it can no longer see.
func (r Runtime) Running(m *driver.Machine) bool {
	_, st, err := r.find(m)
	if err != nil {
		log.Printf("%s: %v; taking it as still running", m.Name, err)
		return true
	}
	return st == specs.StateRunning
}

// find is the container's ID and status as the runtime lists it: under
// containerID, or else under legacyID. A container that isn't listed has
// status "" and containerID. It reads list rather than state, which
// matches IDs exactly where runsc's state takes any unique prefix.
func (r Runtime) find(m *driver.Machine) (string, specs.ContainerState, error) {
	argv := r.cmd("list", "--format", "json")
	out, err := exec.Command(argv[0], argv[1:]...).Output()
	if err != nil {
		return containerID(m), "", fmt.Errorf("%s list: %w", r.bin(), err)
	}
	var list []specs.State // runc's own fields are a superset
	if err := json.Unmarshal(out, &list); err != nil {
		return containerID(m), "", fmt.Errorf("%s list: %w", r.bin(), err)
	}
	for _, id := range []string{containerID(m), legacyID(m)} {
		for _, c := range list {
			if c.ID == id {
				return id, c.Status, nil
			}
		}
	}
	return containerID(m), "", nil
}

func (r Runtime) Cleanup(m *driver.Machine) {
	// Without the list, only the new ID is safe to delete blind: runsc
	// could resolve a legacy one that isn't there to another container
	// by prefix. A legacy container left behind is logged below.
	id, _, _ := r.find(m)
	err := r.run("delete", "--force", id)
	// Delete fails for a container that was never there; only one it
	// leaves behind matters. Its netns keeps its legs, so the next start
	// would fail on them with nothing in the log to say why.
	if id, st, ferr := r.find(m); st != "" {
		log.Printf("%s: %s is still there (%s) after %v", m.Name, id, st, err)
	} else if ferr != nil {
		log.Printf("%s: can't confirm %s or %s is gone: %v", m.Name, containerID(m), legacyID(m), ferr)
	}
	sh.Run("umount", rootfs(m))
	sh.Run("umount", dataDir(m))
}

// Dial connects from the box's netns. Not under gVisor: its netstack
// takes eth0's address over, so the host side of the netns has nothing
// to connect to.
func (r Runtime) Dial(m *driver.Machine, addr netip.AddrPort) (net.Conn, error) {
	if r.GVisor {
		return nil, errors.New("a box under runsc can't be reached from the host")
	}
	return driver.DialIn(m.Link.Netns, addr)
}

func (r Runtime) Command(m *driver.Machine, args []string) (*exec.Cmd, error) {
	// runsc has no -t: it gives the process a pty when its stdio is one.
	// Without the list, exec on the new ID fails, which is all it can do.
	id, _, _ := r.find(m)
	argv := r.cmd("exec", "-t", id)
	if r.GVisor {
		argv = r.cmd("exec", id)
	}
	return exec.Command(argv[0], append(argv[1:], args...)...), nil
}

func (r Runtime) containerSpec(m *driver.Machine) *specs.Spec {
	caps := boxCaps
	if m.Confined {
		caps = confinedCaps
	}
	period := uint64(100_000)
	quota := int64(m.CPUs) * int64(period)
	mem := int64(m.MemMiB) << 20
	args := m.Init.Args
	var initMounts []specs.Mount
	if m.Init.Mode != "" {
		// cyac-init finds itself and its config in /run/cyac, as in a VM.
		args = []string{"/run/cyac/init"}
		initMounts = []specs.Mount{
			{Destination: "/run/cyac/init", Type: "bind", Source: r.Init, Options: []string{"bind", "ro"}},
			{Destination: "/run/cyac/config.json", Type: "bind", Source: initConfig(m), Options: []string{"bind", "ro"}},
		}
	}
	for _, v := range m.Volumes {
		initMounts = append(initMounts, specs.Mount{Destination: v, Type: "bind",
			Source: filepath.Join(dataDir(m), agent.VolumeDir(v)), Options: []string{"rbind"}})
	}
	if m.Secrets != "" {
		initMounts = append(initMounts, specs.Mount{Destination: "/run/secrets", Type: "bind", Source: m.Secrets,
			Options: []string{"rbind", "ro", "nosuid", "nodev", "noexec"}})
	}
	var devices []specs.LinuxDevice
	if !m.Confined {
		// A box gets /dev/net/tun so VPNs like tailscale can run in it,
		// as they can in a VM.
		mode := os.FileMode(0o666)
		devices = []specs.LinuxDevice{{Path: "/dev/net/tun", Type: "c", Major: 10, Minor: 200, FileMode: &mode}}
	}
	return &specs.Spec{
		Version:  specs.Version,
		Root:     &specs.Root{Path: "rootfs"},
		Hostname: m.Name,
		Process: &specs.Process{
			Args: args,
			// systemd reads $container to skip units that make no sense here.
			Env:             []string{"container=cyac", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
			Cwd:             "/",
			Capabilities:    &specs.LinuxCapabilities{Bounding: caps, Effective: caps, Permitted: caps},
			NoNewPrivileges: m.Confined,
		},
		Mounts: append(baseMounts(m.Confined), initMounts...),
		Linux: &specs.Linux{
			Namespaces: []specs.LinuxNamespace{
				{Type: specs.PIDNamespace}, {Type: specs.IPCNamespace}, {Type: specs.UTSNamespace},
				{Type: specs.MountNamespace}, {Type: specs.CgroupNamespace},
				{Type: specs.NetworkNamespace, Path: m.Link.Netns},
			},
			Devices:     devices,
			CgroupsPath: "/cyac/" + m.Name,
			Resources: &specs.LinuxResources{
				Memory: &specs.LinuxMemory{Limit: &mem},
				CPU:    &specs.LinuxCPU{Quota: &quota, Period: &period},
			},
			MaskedPaths:   []string{"/proc/kcore", "/proc/keys", "/proc/timer_list", "/sys/firmware"},
			ReadonlyPaths: []string{"/proc/bus", "/proc/fs", "/proc/irq", "/proc/sys", "/proc/sysrq-trigger"},
		},
	}
}

// boxCaps are what systemd as PID 1 needs.
var boxCaps = []string{
	"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_DAC_READ_SEARCH", "CAP_FOWNER", "CAP_FSETID",
	"CAP_KILL", "CAP_SETGID", "CAP_SETUID", "CAP_SETPCAP", "CAP_SETFCAP",
	"CAP_NET_BIND_SERVICE", "CAP_NET_RAW", "CAP_NET_ADMIN", "CAP_IPC_LOCK",
	"CAP_SYS_CHROOT", "CAP_SYS_ADMIN", "CAP_SYS_NICE", "CAP_SYS_RESOURCE",
	"CAP_MKNOD", "CAP_AUDIT_WRITE", "CAP_LEASE",
}

// confinedCaps are docker's defaults without CAP_NET_RAW, CAP_MKNOD and
// CAP_SYS_CHROOT: enough to drop to the image's user and bind low ports.
var confinedCaps = []string{
	"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FOWNER", "CAP_FSETID", "CAP_KILL",
	"CAP_SETGID", "CAP_SETUID", "CAP_SETPCAP", "CAP_SETFCAP",
	"CAP_NET_BIND_SERVICE", "CAP_AUDIT_WRITE",
}

// baseMounts is the container's /proc, /dev, /sys and tmpfs mounts. A box
// gets a writable cgroup subtree for systemd; a confined machine doesn't.
func baseMounts(confined bool) []specs.Mount {
	mounts := []specs.Mount{
		{Destination: "/proc", Type: "proc", Source: "proc", Options: []string{"nosuid", "noexec", "nodev"}},
		{Destination: "/dev", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "strictatime", "mode=755", "size=65536k"}},
		{Destination: "/dev/pts", Type: "devpts", Source: "devpts", Options: []string{"nosuid", "noexec", "newinstance", "ptmxmode=0666", "mode=0620"}},
		{Destination: "/dev/shm", Type: "tmpfs", Source: "shm", Options: []string{"nosuid", "noexec", "nodev", "mode=1777", "size=65536k"}},
		{Destination: "/dev/mqueue", Type: "mqueue", Source: "mqueue", Options: []string{"nosuid", "noexec", "nodev"}},
		{Destination: "/sys", Type: "sysfs", Source: "sysfs", Options: []string{"nosuid", "noexec", "nodev", "ro"}},
		{Destination: "/run", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "nodev", "mode=755"}},
		{Destination: "/tmp", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "nodev", "mode=1777"}},
	}
	if !confined {
		// With a cgroup namespace, systemd gets a writable view of its own subtree only.
		mounts = append(mounts, specs.Mount{Destination: "/sys/fs/cgroup", Type: "cgroup", Source: "cgroup", Options: []string{"nosuid", "noexec", "nodev", "rw"}})
	}
	return mounts
}

// checkVolumes makes sure each volume's directory on the data disk at
// data is one. The box writes that disk (a VM's guest as well), and runc
// would follow a symlink there on the host when it bind-mounts it.
func checkVolumes(data string, vols []string) error {
	for _, v := range vols {
		fi, err := os.Lstat(filepath.Join(data, agent.VolumeDir(v)))
		if err != nil {
			return fmt.Errorf("volume %s: %w", v, err)
		}
		if !fi.IsDir() {
			return fmt.Errorf("volume %s: %s on the data disk is not a directory", v, agent.VolumeDir(v))
		}
	}
	return nil
}
