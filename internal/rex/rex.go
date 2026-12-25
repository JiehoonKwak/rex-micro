// Package rex drives Rex through its `rex` command-line tool.
//
// The CLI is Rex's stable interface, so rex-micro never speaks the server's
// socket protocol itself. An embedded Lua script builds a snapshot of every
// session's panes and agent state inside the server: once per `rex do` call,
// or, for the daemon, from one long-lived `rex do` that rebuilds it on events.
package rex

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed snapshot.lua
var snapshotLua []byte

//go:embed shared.lua
var sharedLua []byte

//go:embed show.lua
var showLua []byte

// Runner executes the rex CLI. Tests replace it.
type Runner interface {
	Run(ctx context.Context, stdin []byte, args ...string) ([]byte, error)
}

// Command builds a rex invocation that never starts a Rex server (rex-micro
// only reads and drives a Rex that is already running) and that is not scoped
// to the pane rex-micro was started in (see Unscoped). Every rex call goes
// through it.
func Command(ctx context.Context, path string, args ...string) *exec.Cmd {
	if path == "" {
		path = "rex"
	}
	cmd := exec.CommandContext(ctx, path, append([]string{"--autostart=false"}, args...)...)
	cmd.Env = Unscoped(os.Environ())
	return cmd
}

// paneScope is what a Rex terminal sets to name its pane: REX_BLOCK, and
// REX_SESSION in terminals started before Rex preview.23.
var paneScope = []string{"REX_BLOCK=", "REX_SESSION="}

// Unscoped returns environ without the Rex pane scope. rex scopes a command
// that names no session to the session of that pane, so with it a block in
// any other session is "not found". rex-micro names every target itself, and
// what runs for a key press acts for the press, not for the pane rex-micro
// happened to be started in (`rex-micro run` in a Rex terminal).
func Unscoped(environ []string) []string {
	out := make([]string, 0, len(environ))
next:
	for _, kv := range environ {
		for _, d := range paneScope {
			if strings.HasPrefix(kv, d) {
				continue next
			}
		}
		out = append(out, kv)
	}
	return out
}

// ExecRunner runs the rex that CLI names, through Command.
type ExecRunner struct{ CLI *CLI }

func (r ExecRunner) path() string {
	if r.CLI == nil {
		return "rex"
	}
	return r.CLI.Path()
}

func (r ExecRunner) Run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	cmd := Command(ctx, r.path(), args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			r.CLI.Forget() // rex did not start: it may have moved
		}
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return out.Bytes(), fmt.Errorf("rex %s: %s", strings.Join(args, " "), msg)
	}
	return out.Bytes(), nil
}

// ErrNewCLI ends a stream that ran on a stand-in rex once the server's own
// rex became known; the caller starts the stream again on it.
var ErrNewCLI = errors.New("rex: switching to the server's own rex")

// Stream runs rex and calls line with each line it prints, until it exits.
// A stream to this Mac's server ends when that server goes away, so the next
// rex is looked up afresh: the server that comes back may be a newer Rex. A
// stream to another host (-S) says nothing about this Mac's server.
//
// A local stream that had to start on the bootstrap rex (the server did not
// answer the lookup yet) keeps looking, and ends with ErrNewCLI once the
// server's own rex is known, so a long-lived watcher never stays on a stand-in.
func (r ExecRunner) Stream(ctx context.Context, stdin []byte, line func([]byte), args ...string) (err error) {
	local := len(args) == 0 || args[0] != "-S"
	path := r.path()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var handed atomic.Bool
	if local {
		defer func() {
			if handed.Load() {
				err = ErrNewCLI
			} else {
				r.CLI.Forget()
			}
		}()
		if r.CLI != nil && r.CLI.Known() != path && r.CLI.Exe != nil {
			go r.CLI.handOver(ctx, path, func() { handed.Store(true); cancel() })
		}
	}
	cmd := Command(ctx, path, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	errb := &tail{}
	cmd.Stderr = errb
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	for sc.Scan() {
		line(sc.Bytes())
	}
	_, _ = io.Copy(io.Discard, out) // a line past the buffer: keep rex unblocked
	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("rex %s: %s", strings.Join(args, " "), msg)
	}
	return nil
}

// tail keeps the last few KB written to it: a watcher runs for days.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 4096 {
		t.b = t.b[len(t.b)-4096:]
	}
	return len(p), nil
}

func (t *tail) String() string { return string(t.b) }

