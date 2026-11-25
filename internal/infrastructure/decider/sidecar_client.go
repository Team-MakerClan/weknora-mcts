package decider

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// tailLines is how much sidecar output is kept for error reporting.
	tailLines = 50
	// maxTailLineBytes bounds a single captured line.
	maxTailLineBytes = 8 << 10
)

// spawnFunc builds the sidecar command. It is a field on sidecarProcess so a
// test can substitute the binary without starting a real model.
type spawnFunc func(name string, args ...string) *exec.Cmd

// tailBuffer is an io.Writer that keeps the last N lines of sidecar output.
type tailBuffer struct {
	mu      sync.Mutex
	lines   []string
	max     int
	partial strings.Builder
}

func newTailBuffer(max int) *tailBuffer {
	if max <= 0 {
		max = tailLines
	}
	return &tailBuffer{max: max}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	text := t.partial.String() + string(p)
	t.partial.Reset()
	for {
		idx := strings.IndexByte(text, '\n')
		if idx < 0 {
			break
		}
		t.appendLine(strings.TrimRight(text[:idx], "\r"))
		text = text[idx+1:]
	}
	if len(text) > maxTailLineBytes {
		text = text[len(text)-maxTailLineBytes:]
	}
	t.partial.WriteString(text)
	return len(p), nil
}

func (t *tailBuffer) appendLine(line string) {
	if len(line) > maxTailLineBytes {
		line = line[:maxTailLineBytes]
	}
	t.lines = append(t.lines, line)
	if len(t.lines) > t.max {
		t.lines = t.lines[len(t.lines)-t.max:]
	}
}

func (t *tailBuffer) snapshot() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, len(t.lines))
	copy(out, t.lines)
	return out
}

// sidecarProcess owns the child process lifecycle. It never interprets the
// model protocol; readiness is decided by the Manager.
type sidecarProcess struct {
	bin   string
	args  []string
	spawn spawnFunc
	out   *tailBuffer

	mu       sync.Mutex
	cmd      *exec.Cmd
	done     chan struct{}
	exitErr  error
	stopping bool
}

func newSidecarProcess(bin string, args []string, spawn spawnFunc) *sidecarProcess {
	if spawn == nil {
		spawn = exec.Command
	}
	return &sidecarProcess{
		bin:   bin,
		args:  append([]string(nil), args...),
		spawn: spawn,
		out:   newTailBuffer(tailLines),
	}
}

// start spawns the sidecar. Calling it twice without an exit is a no-op.
func (p *sidecarProcess) start() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil {
		select {
		case <-p.done:
		default:
			return nil
		}
	}
	cmd := p.spawn(p.bin, p.args...)
	cmd.Stdout = p.out
	cmd.Stderr = p.out
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	p.cmd = cmd
	p.done = done
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.exitErr = err
		p.mu.Unlock()
		close(done)
	}()
	return nil
}

// running reports whether the child is still alive.
func (p *sidecarProcess) running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd == nil || p.done == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// wait exposes the exit signal for the supervisor goroutine.
func (p *sidecarProcess) wait() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}

func (p *sidecarProcess) exitError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exitErr
}

// wasStopped reports whether Close initiated the exit.
func (p *sidecarProcess) wasStopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopping
}

// stop sends SIGTERM and waits up to the context deadline before killing.
func (p *sidecarProcess) stop(ctx context.Context) error {
	p.mu.Lock()
	cmd, done := p.cmd, p.done
	p.stopping = true
	p.mu.Unlock()
	if cmd == nil || cmd.Process == nil || done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	default:
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
		return ctx.Err()
	}
}

func (p *sidecarProcess) outputTail() []string {
	return p.out.snapshot()
}
