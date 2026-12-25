package rex

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed worker.lua
var workerLua []byte

// workerScript is shared.lua + worker.lua, passed to `rex do -e` so stdin and
// stdout remain clean JSON-line request/reply streams.
func workerScript() string {
	return string(slices.Concat(sharedLua, []byte("\n"), workerLua))
}

type workerReq struct {
	Op      string            `json:"op"`
	App     string            `json:"app,omitempty"`
	AppID   string            `json:"app_id,omitempty"`
	Host    string            `json:"host,omitempty"`
	Session string            `json:"session,omitempty"`
	Window  string            `json:"window,omitempty"`
	Block   string            `json:"block,omitempty"`
	Zoom    *bool             `json:"zoom,omitempty"`
	Keys    []string          `json:"keys,omitempty"`
	Text    string            `json:"text,omitempty"`
	Submit  bool              `json:"submit,omitempty"`
	Action  string            `json:"action,omitempty"`
	Args    map[string]string `json:"args,omitempty"`
}

type workerResp struct {
	OK     bool            `json:"ok"`
	Err    string          `json:"err,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

type workerRead struct {
	line []byte
	err  error
}

type workerProc struct {
	path    string
	cmd     *exec.Cmd
	in      io.WriteCloser
	lines   <-chan workerRead
	quit    chan struct{}
	done    chan struct{}
	errb    *tail
	aborted atomic.Bool
	once    sync.Once
}

func (p *workerProc) kill() {
	p.once.Do(func() {
		close(p.quit)
		_ = p.in.Close()
		if p.cmd.Process != nil {
			_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		}
	})
	select {
	case <-p.done:
		return
	default:
	}
	// On Darwin, a SIGKILL delivered mid-fork can miss a grandchild that is
	// still joining the process group and inherited stdout/stderr; re-signal
	// the process group until the pipes close and cmd.Wait finishes.
	t := time.NewTicker(25 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-t.C:
			if p.cmd.Process != nil {
				_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
			}
		}
	}
}

func (p *workerProc) stop() {
	p.once.Do(func() {
		close(p.quit)
		_ = p.in.Close()
		select {
		case <-p.done:
			return
		case <-time.After(time.Second):
			if p.cmd.Process != nil {
				_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
			}
		}
	})
	<-p.done
}

func (p *workerProc) stderrMsg() string {
	if p.errb == nil {
		return ""
	}
	return strings.TrimSpace(p.errb.String())
}

// isTransportErr reports whether an error returned by the Lua worker indicates
// a broken or disconnected server transport rather than an application error
// (such as a closed block, missing app, or unsupported action). Rex caches
// remote host handles per process, so recovering from a transport disconnect
// requires recycling the worker process.
func isTransportErr(msg string) bool {
	low := strings.ToLower(msg)
	if strings.Contains(low, "status=4") {
		return false
	}
	if low == "eof" || strings.HasSuffix(low, ": eof") || strings.Contains(low, " eof") {
		return true
	}
	for _, needle := range []string{
		"connection reset",
		"connection refused",
		"broken pipe",
		"unexpected eof",
		"closed network connection",
		"transport",
		"websocket",
		"disconnected",
		"stream closed",
		"not connected",
		"i/o timeout",
		"context deadline exceeded",
		"remote connection",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

var errWorkerClosed = errors.New("rex worker closed")

// worker owns one long-lived `rex --autostart=false do -e <workerScript>`
// process so key presses avoid spawning a fresh rex binary and reconnecting
// to this Mac's or another host's server on every action.
//
// callMu serializes stdin/stdout request-reply exchanges, while procMu guards
// only the active child pointer and generation counter so Close() can kill a
// stuck child immediately without blocking on an in-flight call.
type worker struct {
	exec ExecRunner

	callMu sync.Mutex
	procMu sync.Mutex
	proc   *workerProc
	gen    uint64
}

func (w *worker) call(ctx context.Context, req workerReq, idempotent bool) (json.RawMessage, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')

	w.callMu.Lock()
	defer w.callMu.Unlock()

	maxTries := 1
	if idempotent {
		maxTries = 2
	}
	var lastErr error
	for try := 0; try < maxTries; try++ {
		p, err := w.ensureProc()
		if err != nil {
			return nil, err
		}
		if _, err := p.in.Write(payload); err != nil {
			aborted := p.aborted.Load()
			w.detachProc(p)
			p.stop()
			if aborted {
				return nil, errWorkerClosed
			}
			// The worker exited before accepting the write (e.g. Rex restarted).
			// Recycle it and retry once, even for non-idempotent ops, because the
			// request never reached Rex.
			lastErr = err
			if try == 0 {
				maxTries = 2
				continue
			}
			return nil, fmt.Errorf("rex worker write: %w", lastErr)
		}
		select {
		case r, ok := <-p.lines:
			if !ok || r.err != nil {
				aborted := p.aborted.Load()
				w.detachProc(p)
				p.stop()
				if aborted {
					return nil, errWorkerClosed
				}
				msg := p.stderrMsg()
				if msg != "" {
					lastErr = fmt.Errorf("rex worker: %s", msg)
				} else if r.err != nil {
					lastErr = fmt.Errorf("rex worker: %w", r.err)
				} else {
					lastErr = errors.New("rex worker exited unexpectedly")
				}
				continue
			}
			var resp workerResp
			if err := json.Unmarshal(r.line, &resp); err != nil {
				w.detachProc(p)
				p.stop()
				return nil, fmt.Errorf("rex worker parse: %w", err)
			}
			if !resp.OK {
				if isTransportErr(resp.Err) {
					w.detachProc(p)
					p.stop()
					lastErr = errors.New(resp.Err)
					if idempotent && try == 0 {
						continue
					}
					return nil, lastErr
				}
				return nil, errors.New(resp.Err)
			}
			return resp.Result, nil
		case <-ctx.Done():
			w.detachProc(p)
			p.kill()
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

func (w *worker) detachProc(p *workerProc) {
	w.procMu.Lock()
	if w.proc == p {
		w.proc = nil
	}
	w.procMu.Unlock()
}

func (w *worker) ensureProc() (*workerProc, error) {
	path := w.exec.path()
	w.procMu.Lock()
	cur, gen := w.proc, w.gen
	if cur != nil && cur.path == path {
		w.procMu.Unlock()
		return cur, nil
	}
	if cur != nil {
		w.proc = nil
	}
	w.procMu.Unlock()
	if cur != nil {
		cur.stop()
	}

	cmd := Command(context.Background(), path, "do", "-e", workerScript())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = in.Close()
		return nil, err
	}
	errb := &tail{}
	cmd.Stderr = errb
	if err := cmd.Start(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			w.exec.CLI.Forget()
		}
		return nil, err
	}
	lines := make(chan workerRead, 1)
	quit := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64*1024), 4<<20)
		for sc.Scan() {
			b := append([]byte(nil), sc.Bytes()...)
			select {
			case lines <- workerRead{line: b}:
			case <-quit:
				goto finish
			}
		}
		if err := sc.Err(); err != nil {
			select {
			case lines <- workerRead{err: err}:
			case <-quit:
			}
		}
	finish:
		_, _ = io.Copy(io.Discard, out)
		_ = cmd.Wait()
		close(done)
	}()
	p := &workerProc{path: path, cmd: cmd, in: in, lines: lines, quit: quit, done: done, errb: errb}
	w.procMu.Lock()
	if w.gen != gen {
		w.procMu.Unlock()
		p.aborted.Store(true)
		p.kill()
		return nil, errWorkerClosed
	}
	w.proc = p
	w.procMu.Unlock()
	return p, nil
}

// Close ends the worker process immediately without waiting on an in-flight
// request's timeout, and waits for the killed process to exit.
func (w *worker) Close() {
	w.procMu.Lock()
	w.gen++
	p := w.proc
	w.proc = nil
	w.procMu.Unlock()
	if p == nil {
		return
	}
	p.aborted.Store(true)
	p.kill()
}
