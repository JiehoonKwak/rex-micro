package daemon

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JiehoonKwak/rex-micro/internal/config"
	"github.com/JiehoonKwak/rex-micro/internal/engine"
	"github.com/JiehoonKwak/rex-micro/internal/hid"
	"github.com/JiehoonKwak/rex-micro/internal/micro"
	"github.com/JiehoonKwak/rex-micro/internal/padmap"
	"github.com/JiehoonKwak/rex-micro/internal/protocol"
)

// deafPad takes keymap reads and writes but never confirms a layer notice.
type deafPad struct{}

func (deafPad) ReadFile(string) (string, error)            { return "", nil }
func (deafPad) WriteFile(string, string) error             { return nil }
func (deafPad) Status(time.Duration) (micro.Status, error) { return micro.Status{LayerIndex: 1}, nil }
func (deafPad) FocusApp(string) error                      { return errors.New("no reply") }

func padDaemon(t *testing.T) *daemon {
	t.Helper()
	cfg, err := config.Parse("[pad]\nlayers = \"sync\"\n[[layer]]\nname = \"agents\"\n[[layer]]\nname = \"layout\"\n[[layer]]\nname = \"review\"\n")
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{logger: log.New(testWriter{t}, "", 0), cfg: cfg, padTell: make(chan int, 1), padSeen: make(chan int, 1)}
	d.eng = engine.New(cfg, nil, nil, nil)
	d.eng.OnLayer = d.tellPad
	d.padSynced, d.status.Connected = true, true
	d.updatePadOn()
	return d
}

// The touch sensor picks a layer: the pad reports it (1-based) and the engine
// follows, as if the layer were picked by hand.
func TestTouchSensorPicksTheLayer(t *testing.T) {
	d := padDaemon(t)
	d.onPadLayer(3)
	if got := d.eng.Layer(); got != 2 {
		t.Fatalf("engine layer = %d, want 2 (the pad's third)", got)
	}
	d.onPadLayer(9) // a pad layer rex-micro did not store
	if got := d.eng.Layer(); got != 2 {
		t.Fatalf("an unknown pad layer moved the engine to %d", got)
	}
}

// A layer rex-micro turns on is sent to the pad, and a poll that still shows
// the old layer (the switch is on its way) must not switch the engine back.
func TestLayerSentToThePadIsNotUndoneByAnOldPoll(t *testing.T) {
	d := padDaemon(t)
	d.eng.SelectLayer(1) // e.g. a match rule or the dial
	select {
	case i := <-d.padTell:
		if i != 1 {
			t.Fatalf("told the pad layer %d, want 1", i)
		}
	default:
		t.Fatal("the new layer was not sent to the pad")
	}
	d.onPadLayer(1) // polled before the pad switched
	if got := d.eng.Layer(); got != 1 {
		t.Fatalf("an old poll switched the engine back to %d", got)
	}
	d.padToldAt = time.Now().Add(-2 * padSettle)
	d.onPadLayer(1) // long after: the user touched back to the first layer
	if got := d.eng.Layer(); got != 0 {
		t.Fatalf("engine layer = %d, want 0 after the touch", got)
	}
}

// Two quick touches: the second is a touch too, not a stale poll, or the keys
// would run the previous layer's bindings (review of PR 9).
func TestQuickTouchesFollowTheLastOne(t *testing.T) {
	d := padDaemon(t)
	d.onPadLayer(2)
	d.onPadLayer(3)
	if got := d.eng.Layer(); got != 2 {
		t.Fatalf("engine layer = %d after touching to the third layer, want 2", got)
	}
}

// A touch can fire a waiting tap that switches the layer again: a poll that
// still shows the touched layer must not undo that newer switch.
func TestTouchThatFiresALayerSwitchIsNotUndone(t *testing.T) {
	cfg, err := config.Parse("[pad]\nlayers = \"sync\"\n[[layer]]\nname = \"agents\"\n[layer.keys]\nACT06 = { press = { builtin = \"layer.next\" }, double = { key = \"x\" } }\n[[layer]]\nname = \"layout\"\n[[layer]]\nname = \"review\"\n")
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{logger: log.New(testWriter{t}, "", 0), cfg: cfg, padTell: make(chan int, 1), padSeen: make(chan int, 1)}
	d.eng = engine.New(cfg, nil, nil, nil)
	d.eng.OnLayer = d.tellPad
	d.padSynced, d.status.Connected = true, true
	d.updatePadOn()
	now := time.Now()
	d.eng.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT06", Down: true}, now)
	d.eng.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT06"}, now) // waits for a double
	// Touched to the second layer; the tap's layer.next fires on top.
	d.onPadLayer(2)
	if got := d.eng.Layer(); got != 2 {
		t.Fatalf("engine layer = %d after the touch and the tap, want 2", got)
	}
	d.onPadLayer(2) // polled before the pad showed the third layer
	if got := d.eng.Layer(); got != 2 {
		t.Fatalf("an old poll switched the engine back to %d", got)
	}
}

