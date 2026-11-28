package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/containmentzone/cyacrt/internal/agent"
)

// serveAgent runs commands for the daemon, which reaches it through
// the VMM's vsock device (see agent.Exec for the protocol). Commands
// run as root; the daemon wraps them in runuser for the login user. It
// also forwards the proxy's connections to TCP ports in the VM.
func serveAgent() error {
	fwd, err := listenVsock(agent.ForwardPort)
	if err != nil {
		return err
	}
	go func() { fatal(serve(fwd, forward)) }()
	execs, err := listenVsock(agent.Port)
	if err != nil {
		return err
	}
	return serve(execs, session)
}

func listenVsock(port uint32) (int, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return 0, fmt.Errorf("vsock: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		return 0, fmt.Errorf("vsock bind: %w", err)
	}
	return fd, unix.Listen(fd, 64)
}

func serve(fd int, handle func(io.ReadWriteCloser)) error {
	for {
		// Non-blocking, so the runtime's poller waits on it, not a thread.
		conn, _, err := unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		switch err {
		case nil:
			go handle(os.NewFile(uintptr(conn), "vsock"))
		case unix.EINTR, unix.ECONNABORTED, unix.EMFILE, unix.ENFILE, unix.ENOBUFS, unix.ENOMEM:
			// Out of descriptors or memory for now: wait for some to free
			// up instead of taking the agent, and every session, down.
			time.Sleep(100 * time.Millisecond)
		default:
			return err
		}
	}
}

// forward connects the host to a TCP address in the VM (see
// agent.DialTCP): the first line names it, the answer is OK or ERR, and
// after that bytes pass both ways until both sides are done.
func forward(conn io.ReadWriteCloser) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		return
	}
	addr, err := netip.ParseAddrPort(strings.TrimSpace(line))
	if err != nil {
		fmt.Fprintf(conn, "ERR %v\n", err)
		return
	}
	app, err := net.DialTimeout("tcp", addr.String(), 5*time.Second)
	if err != nil {
		fmt.Fprintf(conn, "ERR %v\n", err)
		return
	}
	defer app.Close()
	if _, err := io.WriteString(conn, "OK\n"); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		io.Copy(app, r)
		closeWrite(app)
		close(done)
	}()
	io.Copy(conn, app)
	closeWrite(conn)
	<-done
}

// closeWrite says "no more data" to the other side but keeps reading.
func closeWrite(c any) {
	switch c := c.(type) {
	case interface{ CloseWrite() error }:
		c.CloseWrite()
	case *os.File:
		unix.Shutdown(int(c.Fd()), unix.SHUT_WR)
	}
}

// session runs one command on a pty: terminal input comes in raw after
// the request line, output and the exit status go back as frames.
func session(conn io.ReadWriteCloser) {
	defer conn.Close()
	var mu sync.Mutex // frames come from two goroutines
	send := func(typ byte, p []byte) {
		mu.Lock()
		defer mu.Unlock()
		agent.WriteFrame(conn, typ, p)
	}
	exit := func(status int) {
		var p [4]byte
		binary.BigEndian.PutUint32(p[:], uint32(int32(status)))
		send(agent.Exit, p[:])
	}

	r := bufio.NewReader(conn)
	var req agent.Exec
	line, err := r.ReadBytes('\n')
	if err == nil {
		err = json.Unmarshal(line, &req)
	}
	if err == nil && len(req.Args) == 0 {
		err = fmt.Errorf("no command")
	}
	if err != nil {
		send(agent.Output, []byte("cyac-init: "+err.Error()+"\r\n"))
		exit(127)
		return
	}
	cmd := exec.Command(req.Args[0], req.Args[1:]...)
	cmd.Dir = "/"
	// NixOS keeps its tools out of the usual directories.
	cmd.Env = []string{defaultEnv + ":/run/wrappers/bin:/run/current-system/sw/bin", "HOME=/root", "TERM=xterm-256color"}
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: req.Rows, Cols: req.Cols})
	if err != nil {
		send(agent.Output, []byte("cyac-init: "+err.Error()+"\r\n"))
		exit(127)
		return
	}
	defer tty.Close()
	// Input ends when the host hangs up; closing the pty then hangs up the
	// command, as a dropped ssh session would.
	go func() {
		io.Copy(tty, r)
		tty.Close()
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := tty.Read(buf) // EIO once the command and its children let go
		if n > 0 {
			send(agent.Output, buf[:n])
		}
		if err != nil {
			break
		}
	}
	cmd.Wait()
	status := cmd.ProcessState.ExitCode()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		status = 128 + int(ws.Signal())
	}
	exit(status)
}
