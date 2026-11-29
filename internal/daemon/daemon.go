// Package daemon runs rex-micro: it owns the pad, follows Rex, lights the
// keys and turns presses into Rex actions. A Unix socket lets the CLI ask for
// status, reload the config, or pause the daemon during `rex-micro test`.
package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/JiehoonKwak/rex-micro/internal/agents"
	"github.com/JiehoonKwak/rex-micro/internal/config"
	"github.com/JiehoonKwak/rex-micro/internal/engine"
	"github.com/JiehoonKwak/rex-micro/internal/macos"
	"github.com/JiehoonKwak/rex-micro/internal/micro"
	"github.com/JiehoonKwak/rex-micro/internal/protocol"
	"github.com/JiehoonKwak/rex-micro/internal/rex"
	"github.com/JiehoonKwak/rex-micro/internal/usage"
)

// SocketPath is where the daemon listens for the CLI.
func SocketPath() string {
	if p := os.Getenv("REX_MICRO_SOCKET"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "rex-micro", "daemon.sock")
}

type request struct {
	Cmd     string          `json:"cmd"`
	Key     string          `json:"key,omitempty"`     // press
	Gesture string          `json:"gesture,omitempty"` // press: press, double or hold
	Days    int             `json:"days,omitempty"`    // usage: the report's window
	input   *protocol.Input // a synthesized pad input (press.go)
	idle    chan bool       // asks whether the engine has gestures pending
	fw      *micro.Status
	pad     *padDone
	padLost error // a layer notice the pad never took
	resume  bool  // a pausing client hung up
	probe   bool  // a connect probe stopped for a pause
	reply   chan any
	done    chan struct{} // closed when a pausing client disconnects
}

// Report is the usage report the daemon gives `rex-micro usage`: every use
// its applied bindings can count with the live counts over the last Days
// days, so a use made since the last save shows too.
type Report struct {
	Version int         `json:"version"`          // UsageReportVersion
	Record  *bool       `json:"record,omitempty"` // whether recording is on; always set in a report
	Days    int         `json:"days"`
	Rows    []usage.Row `json:"rows"`
	Since   string      `json:"since"` // the record's first day, "" when empty
	Error   string      `json:"error,omitempty"`
}

// UsageReportVersion names the report's format; the CLI reads no other.
const UsageReportVersion = 1

// MaxUsageDays bounds a report's window.
const MaxUsageDays = 3660

// NewReport is the report on bindings uses from log over days days.
func NewReport(record bool, uses []usage.Use, log *usage.Log, days int, now time.Time) Report {
	days = min(max(days, 1), MaxUsageDays)
	rows, since := log.Report(uses, days, now)
	if rows == nil {
		rows = []usage.Row{}
	}
	return Report{Version: UsageReportVersion, Record: &record, Days: days, Rows: rows, Since: since}
}

// UsagePath is where the daemon keeps the usage record.
func UsagePath() string { return filepath.Join(filepath.Dir(SocketPath()), "usage.json") }

// usageSaveEvery is how often the usage record is written while it changes.
const usageSaveEvery = 30 * time.Second

