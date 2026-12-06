package rex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type stub struct{ out string }

func (s stub) Run(context.Context, []byte, ...string) ([]byte, error) { return []byte(s.out), nil }

func TestSnapshotParses(t *testing.T) {
	c := &Client{Runner: stub{`[{"session":"s1","session_index":1,"block":"b1","app":"claude-code","state":"blocked","since":"2026-11-05T20:00:00+09:00"},{"session":"s2","block":"b2"}]`}}
	panes, err := c.Snapshot()
	if err != nil || len(panes) != 2 || !panes[0].Agent() || panes[1].Agent() {
		t.Fatalf("panes=%+v err=%v", panes, err)
	}
	empty := &Client{Runner: stub{"{}\n"}}
	if p, err := empty.Snapshot(); err != nil || len(p) != 0 {
		t.Fatalf("empty: %v %v", p, err)
	}
}

func TestExecRunnerNeverStartsAServer(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "rex")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := ExecRunner{CLI: &CLI{Fixed: fake}}.Run(context.Background(), nil, "session", "list")
	if err != nil || strings.TrimSpace(string(out)) != "--autostart=false session list" {
		t.Fatalf("%q %v", out, err)
	}
}

// Run in a Rex terminal (`rex-micro run`, `rex-micro edit`), rex-micro's rex
// must not inherit that pane's scope: with it, rex finds no block in any
// other session.
func TestExecRunnerDropsThePaneScope(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "rex")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho \"block=$REX_BLOCK session=$REX_SESSION server=$REX_SERVER\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_BLOCK", "block:the-pane-rex-micro-ran-in")
	t.Setenv("REX_SESSION", "session:from-a-pre-preview.23-terminal")
	t.Setenv("REX_SERVER", "unix:///kept")
	out, err := ExecRunner{CLI: &CLI{Fixed: fake}}.Run(context.Background(), nil, "zoom", "block:elsewhere", "--on")
	if err != nil || strings.TrimSpace(string(out)) != "block= session= server=unix:///kept" {
		t.Fatalf("%q %v", out, err)
	}
}

type streamer struct {
	stub
	args  []string
	stdin string
	lines []string
}

func (s *streamer) Stream(_ context.Context, stdin []byte, line func([]byte), args ...string) error {
	s.args, s.stdin = args, string(stdin)
	for _, l := range s.lines {
		line([]byte(l))
	}
	return nil
}

func TestWatchStreamsSnapshotsFromOneProcess(t *testing.T) {
	s := &streamer{lines: []string{
		"listening: 15 handlers, every session; Ctrl-C to stop",
		`[{"session":"s1","block":"b1","app":"codex","state":"working"}]`,
		"{}",
	}}
	c := &Client{Runner: s}
	var got [][]Pane
	err := c.Watch(context.Background(), 10*time.Second, nil, func(p []Pane) { got = append(got, p) })
	if err == nil {
		t.Fatal("Watch returned no error when rex stopped")
	}
	if strings.Join(s.args, " ") != "do - --all" || !strings.Contains(s.stdin, "local watch = 10\n") {
		t.Fatalf("args %v stdin head %q", s.args, s.stdin[:60])
	}
	if len(got) != 2 || len(got[0]) != 1 || got[0][0].App != "codex" || len(got[1]) != 0 {
		t.Fatalf("snapshots %+v", got)
	}
}

// hosts fakes this Mac's server and three hosts: M1 drops its first
// connection and answers the second, DOWN never answers, and NEW only
// appears in `rex hosts` from the third listing on; the first listing fails.
// The local watcher stops once release is closed.
type hosts struct {
	mu       sync.Mutex
	calls    []string
	runStdin map[string]string // last stdin per Run call
	stdin    map[string]string // first script per stream target
	listings int
	m1, down int // stream attempts
	release  chan struct{}
}

func (h *hosts) Run(_ context.Context, stdin []byte, args ...string) ([]byte, error) {
	call := strings.Join(args, " ")
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, call)
	if h.runStdin == nil {
		h.runStdin = map[string]string{}
	}
	if stdin != nil {
		h.runStdin[call] = string(stdin)
	}
	switch call {
	case "hosts --json":
		h.listings++
		switch {
		case h.listings == 1:
			return nil, errors.New("hosts unavailable")
		case h.listings == 2:
			return []byte(`{"hosts":[{"host":{"label":"M1"}},{"host":{"label":"DOWN"}}]}`), nil
		}
		return []byte(`{"hosts":[{"host":{"label":"M1"}},{"host":{"label":"DOWN"}},{"host":{"label":"NEW"}}]}`), nil
	case "client ls --json":
		return []byte(`{"clients":[{"client_id":"app","info":{"kind":"app","label":"M3"},"principal":{"transport":"unix"}}]}`), nil
	}
	return nil, nil
}

