// Package sut starts the system under test as a local process, captures its
// output, waits until it is ready and stops it with its whole process tree.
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

// Spec says how to start the process.
type Spec struct {
	Command []string
	Dir     string
	Env     []string // the whole environment of the process, see Environ
	LogPath string
}

// Process is a running system under test.
type Process struct {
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
func FreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// Environ returns the environment a SUT starts with: the entries of environ
// whose names match one of the inherit patterns (all of them when inherit is
// nil), then the set entries, which replace inherited ones of the same name.
func Environ(environ, inherit, set []string) []string {
	setNames := map[string]bool{}
	for _, kv := range set {
		name, _, _ := strings.Cut(kv, "=")
		setNames[name] = true
	}
	out := []string{}
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if !setNames[name] && inherited(name, inherit) {
			out = append(out, kv)
		}
	}
	return append(out, set...)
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
	logFile, err := os.Create(spec.LogPath)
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
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		r.Close()
		w.Close()
		logFile.Close()
		return nil, err
	}
	w.Close()

	p := &Process{cmd: cmd, logFile: logFile, done: make(chan struct{}), outDone: make(chan struct{})}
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

func (p *Process) read(r io.ReadCloser) {
	defer close(p.outDone)
	defer r.Close()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		p.mu.Lock()
		p.lines = append(p.lines, line)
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

// WaitReady polls url until it answers with status, the process exits, or
// the timeout passes.
func (p *Process) WaitReady(ctx context.Context, url string, status int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: time.Second}
	last := "no attempt made"
	for {
		if exited, code := p.Exited(); exited {
			// Let the last output lines arrive before reporting.
			select {
			case <-p.outDone:
			case <-time.After(500 * time.Millisecond):
			}
			return fmt.Errorf("the SUT exited with code %d before it was ready", code)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		res, err := client.Do(req)
		if err == nil {
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
			if res.StatusCode == status {
				return nil
			}
			last = fmt.Sprintf("GET %s answered %d, waiting for %d", url, res.StatusCode, status)
		} else {
			last = "GET " + url + ": " + rootCause(err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the SUT was not ready after %s (last check: %s)", timeout, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Stop asks the process group to terminate, then kills it after grace.
func (p *Process) Stop(grace time.Duration) {
	if exited, _ := p.Exited(); !exited {
		signalGroup(p.cmd, false)
		select {
		case <-p.done:
		case <-time.After(grace):
			signalGroup(p.cmd, true)
			<-p.done
		}
	}
	// Children that kept the output open are part of the group and are gone now.
	select {
	case <-p.outDone:
	case <-time.After(2 * time.Second):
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