type daemon struct {
	usage    *usage.Log
	logger   *log.Logger
	cfgPath  string
	cfg      *config.Config
	cfgMod   time.Time
	cfgErr   string
	rex      *rex.Client
	pad      *micro.Pad
	eng      *engine.Engine
	assigner agents.Assigner
	slots    [agents.Keys]agents.Slot
	panes    []rex.Pane

	status       Status
	poll         atomic.Int64
	rewatch      atomic.Pointer[context.CancelFunc] // ends the current watch
	rewake       chan struct{}                      // ends a retry wait
	watchDone    chan struct{}
	lastSent     []byte
	pauses       int
	foreignAt    time.Time
	context      atomic.Pointer[[2]string] // app in front and Rex program, for the effect worker
	front        string                    // app in front
	asked        bool                      // Accessibility prompt shown
	frontApp     func() string
	trusted      func() bool
	freshTrusted func() bool // nil: never restart for a grant
	requestTrust func()
	effects      effectQueue
	presses      pressLog
	refresh      chan struct{}
	fronts       chan string
	snapshots    chan snapshot
	requests     chan request
	stop         <-chan struct{} // closed when the daemon stops

	// The pad's own layers (padlayers.go).
	padJobs   chan padJob
	padTell   chan int
	padSeen   chan int
	padOn     atomic.Bool // the worker polls the pad's layer
	padGen    int
	padSynced bool
	padToldAt time.Time
	padWant   int         // the layer last sent to the pad
	padIO     padPort     // the pad, as the worker uses it
	padProbe  bool        // the pad connected while paused; ask its firmware on resume
	padHeld   atomic.Bool // paused, as the probe goroutine sees it
	padResync bool        // a keymap sync was put off by a pause

	// The keys overlay (overlay.go).
	keys     keysView
	keysOut  chan string
	keysPage string // the page last sent to the overlay, "" when hidden
}

type snapshot struct {
	panes []rex.Pane
	err   error
}

// Start runs the daemon with explicit dependencies until opts.Stop closes.
func Start(opts Options) error {
	logger, cfgPath := opts.Logger, opts.ConfigPath
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("config %s: %w", cfgPath, err)
	}
	sock := SocketPath()
	if c, err := net.DialTimeout("unix", sock, 300*time.Millisecond); err == nil {
		c.Close()
		return errors.New("rex-micro is already running (see `rex-micro status`)")
	}
	_ = os.MkdirAll(filepath.Dir(sock), 0o700)
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	defer ln.Close()
	defer os.Remove(sock)

	exe := opts.Self
	if opts.FrontApp == nil {
		opts.FrontApp = macos.FrontApp
	}
	if opts.Shortcut == nil {
		opts.Shortcut = macos.Post
	}
	if opts.HoldShortcut == nil {
		opts.HoldShortcut = macos.PostHeld
	}
	requestTrust := func() {} // tests supply Trusted and never see a prompt
	if opts.Trusted == nil {
		opts.Trusted, requestTrust = macos.Trusted, func() { macos.RequestTrust() }
		if opts.FreshTrusted == nil && exe != "" {
			opts.FreshTrusted = func() bool { return exec.Command(exe, "_trusted").Run() == nil }
		}
	}
	d := &daemon{
		logger:       logger,
		cfgPath:      cfgPath,
		cfg:          cfg,
		rex:          &rex.Client{Runner: opts.Runner, App: cfg.Rex.App, Logf: logger.Printf},
		pad:          micro.New(opts.Device, micro.Hooks{}),
		refresh:      make(chan struct{}, 1),
		rewake:       make(chan struct{}, 1),
		watchDone:    make(chan struct{}),
		fronts:       make(chan string, 1),
		frontApp:     opts.FrontApp,
		trusted:      opts.Trusted,
		freshTrusted: opts.FreshTrusted,
		requestTrust: requestTrust,
		snapshots:    make(chan snapshot, 1),
		requests:     make(chan request),
		padJobs:      make(chan padJob, 1),
		padTell:      make(chan int, 1),
		padSeen:      make(chan int, 1),
		keysOut:      make(chan string, 1),
		status:       Status{PID: os.Getpid(), Executable: exe, Config: cfgPath},
		stop:         opts.Stop,
	}
	d.padIO = d.pad
	if st, err := os.Stat(cfgPath); err == nil {
		d.cfgMod = st.ModTime()
	}
	d.poll.Store(int64(cfg.Rex.Poll.Duration))
	program := func() string {
		if c := d.context.Load(); c != nil {
			return c[1]
		}
		return ""
	}
	// Key actions log through logf, which a running `rex-micro press` also reads.
	logf := func(format string, args ...any) {
		logger.Printf(format, args...)
		d.presses.add(fmt.Sprintf(format, args...))
	}
	d.eng = engine.New(cfg, executor{rex: d.rex, post: opts.Shortcut, hold: opts.HoldShortcut, front: opts.FrontApp, program: program, logf: logf}, d.enqueue, logf)
	d.eng.OnLayer = d.onLayer
	d.eng.OnKeys = d.onKeys
	if d.usage, err = usage.Load(UsagePath()); err != nil {
		logger.Printf("usage record: %v", err)
	}
	d.eng.OnUse = func(u usage.Use) {
		// While `rex-micro press` runs, its gestures and any the pad makes
		// alongside can mix; none of them is counted.
		if d.cfg.Usage.Record && !d.presses.running() {
			d.usage.Add(u, time.Now())
		}
	}
	go d.saveUsage(opts.Stop)
	helper := &overlayHelper{exe: exe, logf: logger.Printf}
	d.keys = helper
	d.warmKeys()
	d.askTrust(logger)
	go d.runEffects()
	go d.padWorker(opts.Stop)
	go d.keysWorker(opts.Stop)
	watchCtx, stopWatch := context.WithCancel(context.Background())
	go d.watchRex(watchCtx)
	go d.pollFront(opts.Stop)
	go d.serve(ln, logger)

	logger.Printf("rex-micro running (config %s)", cfgPath)
	err = d.loop(opts.Stop, opts.Update, logger)
	// Stop the rex watcher and wait for it, so no rex process outlives this one.
	stopWatch()
	select {
	case <-d.watchDone:
	case <-time.After(3 * time.Second):
		logger.Printf("the rex watcher did not stop in time")
	}
	// Finish what held keys started (a push-to-talk stop) before this process
	// goes away, whether it is stopping or restarting into a new version.
	d.eng.Reset()
	// Skip presses still queued, but run every release: a push-to-talk
	// start must get its stop. Each effect may take up to one shell timeout.
	if !d.effects.finish(shellTimeout + 3*time.Second) {
		logger.Printf("a key action was still running; ran the release actions alongside it")
	}
	d.effects.close()
	d.lightsOff()
	helper.stop()
	d.pad.Close()
	if err := d.usage.Save(UsagePath(), time.Now()); err != nil && d.usage.Err() == nil {
		logger.Printf("usage record: %v", err)
	}
	return err
}

