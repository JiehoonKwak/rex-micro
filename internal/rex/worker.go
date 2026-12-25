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

// worker owns one long-lived `rex --autostart=false do -e <workerScript>`
// process so key presses avoid spawning a fresh rex binary and reconnecting
// to this Mac's or another host's server on every action.
type worker struct {
	exec ExecRunner

	mu    sync.Mutex
	path  string
	cmd   *exec.Cmd
	in    io.WriteCloser
	lines <-chan workerRead
	done  chan struct{}
	errb  *tail
}

func (w *worker) call(ctx context.Context, req workerReq, idempotent bool) (json.RawMessage, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')

	w.mu.Lock()
	defer w.mu.Unlock()

	maxTries := 1
	if idempotent {
		maxTries = 2
	}
	var lastErr error
	for try := 0; try < maxTries; try++ {
		if err := w.ensureLocked(); err != nil {
			return nil, err
		}
		if _, err := w.in.Write(payload); err != nil {
			// The worker exited before accepting the write (e.g. Rex restarted).
			// Recycle it and retry once, even for non-idempotent ops, because the
			// request never reached Rex.
			w.stopLocked()
			lastErr = err
			if try == 0 {
				maxTries = 2
				continue
			}
			return nil, fmt.Errorf("rex worker write: %w", lastErr)
		}
		select {
		case r, ok := <-w.lines:
			if !ok || r.err != nil {
				msg := w.stderrMsgLocked()
				w.stopLocked()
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
				w.stopLocked()
				return nil, fmt.Errorf("rex worker parse: %w", err)
			}
			if !resp.OK {
				return nil, errors.New(resp.Err)
			}
			return resp.Result, nil
		case <-ctx.Done():
			w.killLocked()
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

func (w *worker) ensureLocked() error {
	path := w.exec.path()
	if w.cmd != nil && w.path == path {
		return nil
	}
	if w.cmd != nil {
		w.stopLocked()
	}
	cmd := Command(context.Background(), path, "do", "-e", workerScript())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = in.Close()
		return err
	}
	errb := &tail{}
	cmd.Stderr = errb
	if err := cmd.Start(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			w.exec.CLI.Forget()
		}
		return err
	}
	lines := make(chan workerRead, 1)
	done := make(chan struct{})
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64*1024), 4<<20)
		for sc.Scan() {
			b := append([]byte(nil), sc.Bytes()...)
			lines <- workerRead{line: b}
		}
		if err := sc.Err(); err != nil {
			lines <- workerRead{err: err}
		}
		_, _ = io.Copy(io.Discard, out)
		_ = cmd.Wait()
		close(done)
	}()
	w.path, w.cmd, w.in, w.lines, w.done, w.errb = path, cmd, in, lines, done, errb
	return nil
}

func (w *worker) stderrMsgLocked() string {
	if w.errb == nil {
		return ""
	}
	return strings.TrimSpace(w.errb.String())
}

// Close ends the worker process and waits for it to exit.
func (w *worker) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopLocked()
}

func (w *worker) stopLocked() {
	cmd, in, done := w.cmd, w.in, w.done
	w.cmd, w.in, w.lines, w.done, w.errb, w.path = nil, nil, nil, nil, nil, ""
	if cmd == nil {
		return
	}
	_ = in.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		<-done
	}
}

func (w *worker) killLocked() {
	cmd, in, done := w.cmd, w.in, w.done
	w.cmd, w.in, w.lines, w.done, w.errb, w.path = nil, nil, nil, nil, nil, ""
	if cmd == nil {
		return
	}
	_ = in.Close()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	<-done
}