func (h *hosts) Stream(ctx context.Context, stdin []byte, line func([]byte), args ...string) error {
	target := strings.Join(args, " ")
	h.mu.Lock()
	if h.stdin == nil {
		h.stdin = map[string]string{}
	}
	if _, ok := h.stdin[target]; !ok {
		h.stdin[target] = string(stdin)
	}
	h.mu.Unlock()
	switch target {
	case "do - --all":
		line([]byte(`[{"session":"s1","session_index":1,"window":"w1","block":"b1","app":"codex","state":"working","focused":true,"shown_at":"2026-11-09T10:00:00Z"}]`))
		select {
		case <-h.release:
			return errors.New("local rex quit")
		case <-ctx.Done():
			return nil
		}
	case "-S M1 do - --all":
		h.mu.Lock()
		h.m1++
		first := h.m1 == 1
		h.mu.Unlock()
		line([]byte(`[{"session":"rs1","session_index":1,"window":"rw1","block":"r1","app":"claude-code","state":"blocked","focused":true,"shown_at":"2026-11-09T11:00:00Z"}]`))
		if first {
			return errors.New("connection reset")
		}
		<-ctx.Done()
		return nil
	case "-S DOWN do - --all":
		h.mu.Lock()
		h.down++
		h.mu.Unlock()
		return errors.New("host unreachable")
	case "-S NEW do - --all":
		line([]byte(`[{"session":"ns1","session_index":1,"window":"nw1","block":"n1","app":"codex","state":"done"}]`))
		<-ctx.Done()
		return nil
	}
	return fmt.Errorf("unexpected stream %v", args)
}

func (h *hosts) has(want string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Contains(h.calls, want)
}

// Agents on every Rex host reach the keys, as in the Rex sidebar: hosts are
// rediscovered, retried, and their panes routed to the right server.
func TestWatchFollowsEveryHost(t *testing.T) {
	h := &hosts{release: make(chan struct{})}
	c := &Client{Runner: h}
	var merged []Pane
	var once sync.Once
	// Fails rather than hangs if a host is never rediscovered or retried.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := c.Watch(ctx, 20*time.Millisecond, nil, func(p []Pane) {
		h.mu.Lock()
		retried := h.m1 >= 2 && h.down >= 2
		h.mu.Unlock()
		if len(p) == 3 && retried {
			merged = p
			once.Do(func() { close(h.release) })
		}
	})
	if err == nil || !strings.Contains(err.Error(), "local rex quit") {
		t.Fatalf("Watch error = %v, want the local watcher's", err)
	}
	if len(merged) != 3 {
		t.Fatalf("never saw this Mac, M1 after its reconnect and NEW together")
	}
	local, m1, nw := merged[0], merged[1], merged[2]
	if local.Host != "" || local.SessionIndex != 1 {
		t.Fatalf("local pane = %+v", local)
	}
	// Sessions number on after this Mac's; a host added later is followed.
	if m1.Host != "M1" || m1.SessionIndex != 2 || nw.Host != "NEW" || nw.SessionIndex != 3 {
		t.Fatalf("host panes = %+v %+v", m1, nw)
	}
	// On a host, only this Mac's app (joined there as "M3") marks what it shows,
	// so Current can be a pane on another host.
	if !strings.Contains(h.stdin["-S M1 do - --all"], `local app_pref = "M3"`) || m1.ShownAt.IsZero() {
		t.Fatalf("M1 script head %q, ShownAt %v", h.stdin["-S M1 do - --all"][:40], m1.ShownAt)
	}
	if cur := Current(merged); cur == nil || cur.Block != "r1" {
		t.Fatalf("Current = %+v, want the M1 pane the app sized last", cur)
	}

	// A pane is shown by one local rex process, which reaches the pane's
	// host itself (show.lua).
	if err := c.Show(m1); err != nil || !h.has(`do - --args {"app":"","block":"r1","host":"M1","session":"rs1","window":"rw1"}`) {
		t.Fatalf("show m1: %v, calls = %v", err, h.calls)
	}
	if err := c.Show(local); err != nil || !h.has(`do - --args {"app":"","block":"b1","host":"","session":"s1","window":"w1"}`) {
		t.Fatalf("show local: %v, calls = %v", err, h.calls)
	}
	_ = c.SendKeys(m1, "y")
	_ = c.SendText(m1, "go", false)
	_ = c.SendText(m1, "-dash\nline2", true)
	_ = c.SendText(local, "continue", true)
	_ = c.Zoom(m1, true)
	_ = c.SendKeys(local, "y")
	for _, want := range []string{"-S M1 send-key -b r1 y", "-S M1 send -b r1", "-S M1 send --submit -b r1", "send --submit -b b1", "-S M1 zoom r1 --on", "send-key -b b1 y"} {
		if !h.has(want) {
			t.Fatalf("missing %q in %v", want, h.calls)
		}
	}
	for call, want := range map[string]string{
		"-S M1 send -b r1":          "go",
		"-S M1 send --submit -b r1": "-dash\nline2",
		"send --submit -b b1":       "continue",
	} {
		if got := h.runStdin[call]; got != want {
			t.Fatalf("stdin for %q = %q, want %q", call, got, want)
		}
	}
}

