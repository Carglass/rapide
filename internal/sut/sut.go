// Package sut supervises managed participant processes (the SUT, stateful
// mocks, databases, actors): starts each in its own process group, captures
// output, waits until ready (HTTP, TCP, command, or none), and tears down the
// entire process tree on stop.
package sut

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"strings"
	"sync"
	"time"
)

// Spec says how to start a managed process.
type Spec struct {
	Name    string // participant name, e.g. "sut"
	Command []string
	Dir     string
	Env     []string // the whole environment of the process, see Environ
	LogPath string
}

// Process is a running managed participant.
type Process struct {
	name    string
	cmd     *exec.Cmd
	logFile *os.File

	mu     sync.Mutex
	lines  []string // every output line
	onLine func(string)

	done     chan struct{} // closed when the process exits
	exitCode int
	waitErr  error
	outDone  chan struct{} // closed when all output is read
}

// FreePort asks the OS for a free TCP port on the loopback interface.
func FreePort(ctx context.Context) (int, error) {
	l, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		return 0, fmt.Errorf("listener has a non-TCP address %s", l.Addr())
	}
	return addr.Port, nil
}

// Environ returns the environment a process starts with: the entries of environ
// whose names match one of the inherit patterns (all of them when inherit is
// nil), then the set entries (deduplicated so later entries win), which replace
// inherited ones of the same name.
func Environ(environ, inherit, set []string) []string {
	dedupSet := make([]string, 0, len(set))
	setIndex := map[string]int{}
	for _, kv := range set {
		name, _, _ := strings.Cut(kv, "=")
		if idx, ok := setIndex[name]; ok {
			dedupSet[idx] = kv
		} else {
			setIndex[name] = len(dedupSet)
			dedupSet = append(dedupSet, kv)
		}
	}
	out := []string{}
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if _, overridden := setIndex[name]; !overridden && inherited(name, inherit) {
			out = append(out, kv)
		}
	}
	return append(out, dedupSet...)
}

func inherited(name string, patterns []string) bool {
	if patterns == nil {
		return true
	}
	for _, p := range patterns {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

// Start launches the process in its own process group.
func Start(spec Spec) (*Process, error) {
	if len(spec.Command) == 0 {
		return nil, errors.New("no command")
	}
	name := spec.Name
	if name == "" {
		name = "sut"
	}
	logFile, err := os.OpenFile(spec.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		logFile.Close()
		return nil, err
	}
	cmd := exec.Command(spec.Command[0], spec.Command[1:]...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	if cmd.Env == nil {
		cmd.Env = []string{} // nil would pass rapide's whole environment
	}
	cmd.Stdin = nil
	cmd.Stdout = w
	cmd.Stderr = w
	SetProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		r.Close()
		w.Close()
		logFile.Close()
		return nil, err
	}
	w.Close()

	p := &Process{name: name, cmd: cmd, logFile: logFile, done: make(chan struct{}), outDone: make(chan struct{})}
	go p.read(r)
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.waitErr = err
		p.exitCode = cmd.ProcessState.ExitCode()
		p.mu.Unlock()
		close(p.done)
	}()
	return p, nil
}

func (p *Process) label() string {
	if p.name == "" || p.name == "sut" {
		return "the SUT"
	}
	return fmt.Sprintf("participant %q", p.name)
}

func (p *Process) read(r io.ReadCloser) {
	defer close(p.outDone)
	defer r.Close()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		p.mu.Lock()
		p.lines = append(p.lines, line)
		if len(p.lines) > 2000 {
			p.lines = p.lines[len(p.lines)-2000:]
		}
		hook := p.onLine
		fmt.Fprintln(p.logFile, line)
		p.mu.Unlock()
		if hook != nil {
			hook(line)
		}
	}
}

// OnLine sets a function called with each output line from now on.
func (p *Process) OnLine(fn func(string)) {
	p.mu.Lock()
	p.onLine = fn
	p.mu.Unlock()
}

// Tail returns the last n output lines.
func (p *Process) Tail(n int) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.lines) <= n {
		return append([]string(nil), p.lines...)
	}
	return append([]string(nil), p.lines[len(p.lines)-n:]...)
}

// Exited reports whether the process has stopped, and its exit code.
func (p *Process) Exited() (bool, int) {
	select {
	case <-p.done:
		p.mu.Lock()
		defer p.mu.Unlock()
		return true, p.exitCode
	default:
		return false, 0
	}
}

// WaitReady polls an HTTP URL until it answers with status, the process exits,
// or the timeout passes.
func (p *Process) WaitReady(ctx context.Context, url string, status int, timeout time.Duration) error {
	client := &http.Client{Timeout: time.Second}
	return p.waitLoop(ctx, timeout, func(ctx context.Context) (bool, string) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return false, "GET " + url + ": " + err.Error()
		}
		res, err := client.Do(req)
		if err != nil {
			return false, "GET " + url + ": " + rootCause(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode == status {
			return true, ""
		}
		return false, fmt.Sprintf("GET %s answered %d, waiting for %d", url, res.StatusCode, status)
	})
}