// Pane is one block and, when an agent runs in it, its state.
type Pane struct {
	// Host is the label of the Rex host the pane lives on (`rex hosts`), ""
	// for this Mac's server.
	Host         string    `json:"host,omitempty"`
	Session      string    `json:"session"`
	SessionLabel string    `json:"session_label"`
	SessionIndex int       `json:"session_index"` // 1-based: this Mac's sessions, then each host's, in list order
	Window       string    `json:"window"`
	Block        string    `json:"block"`
	Label        string    `json:"label"`
	App          string    `json:"app"`   // e.g. claude-code, codex; "" when no agent
	State        string    `json:"state"` // working, blocked, done, error, idle
	Since        time.Time `json:"since"`
	// Msg is the agent's one-line status message, as Rex's Activity shows it.
	Msg string `json:"msg,omitempty"`
	// Kind is what a blocked agent waits for: permission, question or auth
	// ("" when it did not say).
	Kind    string `json:"kind,omitempty"`
	Focused bool   `json:"focused"` // focused block of its session's active window
	// Program is the foreground program of a focused terminal, e.g. zsh,
	// lazygit, claude. Only focused panes report it.
	Program string `json:"program,omitempty"`
	// ShownAt is when an app last sized this focused pane; the newest one is
	// in the session the Rex app shows, on whichever host. Only this Mac's
	// app's sizing counts; it joins every host under the same label.
	ShownAt time.Time `json:"shown_at"`
}

// Current returns the pane the Rex app most likely shows: of the focused
// panes, the one an app sized most recently. It is nil when none is known.
//
// Only terminals report when the app last sized them, so a session whose
// focused block is another kind (onboarding, a web view) cannot be told apart
// and the last terminal shown still counts as current. Rex exposes no
// "session on screen" for an app client to fix this from.
func Current(panes []Pane) *Pane {
	var best *Pane
	for i := range panes {
		p := &panes[i]
		if p.Focused && !p.ShownAt.IsZero() && (best == nil || p.ShownAt.After(best.ShownAt)) {
			best = p
		}
	}
	return best
}

// Agent reports whether an agent program runs in the pane.
func (p Pane) Agent() bool { return p.App != "" }

// Client is a handle on the Rex server and one Rex app.
type Client struct {
	Runner Runner
	// App is the app client label or ID that receives client actions. Empty
	// selects the first macOS app connected over the local socket.
	App     string
	Timeout time.Duration
	// Logf, when set, hears about hosts that cannot be watched.
	Logf func(format string, args ...any)

	mu       sync.Mutex
	resolved string
	work     *worker
}

func (c *Client) worker() *worker {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.work != nil {
		return c.work
	}
	switch r := c.Runner.(type) {
	case ExecRunner:
		c.work = &worker{exec: r}
	case *ExecRunner:
		if r != nil {
			c.work = &worker{exec: *r}
		}
	}
	return c.work
}

// Close ends the persistent Rex action worker, if one was started, and waits
// for it to exit so no rex process outlives the caller.
func (c *Client) Close() {
	c.mu.Lock()
	w := c.work
	c.mu.Unlock()
	if w != nil {
		w.Close()
	}
}

func (c *Client) timeout() time.Duration {
	if c.Timeout == 0 {
		return 5 * time.Second
	}
	return c.Timeout
}

func (c *Client) callWorker(w *worker, req workerReq, idempotent bool) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout())
	defer cancel()
	return w.call(ctx, req, idempotent)
}

// on prefixes args with -S for a pane on another host.
func on(host string, args ...string) []string {
	if host == "" {
		return args
	}
	return append([]string{"-S", host}, args...)
}

func (c *Client) run(stdin []byte, args ...string) ([]byte, error) {
	t := c.Timeout
	if t == 0 {
		t = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), t)
	defer cancel()
	return c.Runner.Run(ctx, stdin, args...)
}

// script is the snapshot script for this Mac's server.
func (c *Client) script(watch time.Duration) []byte {
	c.mu.Lock()
	pref := c.App
	c.mu.Unlock()
	return c.scriptFor(pref, watch)
}

// scriptFor is the snapshot script counting only the app client pref
// (label or ID; "" = the app on the local socket) as the one showing panes.
func (c *Client) scriptFor(pref string, watch time.Duration) []byte {
	head := fmt.Sprintf("local app_pref = %q\nlocal watch = %g\n", pref, watch.Seconds())
	return slices.Concat([]byte(head), sharedLua, snapshotLua)
}

