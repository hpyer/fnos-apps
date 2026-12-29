package clash

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// CoreExitInfo describes why a managed mihomo process exited.
type CoreExitInfo struct {
	Expected bool
	Code     int
	Signal   string
	Err      error
}

// CoreProcess manages one mihomo child process with line-buffered stdout/stderr streaming.
type CoreProcess struct {
	Binary string
	Args   []string
	Cwd    string
	Env    map[string]string
	OnLine func(line, level string)
	OnExit func(info CoreExitInfo)

	mu       sync.Mutex
	cmd      *exec.Cmd
	pid      int
	started  int64
	stopping bool
	settled  bool
	done     chan struct{}
}

// NewCoreProcess creates a stopped CoreProcess ready to Start.
func NewCoreProcess(binary string, args []string, cwd string, env map[string]string, onLine func(line, level string), onExit func(info CoreExitInfo)) *CoreProcess {
	return &CoreProcess{
		Binary:  binary,
		Args:    args,
		Cwd:     cwd,
		Env:     env,
		OnLine:  onLine,
		OnExit:  onExit,
		settled: true,
	}
}

// Running reports whether the process has started and not yet exited.
func (p *CoreProcess) Running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cmd != nil && !p.settled
}

// PID returns the active child PID, or 0 if not running.
func (p *CoreProcess) PID() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.settled {
		return 0
	}
	return p.pid
}

// Start launches the child process using an argument slice (no shell).
func (p *CoreProcess) Start() error {
	p.mu.Lock()
	if p.cmd != nil && !p.settled {
		p.mu.Unlock()
		return errors.New("Core 已在运行")
	}
	cmd := exec.Command(p.Binary, p.Args...)
	cmd.Dir = p.Cwd
	env := os.Environ()
	for k, v := range p.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		p.mu.Unlock()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		p.mu.Unlock()
		return err
	}
	if err := cmd.Start(); err != nil {
		p.mu.Unlock()
		return err
	}
	p.cmd = cmd
	p.pid = cmd.Process.Pid
	p.started = time.Now().UnixMilli()
	p.stopping = false
	p.settled = false
	done := make(chan struct{})
	p.done = done
	p.mu.Unlock()

	var wg sync.WaitGroup
	consume := func(r io.Reader, level string) {
		defer wg.Done()
		reader := bufio.NewReaderSize(r, 16384)
		for {
			line, readErr := reader.ReadString('\n')
			if line != "" {
				trimmed := strings.TrimRight(line, "\r\n")
				if strings.TrimSpace(trimmed) != "" && p.OnLine != nil {
					p.OnLine(trimmed, level)
				}
			}
			if readErr != nil {
				return
			}
		}
	}
	wg.Add(2)
	go consume(stdout, "info")
	go consume(stderr, "error")

	go func() {
		wg.Wait()
		waitErr := cmd.Wait()
		code := 0
		sigName := ""
		if waitErr != nil {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				code = exitErr.ExitCode()
				if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
					sigName = status.Signal().String()
				}
			}
		}
		p.mu.Lock()
		expected := p.stopping
		p.settled = true
		onExit := p.OnExit
		p.mu.Unlock()
		close(done)
		if onExit != nil {
			onExit(CoreExitInfo{Expected: expected, Code: code, Signal: sigName, Err: waitErr})
		}
	}()
	return nil
}

// Stop sends SIGTERM and falls back to SIGKILL after timeout.
func (p *CoreProcess) Stop(timeout time.Duration) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	p.mu.Lock()
	if p.cmd == nil || p.settled {
		p.mu.Unlock()
		return
	}
	p.stopping = true
	pid := p.pid
	done := p.done
	p.mu.Unlock()

	_ = syscall.Kill(pid, syscall.SIGTERM)
	select {
	case <-done:
		return
	case <-time.After(timeout):
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}
