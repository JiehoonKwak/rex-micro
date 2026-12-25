package daemon

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/JiehoonKwak/rex-micro/internal/agents"
	"github.com/JiehoonKwak/rex-micro/internal/config"
	"github.com/JiehoonKwak/rex-micro/internal/engine"
	"github.com/JiehoonKwak/rex-micro/internal/rex"
)

// streamRex streams like the real rex CLI: the first watch fails at once
// (Rex down), every later one stays connected until its context ends.
type streamRex struct {
	fakeRex
	mu      sync.Mutex
	starts  int
	running int
}

func (s *streamRex) Stream(ctx context.Context, _ []byte, line func([]byte), _ ...string) error {
	s.mu.Lock()
	s.starts++
	first := s.starts == 1
	if !first {
		s.running++
	}
	s.mu.Unlock()
	if first {
		return errors.New("rex is not running")
	}
	line([]byte(snapshotJSON))
	<-ctx.Done()
	s.mu.Lock()
	s.running--
	s.mu.Unlock()
	return ctx.Err()
}

func (s *streamRex) state() (starts, running int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starts, s.running
}

func TestRexWatcherRestartsOnReloadAndStopsWithTheDaemon(t *testing.T) {
	rx := &streamRex{}
	_, cfgPath, stop := startDaemon(t, "[rex]\npoll = \"1h\"\n", rx)
	eventually(t, "first watch fails", func() bool { n, _ := rx.state(); return n == 1 })
	// Waiting an hour to retry; a changed [rex] section must not wait.
	if err := os.WriteFile(cfgPath, []byte("[rex]\npoll = \"1h\"\napp = \"M3\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	_ = Call("reload", &out)
	eventually(t, "watch restarted by reload", func() bool { n, r := rx.state(); return n == 2 && r == 1 })
	stop()
	if _, r := rx.state(); r != 0 {
		t.Fatal("the rex watcher outlived the daemon")
	}
}

// When this Mac's Rex stops answering (it quit or crashed), the Agent Keys
// show no agents and stand for no panes, as a host that stops answering
// does. When it answers again, each agent is back on the key it had, a
// config saved meanwhile included.
func TestAgentKeysEmptyWhileRexIsGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[[layer]]\nname = \"base\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{logger: log.New(testWriter{t}, "", 0), cfgPath: path, cfg: cfg, rex: &rex.Client{Runner: &fakeRex{}}, asked: true}
	d.eng = engine.New(cfg, nil, nil, nil)
	a := rex.Pane{Block: "A", App: "claude-code", State: "blocked", SessionIndex: 2}
	b := rex.Pane{Block: "B", App: "codex", State: "working", SessionIndex: 1}
	d.onSnapshot(snapshot{panes: []rex.Pane{a}})
	both := []rex.Pane{b, a} // B came later, in an earlier session
	d.onSnapshot(snapshot{panes: both})
	d.onSnapshot(snapshot{err: errors.New("rex stopped watching")})
	for i := range agents.Keys {
		if s := d.eng.AgentSlot(i); s.Pane != nil || s.State != "empty" {
			t.Fatalf("Rex is gone but Agent Key %d shows %+v", i+1, s)
		}
	}
	if err := d.reload(d.logger); err != nil {
		t.Fatal(err)
	}
	if s := d.eng.AgentSlot(0); s.Pane != nil {
		t.Fatalf("a reload while Rex is gone gave Agent Key 1 %+v", s)
	}
	d.onSnapshot(snapshot{panes: both})
	if p0, p1 := d.eng.AgentSlot(0).Pane, d.eng.AgentSlot(1).Pane; p0 == nil || p0.Block != "A" || p1 == nil || p1.Block != "B" {
		t.Fatalf("after Rex returned the keys hold %v and %v, want A then B", p0, p1)
	}
}

// Regression test for Rex disconnect during an unresponsive M1 worker request:
// onSnapshot must not stall the daemon main loop waiting for the 5s timeout.
func TestOnSnapshotDisconnectDoesNotBlockOnHungM1Request(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	fake := filepath.Join(dir, "rex")
	script := "#!/bin/sh\nwhile IFS= read -r line; do\n  touch " + started + "\n  sleep 5\ndone\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[[layer]]\nname = \"base\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	rc := &rex.Client{Runner: rex.ExecRunner{CLI: &rex.CLI{Fixed: fake}}, Timeout: 5 * time.Second}
	defer rc.Close()
	d := &daemon{logger: log.New(testWriter{t}, "", 0), cfgPath: cfgPath, cfg: cfg, rex: rc, asked: true}
	d.eng = engine.New(cfg, nil, nil, nil)

	callErr := make(chan error, 1)
	go func() {
		callErr <- d.rex.Zoom(rex.Pane{Host: "M1", Session: "rs1", Block: "rb1"}, true)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker never received hung M1 request")
		}
		time.Sleep(10 * time.Millisecond)
	}

	t0 := time.Now()
	d.onSnapshot(snapshot{err: errors.New("rex stopped watching")})
	if elapsed := time.Since(t0); elapsed > 500*time.Millisecond {
		t.Fatalf("onSnapshot blocked for %v on hung M1 worker request (want <500ms)", elapsed)
	}
	select {
	case err := <-callErr:
		if err == nil {
			t.Fatal("hung M1 call succeeded unexpectedly after disconnect")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("hung M1 call did not unwind promptly after disconnect")
	}
}