// saveUsage writes the usage record off the loop while it changes.
func (d *daemon) saveUsage(stop <-chan struct{}) {
	t := time.NewTicker(usageSaveEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			if err := d.usage.Save(UsagePath(), now); err != nil && d.usage.Err() == nil {
				d.logger.Printf("usage record: %v", err)
			}
		}
	}
}

// rexCLI is the process's one rex.CLI; RexCLI hands it out.
var rexCLI = sync.OnceValue(func() *rex.CLI {
	return &rex.CLI{Fixed: os.Getenv("REX_MICRO_REX"), Bootstrap: bootstrapRex, Exe: macos.ProcessPath}
})

// RexCLI is where every rex call finds the rex executable.
func RexCLI() *rex.CLI { return rexCLI() }

// rexBundleID identifies the Rex Mac app, under any name or folder.
const rexBundleID = "com.superlogical.rex"

// bootstrapRex names a rex to reach the server with before rex.CLI follows
// the server's own executable: rex on PATH, else the CLI inside the Rex app
// wherever LaunchServices finds it. launchd starts agents with a short PATH,
// so the app is the usual answer for the service.
func bootstrapRex() string {
	if p, err := exec.LookPath("rex"); err == nil {
		return p
	}
	for _, app := range macos.AppPaths(rexBundleID) {
		helpers := filepath.Join(app, "Contents", "Helpers")
		entries, _ := os.ReadDir(helpers)
		for _, e := range entries {
			p := filepath.Join(helpers, e.Name(), "Contents", "MacOS", "rex")
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
				return p
			}
		}
	}
	return ""
}