// An action queued for a host's pane goes to that host even when the host
// has stopped answering or left `rex hosts` before it runs, never to this
// Mac: the pane it was chosen from carries the host.
func TestQueuedActionKeepsItsHost(t *testing.T) {
	h := &hosts{}
	c := &Client{Runner: h}
	var shown []Pane
	m := &merger{emit: func(p []Pane) { shown = p }, byHost: map[string][]Pane{}, order: []string{"M1"}}
	m.publish("M1", []Pane{{Block: "r1", App: "codex"}})
	queued := shown[0]
	m.publish("M1", nil) // stopped answering
	m.drop("M1")         // and left `rex hosts`
	_ = c.SendText(queued, "go", false)
	_ = c.SendText(queued, "ship it", true)
	_ = c.SendKeys(queued, "y")
	_ = c.Zoom(queued, true)
	for _, want := range []string{"-S M1 send -b r1", "-S M1 send --submit -b r1", "-S M1 send-key -b r1 y", "-S M1 zoom r1 --on"} {
		if !h.has(want) {
			t.Fatalf("missing %q in %v", want, h.calls)
		}
	}
	if h.runStdin["-S M1 send -b r1"] != "go" || h.runStdin["-S M1 send --submit -b r1"] != "ship it" {
		t.Fatalf("stdin = %v", h.runStdin)
	}
}

// hostsEventRunner drives a local watch stream and one remote host stream on
// demand, proving that hosts_changed wakes followHosts immediately without
// waiting for the fallback poll interval.
type hostsEventRunner struct {
	mu          sync.Mutex
	hostList    []string
	hostCalls   int
	firstListed chan struct{}
	localLines  chan string
	remoteReady chan struct{}
}