func parsePanes(out []byte) ([]Pane, error) {
	out = bytes.TrimSpace(out)
	// Lua encodes an empty list as {}.
	if string(out) == "{}" {
		return nil, nil
	}
	var panes []Pane
	if err := json.Unmarshal(out, &panes); err != nil {
		return nil, fmt.Errorf("parse snapshot: %w", err)
	}
	return panes, nil
}

// Snapshot lists every pane in every session with its agent state.
func (c *Client) Snapshot() ([]Pane, error) {
	out, err := c.run(c.script(0), "do", "-")
	if err != nil {
		return nil, err
	}
	return parsePanes(out)
}

// Streamer runs a long-lived rex command and hands over each output line.
// ExecRunner implements it; a Runner without it is polled instead.
type Streamer interface {
	Stream(ctx context.Context, stdin []byte, line func([]byte), args ...string) error
}

// Hosts lists the labels of the other Rex hosts this Mac's rex knows, the
// ones the Rex app's sidebar also shows.
func (c *Client) Hosts() ([]string, error) {
	out, err := c.run(nil, "hosts", "--json")
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}
	var list struct {
		Hosts []struct {
			Host struct {
				Label string `json:"label"`
			} `json:"host"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parse host list: %w", err)
	}
	var labels []string
	for _, h := range list.Hosts {
		if h.Host.Label != "" {
			labels = append(labels, h.Host.Label)
		}
	}
	return labels, nil
}

// appClient is one entry of `rex client ls --json`.
type appClient struct {
	ID   string `json:"client_id"`
	Info struct {
		Kind  string `json:"kind"`
		Label string `json:"label"`
	} `json:"info"`
	Principal struct {
		Transport string `json:"transport"`
	} `json:"principal"`
	ConnectedAt time.Time `json:"connected_at"`
}

// clients lists the clients of a server ("" = this Mac's).
func (c *Client) clients(host string) ([]appClient, error) {
	var out []byte
	var err error
	if w := c.worker(); w != nil {
		out, err = c.callWorker(w, workerReq{Op: "clients", Host: host}, true)
	} else {
		out, err = c.run(nil, on(host, "client", "ls", "--json")...)
	}
	if err != nil {
		return nil, err
	}
	var list struct {
		Clients []appClient `json:"clients"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("parse client list: %w", err)
	}
	return list.Clients, nil
}

// newestApp is the ID of the most recently connected app client that match
// accepts, "" when none does: an old connection may linger after Rex restarts.
func newestApp(list []appClient, match func(appClient) bool) string {
	var best string
	var bestAt time.Time
	for _, cl := range list {
		if cl.Info.Kind == "app" && match(cl) && (best == "" || cl.ConnectedAt.After(bestAt)) {
			best, bestAt = cl.ID, cl.ConnectedAt
		}
	}
	return best
}

// localApp is the ID of this Mac's app in its server's client list: the one
// pref ([rex] app, a label or ID) names, else the newest app on the local
// socket; "" when none is connected.
func localApp(list []appClient, pref string) string {
	if pref != "" {
		return newestApp(list, func(cl appClient) bool { return cl.ID == pref || cl.Info.Label == pref })
	}
	return newestApp(list, func(cl appClient) bool { return cl.Principal.Transport == "unix" })
}

// appLabel is the label of this Mac's app client, read afresh. The app joins
// every host under the same label, which is how a host's snapshot tells this
// app's sizing from other clients', and how a client action reaches this app
// through another host's server. It is "" when unknown.
func (c *Client) appLabel() string {
	c.mu.Lock()
	pref := c.App
	c.mu.Unlock()
	list, err := c.clients("")
	if err != nil {
		return ""
	}
	id := localApp(list, pref)
	for _, cl := range list {
		if cl.ID == id {
			return cl.Info.Label
		}
	}
	return ""
}

// Watch calls emit with the panes of this Mac's Rex and of every host in
// `rex hosts` whenever they change, until ctx ends or the connection to this
// Mac's Rex drops. Each server gets its own watcher (see watchOne). The host
// list is read again whenever Rex emits hosts_changed, and every `every` as a
// fallback, so a host added or removed later is followed right away. A host
// that cannot be reached contributes no panes and is retried every `every`;
// it never stops the watch. Emits are serialized.
func (c *Client) Watch(ctx context.Context, every time.Duration, refresh <-chan struct{}, emit func([]Pane)) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }() // no rex process outlives the watch
	m := &merger{emit: emit, byHost: map[string][]Pane{}}
	hostsChanged := make(chan struct{}, 1)
	wg.Add(1)
	go func() { defer wg.Done(); c.followHosts(ctx, every, hostsChanged, m) }()
	c.mu.Lock()
	pref := c.App
	c.mu.Unlock()
	wakeHosts := func() {
		select {
		case hostsChanged <- struct{}{}:
		default:
		}
	}
	return c.watchOne(ctx, "", pref, every, refresh, wakeHosts, func(p []Pane) { m.publish("", p) })
}