func (d *daemon) loop(stop <-chan struct{}, update func() (bool, error), logger *log.Logger) error {
	upgrade := time.NewTicker(30 * time.Second)
	defer upgrade.Stop()
	timer := time.NewTimer(time.Hour)
	cfgTick := time.NewTicker(time.Second)
	defer cfgTick.Stop()
	resend := time.NewTicker(15 * time.Second)
	defer resend.Stop()
	trustTick := time.NewTicker(3 * time.Second)
	defer trustTick.Stop()
	for {
		d.armTimer(timer)
		select {
		case <-stop:
			return nil
		case <-upgrade.C:
			if update == nil {
				continue
			}
			if ok, err := update(); err != nil {
				logger.Printf("update check: %v", err)
			} else if ok {
				logger.Printf("a new rex-micro version is installed; restarting")
				return nil
			}
		case ev, ok := <-d.pad.Events():
			if !ok {
				return errors.New("device closed")
			}
			d.onPad(ev, logger)
		case <-timer.C:
			if d.pauses == 0 {
				d.eng.Advance(time.Now())
			}
		case s := <-d.snapshots:
			d.onSnapshot(s)
		case app := <-d.fronts:
			d.front = app
			d.followContext()
		case <-cfgTick.C:
			d.checkConfig(logger)
		case <-resend.C:
			d.render(true) // another app may have repainted the pad
		case <-trustTick.C:
			if d.grantedSinceStart() {
				logger.Printf("Accessibility granted; restarting to use it")
				return nil // launchd's KeepAlive starts a process that has it
			}
		case r := <-d.requests:
			d.onRequest(r, logger)
		case i := <-d.padSeen:
			d.onPadLayer(i)
		}
	}
}

func (d *daemon) armTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	next := d.eng.NextDeadline()
	if next.IsZero() {
		t.Reset(time.Hour)
		return
	}
	t.Reset(max(time.Until(next), time.Millisecond))
}

func (d *daemon) onPad(ev micro.Event, logger *log.Logger) {
	switch {
	case ev.Connected:
		d.status.Connected, d.status.Transport = true, ev.Transport
		d.probePad()
		d.lastSent = nil
		d.render(true)
	case ev.Disconnected:
		d.status.Connected, d.status.Transport = false, ""
		d.padSynced = false // checked again when it comes back
		d.updatePadOn()
		d.eng.Reset() // releases will never arrive; finish held keys now
		logger.Printf("pad disconnected")
	case ev.Foreign != "":
		now := time.Now()
		if d.foreignAt.IsZero() || now.Sub(d.foreignAt) > time.Minute {
			logger.Printf("another app sent %s to the pad and is changing its lights; remove ChatGPT from Input Monitoring and restart it, and quit Work Louder Input", ev.Foreign)
		}
		d.foreignAt = now
		d.status.Foreign = now.Format(time.RFC3339)
	case ev.Input != nil:
		d.onInput(*ev.Input)
	}
}

// probePad asks the pad for its firmware off the loop; the reply syncs its
// keymap. While paused it waits for the resume.
func (d *daemon) probePad() {
	if d.pauses > 0 {
		d.padProbe = true
		return
	}
	d.padProbe = false
	transport := d.status.Transport
	stopped := func() bool {
		select {
		case <-d.stop:
			return true
		default:
			return false
		}
	}
	tell := func(r request) {
		select {
		case d.requests <- r:
		case <-d.stop:
		}
	}
	go func() {
		// The pad can miss a request sent the instant it enumerates; retry.
		// The probe ends with the daemon.
		var st micro.Status
		var err error
		for try := 0; try < 4; try++ {
			select {
			case <-time.After(time.Duration(300+700*try) * time.Millisecond):
			case <-d.stop:
				return
			}
			if d.padHeld.Load() { // a pause came meanwhile; the resume probes
				tell(request{probe: true})
				return
			}
			if st, err = d.padIO.Status(1500 * time.Millisecond); err == nil {
				break
			}
		}
		if stopped() {
			return
		}
		if err != nil {
			d.logger.Printf("pad connected over %s but did not answer device.status: %v", transport, err)
			return
		}
		d.logger.Printf("pad connected over %s, firmware %s", transport, st.Version)
		tell(request{fw: &st})
	}()
}