func (r *hostsEventRunner) Run(_ context.Context, _ []byte, args ...string) ([]byte, error) {
	switch strings.Join(args, " ") {
	case "hosts --json":
		r.mu.Lock()
		r.hostCalls++
		first := r.hostCalls == 1
		list := append([]string(nil), r.hostList...)
		r.mu.Unlock()
		if first {
			close(r.firstListed)
		}
		var b strings.Builder
		b.WriteString(`{"hosts":[`)
		for i, h := range list {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"host":{"label":%q}}`, h)
		}
		b.WriteString(`]}`)
		return []byte(b.String()), nil
	case "client ls --json":
		return []byte(`{"clients":[{"client_id":"app","info":{"kind":"app","label":"M3"},"principal":{"transport":"unix"}}]}`), nil
	}
	return nil, nil
}

func (r *hostsEventRunner) Stream(ctx context.Context, _ []byte, line func([]byte), args ...string) error {
	switch strings.Join(args, " ") {
	case "do - --all":
		line([]byte(`[{"session":"s1","session_index":1,"window":"w1","block":"b1","app":"codex","state":"working"}]`))
		for {
			select {
			case l, ok := <-r.localLines:
				if !ok {
					return errors.New("done")
				}
				line([]byte(l))
			case <-ctx.Done():
				return nil
			}
		}
	case "-S NEW do - --all":
		// A remote server's own hosts_changed event must be ignored cleanly
		// without failing snapshot parsing or waking local followHosts.
		line([]byte(`{"event":"hosts_changed"}`))
		line([]byte(`[{"session":"ns1","session_index":1,"window":"nw1","block":"n1","app":"claude-code","state":"blocked"}]`))
		close(r.remoteReady)
		<-ctx.Done()
		return nil
	}
	return fmt.Errorf("unexpected stream %v", args)
}

func TestWatchWakesFollowHostsOnHostsChanged(t *testing.T) {
	r := &hostsEventRunner{
		firstListed: make(chan struct{}),
		localLines:  make(chan string, 4),
		remoteReady: make(chan struct{}),
	}
	c := &Client{Runner: r}
	snapshots := make(chan []Pane, 16)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	watchErr := make(chan error, 1)
	go func() {
		// 30s fallback poll: this test times out in 2s unless hosts_changed
		// wakes followHosts directly.
		watchErr <- c.Watch(ctx, 30*time.Second, nil, func(p []Pane) {
			snapshots <- append([]Pane(nil), p...)
		})
	}()

	select {
	case <-r.firstListed:
	case <-ctx.Done():
		t.Fatal("followHosts never ran its initial Hosts() listing")
	}

	// Add NEW to `rex hosts` and emit hosts_changed on the local stream.
	r.mu.Lock()
	r.hostList = []string{"NEW"}
	r.mu.Unlock()
	r.localLines <- `{"event":"hosts_changed"}`

	// Wait until NEW's pane arrives in the merged snapshots.
	for {
		select {
		case p := <-snapshots:
			if len(p) == 2 && p[1].Host == "NEW" && p[1].Block == "n1" {
				goto added
			}
		case <-ctx.Done():
			t.Fatal("NEW host was not discovered after hosts_changed within 2s")
		}
	}
added:
	select {
	case <-r.remoteReady:
	case <-ctx.Done():
		t.Fatal("remote stream never finished emitting")
	}
	r.mu.Lock()
	callsAfterAdd := r.hostCalls
	r.mu.Unlock()
	if callsAfterAdd != 2 {
		t.Fatalf("hostCalls after add = %d, want 2 (remote hosts_changed must not trigger Hosts())", callsAfterAdd)
	}

	// Remove NEW from `rex hosts` and emit hosts_changed again: its panes
	// must disappear immediately without waiting 30s.
	r.mu.Lock()
	r.hostList = nil
	r.mu.Unlock()
	r.localLines <- `{"event":"hosts_changed"}`

	for {
		select {
		case p := <-snapshots:
			if len(p) == 1 && p[0].Block == "b1" {
				goto removed
			}
		case <-ctx.Done():
			t.Fatal("removed host's panes did not disappear after hosts_changed within 2s")
		}
	}
removed:
	cancel()
	if err := <-watchErr; err != nil {
		t.Fatalf("Watch error after cancel = %v", err)
	}
}

// [rex] app picks this Mac's app by label or ID; unset, the newest app on the
// local socket. A remote route starts from that app's label.
func TestLocalAppFollowsTheSetting(t *testing.T) {
	var list []appClient
	if err := json.Unmarshal([]byte(`[
		{"client_id":"mac-old","info":{"kind":"app","label":"M3"},"principal":{"transport":"unix"},"connected_at":"2026-11-25T08:00:00Z"},
		{"client_id":"mac","info":{"kind":"app","label":"M3"},"principal":{"transport":"unix"},"connected_at":"2026-11-25T09:00:00Z"},
		{"client_id":"ipad","info":{"kind":"app","label":"Studio"},"principal":{"transport":"tcp"},"connected_at":"2026-11-25T10:00:00Z"},
		{"client_id":"cli","info":{"kind":"cli"},"principal":{"transport":"unix"},"connected_at":"2026-11-25T11:00:00Z"}]`), &list); err != nil {
		t.Fatal(err)
	}
	for pref, want := range map[string]string{"": "mac", "Studio": "ipad", "ipad": "ipad", "mac-old": "mac-old", "nobody": ""} {
		if got := localApp(list, pref); got != want {
			t.Errorf("localApp(%q) = %q, want %q", pref, got, want)
		}
	}
}