// A layer the pad never took must not be undone by polls of the layer it still
// shows: rex-micro stops following the pad instead (review of PR 9).
func TestFailedNoticeStopsFollowingThePad(t *testing.T) {
	d := padDaemon(t)
	d.padIO = deafPad{}
	d.requests = make(chan request)
	stop := make(chan struct{})
	defer close(stop)
	go d.padWorker(stop)
	d.eng.SelectLayer(2) // e.g. an app match
	select {
	case r := <-d.requests:
		if r.padLost == nil {
			t.Fatalf("worker sent %+v, want a lost notice", r)
		}
		d.onPadLost(r.padLost)
	case <-time.After(3 * time.Second):
		t.Fatal("the failed notice was not reported")
	}
	d.padToldAt = time.Time{}
	d.onPadLayer(1) // the pad still shows its first layer
	if got := d.eng.Layer(); got != 2 {
		t.Fatalf("a poll undid the app's layer: engine on %d", got)
	}
	if d.padOn.Load() {
		t.Fatal("still polling the pad")
	}
}

// While paused (`rex-micro test`) the pad's layer is neither polled nor followed.
func TestPausedDaemonIgnoresThePadLayer(t *testing.T) {
	d := padDaemon(t)
	d.pauses = 1
	d.updatePadOn()
	d.onPadLayer(2)
	if d.padOn.Load() || d.eng.Layer() != 0 {
		t.Fatalf("paused daemon followed the pad: polling=%v layer=%d", d.padOn.Load(), d.eng.Layer())
	}
}

// recPad records the pad I/O the daemon does through padIO.
type recPad struct {
	mu    sync.Mutex
	calls []string
}

func (p *recPad) add(s string) { p.mu.Lock(); p.calls = append(p.calls, s); p.mu.Unlock() }
func (p *recPad) got() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.calls)
}
func (p *recPad) ReadFile(string) (string, error) { p.add("fs.read"); return "", nil }
func (p *recPad) WriteFile(string, string) error  { p.add("fs.writebin"); return nil }
func (p *recPad) FocusApp(a string) error         { p.add("host.focused_app " + a); return nil }
func (p *recPad) Status(time.Duration) (micro.Status, error) {
	p.add("device.status")
	return micro.Status{Version: "0.6.2", LayerIndex: 1}, nil
}