// pause stops the daemon acting on the pad for a client such as
// `rex-micro test`: inputs are ignored and the pad gets nothing, neither
// lights, layer notices, keymap syncs nor polls. Pad I/O that waited for the
// worker is dropped and redone by the last resume; one the worker already
// began finishes.
func (d *daemon) pause() {
	if d.pauses == 0 {
		d.eng.Reset()
	}
	d.pauses++
	d.padHeld.Store(true)
	d.updatePadOn()
	select {
	case <-d.padJobs:
		d.padResync = true
	default:
	}
	select {
	case <-d.padTell:
	default:
	}
}

// resume ends one client's pause. The last one brings the pad back in line
// with what changed meanwhile: lights, firmware and keymap, and its layer.
func (d *daemon) resume() {
	if d.pauses == 0 {
		return
	}
	d.pauses--
	d.padHeld.Store(d.pauses > 0)
	d.updatePadOn()
	if d.pauses > 0 || !d.status.Connected {
		return
	}
	d.render(true)
	switch {
	case d.padProbe:
		d.probePad()
	case d.padResync:
		d.syncPad()
	default:
		d.tellPad(d.eng.Layer()) // the client may have changed the pad's layer
	}
}

// onInput hands one pad input, real or from `rex-micro press`, to the engine.
func (d *daemon) onInput(in protocol.Input) {
	if d.pauses > 0 {
		return
	}
	d.eng.Input(in, time.Now())
	d.kick()
}

func (d *daemon) kick() {
	select {
	case d.refresh <- struct{}{}:
	default:
	}
}

// askTrust shows the Accessibility prompt once when a binding sends shortcuts.
func (d *daemon) askTrust(logger *log.Logger) {
	if d.asked || !d.cfg.UsesShortcut() || d.trusted() {
		return
	}
	d.asked = true
	logger.Printf("shortcut bindings need Accessibility; allow rex-micro in System Settings > Privacy & Security > Accessibility")
	d.requestTrust()
}

// grantedSinceStart reports an Accessibility grant this process cannot see.
func (d *daemon) grantedSinceStart() bool {
	return d.freshTrusted != nil && d.cfg.UsesShortcut() && !d.trusted() && d.freshTrusted()
}

// render sends the Agent Key and backlight lighting when it changed.
// onLayer follows a layer change: lights, the pad's own layer and the keys
// overlay, which redraws for the new layer while it is up.
func (d *daemon) onLayer(i int) {
	d.render(true)
	d.tellPad(i)
	if d.eng.KeysShown() {
		d.onKeys(true)
	}
}

func (d *daemon) render(force bool) {
	if d.pauses > 0 || !d.status.Connected {
		return
	}
	lights := agents.Lights(d.slots, d.cfg.Lighting)
	for i := range lights {
		// A key this layer rebinds shows the layer, not an agent's state.
		if color, ok := d.eng.Rebound(i); ok {
			lights[i] = d.layerLight(color)
		}
	}
	keys := protocol.AgentKeys(lights)
	back := d.backlight()
	msg := append(append([]byte{}, keys...), back...)
	if !force && bytes.Equal(msg, d.lastSent) {
		return
	}
	d.lastSent = nil // a write that fails partway leaves the pad's lights unknown
	if err := d.pad.Send(keys); err != nil {
		d.status.LastErr = err.Error()
		return
	}
	if err := d.pad.Send(back); err != nil {
		d.status.LastErr = err.Error()
		return
	}
	d.lastSent = msg
}

func (d *daemon) backlight() []byte {
	off := protocol.Light{}
	if d.cfg.Lighting.Backlight == "off" {
		return protocol.Ambient(off, off)
	}
	l := d.layerLight(d.eng.LayerConfig().Color)
	return protocol.Ambient(l, l)
}

// layerLight is a steady light in a layer's color, or off without one.
func (d *daemon) layerLight(color string) protocol.Light {
	if color == "" {
		return protocol.Light{}
	}
	c, _ := protocol.ParseColor(color)
	return protocol.Light{Effect: 1, Brightness: 0.6 * d.cfg.Lighting.Brightness, Color: c}
}