// followHosts keeps one watcher per host in `rex hosts`, re-reading the list
// on hosts_changed and every `every` as a fallback, until ctx ends.
func (c *Client) followHosts(ctx context.Context, every time.Duration, hostsChanged <-chan struct{}, m *merger) {
	type watcher struct {
		stop context.CancelFunc
		done chan struct{}
	}
	running := map[string]watcher{}
	defer func() {
		for _, w := range running {
			w.stop()
			<-w.done
		}
	}()
	failed := ""
	for ctx.Err() == nil {
		hosts, err := c.Hosts()
		switch {
		case err != nil:
			if err.Error() != failed && c.Logf != nil {
				c.Logf("rex hosts: %v; keeping the hosts already watched", err)
			}
			failed = err.Error()
		default:
			failed = ""
			m.setOrder(hosts) // before a new host's first snapshot arrives
			want := map[string]bool{}
			label := ""
			for _, h := range hosts {
				want[h] = true
				if _, ok := running[h]; ok {
					continue
				}
				if label == "" {
					label = c.appLabel()
				}
				hctx, stop := context.WithCancel(ctx)
				w := watcher{stop, make(chan struct{})}
				running[h] = w
				go func() { defer close(w.done); c.watchHost(hctx, h, label, every, m) }()
			}
			for h, w := range running {
				if !want[h] {
					w.stop()
					<-w.done
					delete(running, h)
					m.drop(h)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-hostsChanged:
		case <-time.After(every):
		}
	}
}

// watchHost keeps watching one host, retrying every `every` while it does
// not answer. label is this Mac's app's label there ("" when unknown).
func (c *Client) watchHost(ctx context.Context, host, label string, every time.Duration, m *merger) {
	reported := ""
	for ctx.Err() == nil {
		err := c.watchOne(ctx, host, label, every, nil, nil, func(p []Pane) {
			reported = ""
			if label == "" {
				for i := range p {
					p[i].ShownAt = time.Time{} // any client's sizing; must not decide what this Mac shows
				}
			}
			m.publish(host, p)
		})
		if ctx.Err() != nil {
			return
		}
		m.publish(host, nil) // its panes are gone until it answers again
		if err != nil && err.Error() != reported && c.Logf != nil {
			c.Logf("rex host %s: %v", host, err)
			reported = err.Error()
		}
		select {
		case <-ctx.Done():
		case <-time.After(every):
		}
	}
}

// merger combines the servers' snapshots into one list, this Mac's first,
// with session numbers continuing from server to server.
type merger struct {
	emit   func([]Pane)
	mu     sync.Mutex
	order  []string // host labels after this Mac
	byHost map[string][]Pane
}

func (m *merger) setOrder(hosts []string) {
	m.mu.Lock()
	m.order = hosts
	m.mu.Unlock()
}

// publish records a server's panes (none while it does not answer) and
// emits the merged list. Each pane carries its Host, which actions on it use.
func (m *merger) publish(host string, panes []Pane) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byHost[host] = panes
	m.emitLocked()
}

func (m *merger) emitLocked() {
	var all []Pane
	offset := 0
	for _, h := range append([]string{""}, m.order...) {
		top := 0
		for _, p := range m.byHost[h] {
			p.Host = h
			top = max(top, p.SessionIndex)
			p.SessionIndex += offset
			all = append(all, p)
		}
		offset += top
	}
	m.emit(all)
}

// drop forgets a host that left `rex hosts` and re-emits if it had panes.
func (m *merger) drop(host string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	had := len(m.byHost[host]) > 0
	delete(m.byHost, host)
	if had {
		m.emitLocked()
	}
}

// watchOne calls emit with one server's snapshot whenever it changes, until
// ctx ends or the connection drops. One rex process stays connected and
// rebuilds the snapshot inside the server after events, and every `every` in
// case an event was missed, so nothing is spawned or attached while Rex is
// idle. With a Runner that cannot stream, it polls every `every`, sooner on
// refresh. When onHostsChanged is non-nil, a hosts_changed event line from
// the stream invokes it instead of being parsed as a snapshot.
func (c *Client) watchOne(ctx context.Context, host, pref string, every time.Duration, refresh <-chan struct{}, onHostsChanged func(), emit func([]Pane)) error {
	s, ok := c.Runner.(Streamer)
	if !ok {
		for {
			out, err := c.run(c.scriptFor(pref, 0), on(host, "do", "-")...)
			if err != nil {
				return err
			}
			panes, err := parsePanes(out)
			if err != nil {
				return err
			}
			emit(panes)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(every):
			case <-refresh:
			}
		}
	}
	var bad error
	err := ErrNewCLI
	for errors.Is(err, ErrNewCLI) && ctx.Err() == nil {
		err = s.Stream(ctx, c.scriptFor(pref, every), func(line []byte) {
			line = bytes.TrimSpace(line)
			if len(line) == 0 || (line[0] != '[' && line[0] != '{') {
				return // not a snapshot (rex prints its "listening" banner to stderr)
			}
			if line[0] == '{' && string(line) != "{}" {
				var ev struct {
					Event string `json:"event"`
				}
				if err := json.Unmarshal(line, &ev); err == nil && ev.Event != "" {
					if ev.Event == "hosts_changed" && onHostsChanged != nil {
						onHostsChanged()
					}
					return
				}
			}
			panes, err := parsePanes(line)
			if err != nil {
				bad = err
				return
			}
			emit(panes)
		}, on(host, "do", "-", "--all")...)
	}
	if ctx.Err() != nil {
		return nil
	}
	if err == nil {
		err = errors.New("rex stopped watching")
	}
	if bad != nil {
		err = fmt.Errorf("%w (%v)", err, bad)
	}
	return err
}