// While `rex-micro test` (or monitor, lights) holds a pause, the daemon sends
// the pad nothing: no layer notice when the layer changes, no keymap sync on
// a reload or a firmware reply, no device.status when the pad connects. The
// last resume brings the pad back in line with what changed meanwhile.
func TestPausedDaemonLeavesThePad(t *testing.T) {
	text := "[pad]\nlayers = \"sync\"\n[[layer]]\nname = \"base\"\n[[layer]]\nname = \"two\"\n"
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	pad, dev := &recPad{}, &fakeDevice{events: make(chan hid.Event)}
	d := &daemon{logger: log.New(testWriter{t}, "", 0), cfgPath: path, cfg: cfg, padIO: pad, pad: micro.New(dev, micro.Hooks{}),
		padTell: make(chan int, 1), padSeen: make(chan int, 1), padJobs: make(chan padJob, 1),
		requests: make(chan request, 16), keysOut: make(chan string, 1)}
	d.eng = engine.New(cfg, nil, nil, nil)
	d.eng.OnLayer, d.eng.OnKeys = d.onLayer, d.onKeys
	d.padSynced, d.status.Connected, d.status.Firmware = true, true, "0.6.2"
	stop := make(chan struct{})
	defer close(stop)
	go d.padWorker(stop)

	d.onRequest(request{Cmd: "pause", reply: make(chan any, 1), done: make(chan struct{})}, d.logger)
	d.eng.SelectLayer(1) // e.g. the front app or the Rex program
	if err := os.WriteFile(path, []byte(text+"[[layer]]\nname = \"three\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.reload(d.logger); err != nil {
		t.Fatal(err)
	}
	d.onRequest(request{fw: &micro.Status{Version: "0.6.2"}}, d.logger)
	d.onPad(micro.Event{Disconnected: true}, d.logger) // unplugged and back during the test
	d.onPad(micro.Event{Connected: true, Transport: "USB"}, d.logger)
	time.Sleep(600 * time.Millisecond) // past the connect probe's first try (300ms)
	if got := append(pad.got(), dev.sent()...); len(got) > 0 {
		t.Fatalf("paused daemon used the pad: %q", got)
	}

	d.onRequest(request{resume: true}, d.logger)
	tell := "host.focused_app " + padmap.Link(1)
	deadline := time.After(5 * time.Second)
	for !slices.Contains(pad.got(), tell) {
		select {
		case r := <-d.requests: // the probe's reply, then the sync's result
			d.onRequest(r, d.logger)
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatalf("after resume the pad got %q, want a probe, a keymap sync and %q", pad.got(), tell)
		}
	}
	if got := pad.got(); got[0] != "device.status" || !slices.Contains(got, "fs.read") || len(dev.sent()) == 0 {
		t.Fatalf("after resume the pad got %q and %d light messages", got, len(dev.sent()))
	}

	// With nothing else to redo, the resume tells the pad the layer the
	// engine switched to meanwhile.
	d.onRequest(request{Cmd: "pause", reply: make(chan any, 1), done: make(chan struct{})}, d.logger)
	d.eng.SelectLayer(0)
	n := len(pad.got())
	d.onRequest(request{resume: true}, d.logger)
	eventually(t, "the layer told after the resume", func() bool {
		return slices.Contains(pad.got()[n:], "host.focused_app "+padmap.Link(0))
	})
}

type blockedWriter struct {
	*fakeDevice
	once             sync.Once
	writing, release chan struct{}
}

func (w *blockedWriter) Send(frame func(string) [][]byte) error {
	w.once.Do(func() { close(w.writing); <-w.release })
	return w.fakeDevice.Send(frame)
}

type observedProbe struct {
	*micro.Pad
	started chan struct{}
}

func (p *observedProbe) Status(timeout time.Duration) (micro.Status, error) {
	p.started <- struct{}{}
	return p.Pad.Status(timeout)
}

func TestPauseWhileConnectProbeWaitsForWriter(t *testing.T) {
	dev := &blockedWriter{fakeDevice: &fakeDevice{events: make(chan hid.Event)}, writing: make(chan struct{}), release: make(chan struct{})}
	defer close(dev.events)
	stop, done := make(chan struct{}), make(chan struct{})
	defer close(stop)
	defer close(done)
	d := padDaemon(t)
	d.requests, d.stop = make(chan request, 8), stop
	d.pad = micro.New(dev, micro.Hooks{})
	probe := &observedProbe{Pad: d.pad, started: make(chan struct{}, 1)}
	d.padIO = probe
	go d.pad.Send([]byte(`{"m":"first"}`))
	<-dev.writing
	d.probePad()
	<-probe.started // the probe passed its initial pause check

	reply := make(chan any, 1)
	go d.onRequest(request{Cmd: "pause", reply: reply, done: done}, d.logger)
	eventually(t, "pause requested", d.pad.Paused)
	select {
	case <-reply:
		close(dev.release)
		t.Fatal("pause acknowledged before the previous message finished")
	default:
	}
	close(dev.release)
	<-reply
	eventually(t, "probe sent or deferred", func() bool { return len(dev.sent()) > 1 || len(d.requests) > 0 })
	if got := dev.sent(); len(got) != 1 {
		t.Fatalf("probe slipped through the pause: %v", got)
	}
	d.onRequest(<-d.requests, d.logger)
	d.pause()
	d.resume() // one client still owns the pad
	d.lightsOff()
	if got := dev.sent(); len(got) != 1 {
		t.Fatalf("a nested pause let the daemon write: %v", got)
	}
	d.resume()
	eventually(t, "probe after the last resume", func() bool {
		return strings.Contains(strings.Join(dev.sent(), " "), "device.status")
	})
}

// A pause that arrives while the connect probe waits out its first delay
// holds the probe too: it asks the pad only after the last resume.
func TestPauseHoldsAConnectProbeAlreadyWaiting(t *testing.T) {
	cfg, _ := config.Parse("")
	pad := &recPad{}
	d := &daemon{logger: log.New(testWriter{t}, "", 0), cfg: cfg, padIO: pad, pad: micro.New(&fakeDevice{events: make(chan hid.Event)}, micro.Hooks{}),
		padTell: make(chan int, 1), padJobs: make(chan padJob, 1), requests: make(chan request, 16)}
	d.eng = engine.New(cfg, nil, nil, nil)
	d.onPad(micro.Event{Connected: true, Transport: "USB"}, d.logger)
	d.onRequest(request{Cmd: "pause", reply: make(chan any, 1), done: make(chan struct{})}, d.logger)
	// handle serves the daemon's requests until done reports true or the
	// duration ends.
	handle := func(d0 time.Duration, done func() bool) {
		until := time.Now().Add(d0)
		for time.Now().Before(until) && !done() {
			select {
			case r := <-d.requests:
				d.onRequest(r, d.logger)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	handle(600*time.Millisecond, func() bool { return false }) // past the probe's first try (300ms)
	if got := pad.got(); len(got) > 0 {
		t.Fatalf("the probe asked the paused pad: %q", got)
	}
	d.onRequest(request{resume: true}, d.logger)
	handle(3*time.Second, func() bool { return d.status.Firmware != "" })
	if !slices.Contains(pad.got(), "device.status") || d.status.Firmware != "0.6.2" {
		t.Fatalf("after resume the pad got %q, firmware %q", pad.got(), d.status.Firmware)
	}
}