func (d *daemon) lightsOff() {
	if !d.status.Connected {
		return
	}
	var dark [agents.Keys]protocol.Light
	_ = d.pad.Send(protocol.AgentKeys(dark))
	_ = d.pad.Send(protocol.Ambient(protocol.Light{}, protocol.Light{}))
}

func (d *daemon) checkConfig(logger *log.Logger) {
	st, err := os.Stat(d.cfgPath)
	var mod time.Time
	if err == nil {
		mod = st.ModTime()
	}
	if mod.Equal(d.cfgMod) {
		return
	}
	d.cfgMod = mod
	d.reload(logger)
}

func (d *daemon) reload(logger *log.Logger) error {
	cfg, err := config.Load(d.cfgPath)
	if err != nil {
		d.cfgErr = err.Error()
		logger.Printf("config not reloaded: %v", err)
		return err
	}
	d.cfgErr = ""
	if cfg.Rex != d.cfg.Rex {
		d.rex.SetApp(cfg.Rex.App)
		d.poll.Store(int64(cfg.Rex.Poll.Duration))
		d.restartRex()
	}
	d.cfg = cfg
	d.eng.SetConfig(cfg)
	d.warmKeys()
	d.askTrust(logger)
	d.slots = d.assigner.Assign(d.panes, cfg.Agents)
	d.eng.SetPanes(d.panes, d.slots)
	d.render(true)
	if d.eng.KeysShown() {
		d.onKeys(true) // the bindings it shows may have changed
	}
	if d.status.Firmware != "" && d.status.Connected {
		d.syncPad()
	}
	logger.Printf("config reloaded")
	return nil
}

func (d *daemon) onRequest(r request, logger *log.Logger) {
	switch {
	case r.fw == nil && r.Cmd == "status":
		r.reply <- d.snapshotStatus()
	case r.Cmd == "usage":
		if err := d.usage.Err(); err != nil {
			r.reply <- Report{Error: err.Error()}
			return
		}
		r.reply <- NewReport(d.cfg.Usage.Record, d.eng.Bound(), d.usage, r.Days, time.Now())
	case r.Cmd == "reload":
		if err := d.reload(logger); err != nil {
			r.reply <- map[string]string{"error": err.Error()}
			return
		}
		r.reply <- map[string]string{"ok": "reloaded"}
	case r.input != nil:
		d.onInput(*r.input)
	case r.idle != nil:
		r.idle <- d.eng.NextDeadline().IsZero()
	case r.Cmd == "press":
		d.onPress(r)
	case r.Cmd == "pause":
		d.pause()
		r.reply <- map[string]string{"ok": "paused"}
		go func() { <-r.done; d.requests <- request{resume: true} }()
	case r.resume:
		d.resume()
	case r.probe:
		d.probePad()
	case r.pad != nil:
		d.onPadDone(r.pad)
	case r.padLost != nil:
		d.onPadLost(r.padLost)
	case r.fw != nil:
		d.status.Firmware, d.status.Battery = r.fw.Version, r.fw.Battery
		if d.status.Connected {
			d.syncPad() // the pad answers now; bring its keymap in line
		}
	default:
		if r.reply != nil {
			r.reply <- map[string]string{"error": "unknown command " + r.Cmd}
		}
	}
}

func (d *daemon) serve(ln net.Listener, logger *log.Logger) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				var r request
				if json.Unmarshal(sc.Bytes(), &r) != nil {
					return
				}
				r.reply = make(chan any, 1)
				done := make(chan struct{})
				r.done = done
				d.requests <- r
				out, _ := json.Marshal(<-r.reply)
				if _, err := c.Write(append(out, '\n')); err != nil {
					close(done)
					return
				}
				if r.Cmd == "pause" {
					// Hold the pause until the client hangs up.
					_, _ = c.Read(make([]byte, 1))
					close(done)
					return
				}
			}
		}()
	}
}