// WaitReadyTCP polls a TCP address until a connection succeeds.
func (p *Process) WaitReadyTCP(ctx context.Context, addr string, timeout time.Duration) error {
	d := &net.Dialer{Timeout: 500 * time.Millisecond}
	return p.waitLoop(ctx, timeout, func(ctx context.Context) (bool, string) {
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return false, "TCP " + addr + ": " + rootCause(err)
		}
		conn.Close()
		return true, ""
	})
}

// WaitReadyCommand polls a probe command until it exits with code 0.
func (p *Process) WaitReadyCommand(ctx context.Context, command []string, dir string, env []string, timeout time.Duration) error {
	return p.waitLoop(ctx, timeout, func(ctx context.Context) (bool, string) {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		r, w, err := os.Pipe()
		if err != nil {
			return false, err.Error()
		}
		c := exec.Command(command[0], command[1:]...)
		c.Dir = dir
		c.Env = env
		c.Stdout = w
		c.Stderr = w
		SetProcessGroup(c)
		if err := c.Start(); err != nil {
			r.Close()
			w.Close()
			return false, fmt.Sprintf("%s: %v", strings.Join(command, " "), err)
		}
		w.Close()
		var outMu sync.Mutex
		var outBuf strings.Builder
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			defer r.Close()
			buf := make([]byte, 4096)
			for {
				n, rerr := r.Read(buf)
				if n > 0 {
					outMu.Lock()
					if outBuf.Len() < 8<<10 {
						rem := (8 << 10) - outBuf.Len()
						if n < rem {
							outBuf.Write(buf[:n])
						} else {
							outBuf.Write(buf[:rem])
						}
					}
					outMu.Unlock()
				}
				if rerr != nil {
					return
				}
			}
		}()
		waitCh := make(chan error, 1)
		go func() { waitCh <- c.Wait() }()

		var waitErr error
		select {
		case waitErr = <-waitCh:
		case <-pctx.Done():
			SignalGroup(c, false)
			select {
			case waitErr = <-waitCh:
			case <-time.After(300 * time.Millisecond):
				SignalGroup(c, true)
				waitErr = <-waitCh
			}
			if waitErr == nil {
				waitErr = pctx.Err()
			}
		}
		// Ensure any grandchildren holding the pipe are gone before waiting for drain.
		SignalGroup(c, true)
		select {
		case <-readDone:
		case <-time.After(500 * time.Millisecond):
		}
		if waitErr == nil {
			return true, ""
		}
		outMu.Lock()
		msg := strings.TrimSpace(outBuf.String())
		outMu.Unlock()
		if msg != "" {
			return false, fmt.Sprintf("%s: %v (%s)", strings.Join(command, " "), waitErr, msg)
		}
		return false, fmt.Sprintf("%s: %v", strings.Join(command, " "), waitErr)
	})
}

func (p *Process) waitLoop(ctx context.Context, timeout time.Duration, check func(context.Context) (bool, string)) error {
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last string
	for {
		if exited, code := p.Exited(); exited {
			select {
			case <-p.outDone:
			case <-time.After(500 * time.Millisecond):
			}
			return fmt.Errorf("%s exited with code %d before it was ready", p.label(), code)
		}
		if ok, reason := check(wctx); ok {
			if wctx.Err() == nil {
				return nil
			}
			last = "probe finished after readiness timeout"
		} else {
			last = reason
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if wctx.Err() != nil {
			return fmt.Errorf("%s was not ready after %s (last check: %s)", p.label(), timeout, last)
		}
		select {
		case <-wctx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%s was not ready after %s (last check: %s)", p.label(), timeout, last)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Stop asks the entire process group to terminate, then kills it after grace.
// Unconditionally sends SIGKILL after the grace wait so descendants that
// ignore SIGTERM or redirected stdio cannot outlive the run.
func (p *Process) Stop(grace time.Duration) {
	SignalGroup(p.cmd, false)
	if exited, _ := p.Exited(); !exited {
		select {
		case <-p.done:
		case <-time.After(grace):
			SignalGroup(p.cmd, true)
			<-p.done
		}
	}
	select {
	case <-p.outDone:
	case <-time.After(min(grace, 500*time.Millisecond)):
	}
	SignalGroup(p.cmd, true)
	select {
	case <-p.outDone:
	case <-time.After(1500 * time.Millisecond):
	}
	p.mu.Lock()
	p.logFile.Close()
	p.mu.Unlock()
}

func rootCause(err error) string {
	msg := err.Error()
	if i := strings.LastIndex(msg, ": "); i >= 0 {
		return msg[i+2:]
	}
	return msg
}