// AppClient resolves the app client ID that receives client actions. When
// Client.App names a label (such as "M3") or ID, it resolves it against the
// server's client list so client.perform always receives a client ID. The rex
// call runs outside the lock, so SetApp and ForgetApp never wait on it.
func (c *Client) AppClient() (string, error) {
	c.mu.Lock()
	resolved, app := c.resolved, c.App
	c.mu.Unlock()
	if resolved != "" {
		return resolved, nil
	}
	list, err := c.clients("")
	if err != nil {
		return "", err
	}
	best := localApp(list, app)
	if best == "" {
		if app != "" {
			return "", fmt.Errorf("no Rex app (%s) is connected; open Rex", app)
		}
		return "", errors.New("no Rex app is connected on this Mac; open Rex")
	}
	c.mu.Lock()
	if c.App == app { // not reconfigured meanwhile
		c.resolved = best
	}
	c.mu.Unlock()
	return best, nil
}

// SetApp changes the configured app client and forgets the resolved one.
func (c *Client) SetApp(app string) { c.mu.Lock(); c.App, c.resolved = app, ""; c.mu.Unlock() }

// ForgetApp drops the cached app client, e.g. after Rex restarts.
func (c *Client) ForgetApp() { c.mu.Lock(); c.resolved = ""; c.mu.Unlock() }

// Perform runs an action as the Rex app: a client action (pane.zoom), a Rex
// config action defined with rex.action, or a block action.
func (c *Client) Perform(action string, args map[string]string) error {
	app, err := c.AppClient()
	if err != nil {
		return err
	}
	if w := c.worker(); w != nil && (len(args) == 0 || action == "pane.send_key") {
		_, err := c.callWorker(w, workerReq{Op: "perform", AppID: app, Action: action, Args: args}, false)
		if err == nil {
			return nil
		}
		if !strings.Contains(err.Error(), "not_supported") {
			if strings.Contains(err.Error(), "client") {
				c.ForgetApp()
			}
			return err
		}
		// Server-side Lua or block action: fall through to CLI `rex do` so
		// Rex resolves init.lua actions and schema-typed arguments natively.
	}
	argv := []string{"-C", app, "do", action}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		argv = append(argv, k+"="+args[k])
	}
	_, err = c.run(nil, argv...)
	if err != nil && strings.Contains(err.Error(), "client") {
		c.ForgetApp()
	}
	return err
}

// Show brings a pane into view in the app: focuses the block and has the app
// select its session and window. When running against the real rex CLI, it
// dispatches through the persistent Lua worker over an already-open connection
// instead of spawning a new rex process per key press.
func (c *Client) Show(p Pane) error {
	return c.ShowZoom(p, false)
}

// ShowZoom brings a pane into view in the app and optionally zooms it in the
// same round trip when backed by the persistent worker.
func (c *Client) ShowZoom(p Pane, zoom bool) error {
	c.mu.Lock()
	app := c.App
	c.mu.Unlock()
	if w := c.worker(); w != nil && p.Session != "" && p.Block != "" {
		z := zoom
		_, err := c.callWorker(w, workerReq{
			Op: "show", App: app, Host: p.Host,
			Session: p.Session, Window: p.Window, Block: p.Block, Zoom: &z,
		}, true)
		return err
	}
	args, err := json.Marshal(map[string]string{"app": app, "host": p.Host, "session": p.Session, "window": p.Window, "block": p.Block})
	if err != nil {
		return err
	}
	if _, err = c.run(slices.Concat(sharedLua, showLua), "do", "-", "--args", string(args)); err != nil {
		return err
	}
	if zoom {
		return c.Zoom(p, true)
	}
	return nil
}

// The actions on one pane go to the server the pane is on (its Host, as the
// snapshot the action was chosen from had it), even when the host has left
// the snapshots since: a block ID names a pane on one server only.

// Zoom sets a pane's zoom.
func (c *Client) Zoom(p Pane, zoom bool) error {
	if w := c.worker(); w != nil && p.Session != "" && p.Block != "" {
		z := zoom
		_, err := c.callWorker(w, workerReq{
			Op: "zoom", Host: p.Host, Session: p.Session, Block: p.Block, Zoom: &z,
		}, true)
		return err
	}
	flag := "--off"
	if zoom {
		flag = "--on"
	}
	_, err := c.run(nil, on(p.Host, "zoom", p.Block, flag)...)
	return err
}

// SendKeys sends key presses to a pane, or to the app's focused pane when
// p has no Block.
func (c *Client) SendKeys(p Pane, keys ...string) error {
	if p.Block == "" {
		if w := c.worker(); w != nil {
			app, err := c.AppClient()
			if err != nil {
				return err
			}
			_, err = c.callWorker(w, workerReq{Op: "send_keys", AppID: app, Keys: keys}, false)
			if err != nil && strings.Contains(err.Error(), "client") {
				c.ForgetApp()
			}
			return err
		}
		for _, k := range keys {
			if err := c.Perform("pane.send_key", map[string]string{"key": k}); err != nil {
				return err
			}
		}
		return nil
	}
	if w := c.worker(); w != nil && p.Session != "" {
		_, err := c.callWorker(w, workerReq{
			Op: "send_keys", Host: p.Host, Session: p.Session, Block: p.Block, Keys: keys,
		}, false)
		return err
	}
	_, err := c.run(nil, on(p.Host, append([]string{"send-key", "-b", p.Block}, keys...)...)...)
	return err
}

// SendText types text into a pane, passing it on stdin so text starting with
// '-' or spanning multiple lines never collides with flags. With submit, rex
// pastes the text and presses Enter as one piece of input (`rex send --submit`).
func (c *Client) SendText(p Pane, text string, submit bool) error {
	if w := c.worker(); w != nil && p.Session != "" && p.Block != "" {
		_, err := c.callWorker(w, workerReq{
			Op: "send_text", Host: p.Host, Session: p.Session, Block: p.Block, Text: text, Submit: submit,
		}, false)
		return err
	}
	args := []string{"send"}
	if submit {
		args = append(args, "--submit")
	}
	args = append(args, "-b", p.Block)
	_, err := c.run([]byte(text), on(p.Host, args...)...)
	return err
}

// CLI runs arbitrary rex arguments.
func (c *Client) CLI(args ...string) error {
	_, err := c.run(nil, args...)
	return err
}

// CLIPath is the rex executable this client runs, found without waiting for
// the server (CLI.Now); "" when its runner is not the real CLI (tests).
func (c *Client) CLIPath() string {
	if r, ok := c.Runner.(ExecRunner); ok && r.CLI != nil {
		return r.CLI.Now()
	}
	return ""
}

// ServerVersion reports the version of the Rex server rex reaches, e.g.
// 0.1.0-preview.23.
func (c *Client) ServerVersion() (string, error) {
	out, err := c.run(nil, "server", "status", "--json")
	if err != nil {
		return "", err
	}
	var st struct {
		Version string `json:"rex_version"`
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return "", fmt.Errorf("parse server status: %w", err)
	}
	return st.Version, nil
}

// Version reports the rex CLI version, proving rex is installed and reachable.
func (c *Client) Version() (string, error) {
	out, err := c.run(nil, "version")
	return strings.TrimSpace(string(out)), err
}
