package engine

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JiehoonKwak/rex-micro/internal/agents"
	"github.com/JiehoonKwak/rex-micro/internal/config"
	"github.com/JiehoonKwak/rex-micro/internal/protocol"
	"github.com/JiehoonKwak/rex-micro/internal/rex"
)

type recorder struct {
	calls []string
	ctx   string   // app/program of the last shortcut
	env   []string // of the last shell command
}

func (r *recorder) Show(p rex.Pane, zoom bool) error {
	call := fmt.Sprintf("show %s zoom=%v", p.Block, zoom)
	if p.Window != "" {
		call += " in " + p.Window
	}
	r.calls = append(r.calls, call)
	return nil
}
func (r *recorder) Perform(a string, args map[string]string) error {
	r.calls = append(r.calls, fmt.Sprintf("perform %s %v", a, args))
	return nil
}
func (r *recorder) SendKeys(p rex.Pane, k []string) error {
	r.calls = append(r.calls, fmt.Sprintf("keys %q %s", p.Block, strings.Join(k, ","))+on(p))
	return nil
}
func (r *recorder) SendText(p rex.Pane, t string, submit bool) error {
	call := fmt.Sprintf("text %q %q", p.Block, t)
	if submit {
		call += " submit"
	}
	r.calls = append(r.calls, call+on(p))
	return nil
}

// on names the host of a pane on another server.
func on(p rex.Pane) string {
	if p.Host == "" {
		return ""
	}
	return " on " + p.Host
}
func (r *recorder) CLI(a []string) error {
	r.calls = append(r.calls, "cli "+strings.Join(a, " "))
	return nil
}
func (r *recorder) Shell(c string, _ bool, env []string) error {
	r.calls, r.env = append(r.calls, "shell "+c), env
	return nil
}
func (r *recorder) Shortcut(c, app, program string) error {
	r.calls, r.ctx = append(r.calls, "shortcut "+c), app+"/"+program
	return nil
}

func (r *recorder) HoldShortcut(c string, down bool) error {
	r.calls = append(r.calls, fmt.Sprintf("hold %s down=%v", c, down))
	return nil
}

func setup(t *testing.T, extra string) (*Engine, *recorder) {
	t.Helper()
	cfg, err := config.Parse(extra)
	if err != nil {
		t.Fatal(err)
	}
	r := &recorder{}
	e := New(cfg, r, nil, t.Logf)
	return e, r
}

var t0 = time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)

func press(e *Engine, key string, at time.Time) {
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: key, Down: true}, at)
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: key, Down: false}, at.Add(30*time.Millisecond))
}

func want(t *testing.T, r *recorder, calls ...string) {
	t.Helper()
	if calls == nil {
		calls = []string{}
	}
	got := r.calls
	if got == nil {
		got = []string{}
	}
	if !reflect.DeepEqual(got, calls) {
		t.Fatalf("calls:\n got  %q\n want %q", got, calls)
	}
	r.calls = nil
}

func TestDefaultLayerOne(t *testing.T) {
	e, r := setup(t, "")
	press(e, "ACT07", t0)
	want(t, r, `keys "" enter`)
	press(e, "ACT08", t0)
	want(t, r, `keys "" escape`)
	press(e, "ACT06", t0)
	want(t, r, "perform pane.zoom map[]")
	e.Input(protocol.Input{Kind: protocol.InputDial, Key: "ENC_CW"}, t0)
	want(t, r, `keys "" page_down`)
}

func TestWideKeyFiresOnce(t *testing.T) {
	e, r := setup(t, "[[layer]]\nname = \"a\"\n[layer.keys]\nMIC = { down = { shell = \"start\" }, up = { shell = \"stop\" } }\n")
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT10", Down: true}, t0)
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT11", Down: true}, t0)
	want(t, r, "shell start")
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT11", Down: false}, t0)
	want(t, r)
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT10", Down: false}, t0)
	want(t, r, "shell stop")
}

func TestAgentKeysShowSlotAndDoubleZooms(t *testing.T) {
	e, r := setup(t, "")
	panes := []rex.Pane{
		{Block: "b1", App: "claude-code", State: "working", SessionIndex: 1},
		{Block: "b2", App: "codex", State: "blocked", SessionIndex: 2},
	}
	var a agents.Assigner
	e.SetPanes(panes, a.Assign(panes, e.cfg.Agents))

	// The show fires as the key goes down: a double only adds the zoom, so
	// there is nothing to wait for.
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "AG01", Down: true}, t0)
	want(t, r, "show b2 zoom=false")
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "AG01", Down: false}, t0.Add(30*time.Millisecond))
	e.Advance(t0.Add(400 * time.Millisecond))
	want(t, r) // shown once

	press(e, "AG00", t0)
	want(t, r, "show b1 zoom=false")
	press(e, "AG00", t0.Add(150*time.Millisecond))
	want(t, r, "show b1 zoom=true")
	e.Advance(t0.Add(time.Second))
	want(t, r) // the double consumed the first tap

	// A double that does not just add to the press still waits for it.
	e3, r3 := setup(t, "[[layer]]\nname = \"a\"\n[layer.keys]\nAG00 = { press = { builtin = \"agent.show\" }, double = { builtin = \"agent.attention\" } }\n")
	e3.SetPanes(panes, a.Assign(panes, e3.cfg.Agents))
	press(e3, "AG00", t0)
	want(t, r3)
	e3.Advance(t0.Add(400 * time.Millisecond))
	want(t, r3, "show b1 zoom=false")

	// target = "agent" now follows the last shown agent, b1.
	e2, r2 := setup(t, "[[layer]]\nname = \"a\"\n[layer.keys]\nACT07 = { key = \"y\", target = \"agent\" }\n")
	e2.SetPanes(panes, a.Assign(panes, e2.cfg.Agents))
	press(e2, "ACT07", t0)
	want(t, r2, `keys "b2" y`) // nothing selected yet: most urgent (blocked) agent
	e2.selected = "b1"
	press(e2, "ACT07", t0)
	want(t, r2, `keys "b1" y`)
}

// The early show must not cost the double: the show can turn on a layer (the
// program it brings into view), and the second tap still zooms the pane the
// first showed. Keys whose other gestures would act on the selected agent,
// and keys other than Agent Keys, wait as before; a tap whose window passed
// before its timer ran is no double.
func TestEagerShowKeepsItsDouble(t *testing.T) {
	panes := []rex.Pane{
		{Block: "b1", App: "claude-code", State: "working", SessionIndex: 1},
		{Block: "b2", App: "codex", State: "blocked", SessionIndex: 2},
	}
	e, r := setup(t, "[[layer]]\nname = \"base\"\n[[layer]]\nname = \"claude\"\nmatch = { program = \"claude\" }\n")
	var a agents.Assigner
	slots := a.Assign(panes, e.cfg.Agents)
	e.SetPanes(panes, slots)
	press(e, "AG00", t0)
	want(t, r, "show b1 zoom=false")
	e.SetContext("Rex", "claude") // the show brought claude into view
	if e.Layer() != 1 {
		t.Fatalf("layer %d, want the claude layer", e.Layer())
	}
	press(e, "AG00", t0.Add(150*time.Millisecond))
	want(t, r, "show b1 zoom=true")
	// The layer can change at any point of the gesture. A layer that still
	// has the key show and zoom lets the double zoom; one that rebinds the
	// key takes every later tap, while a press already down finishes with
	// the binding it began with.
	same := "[[layer]]\nname = \"base\"\n[[layer]]\nname = \"claude\"\nmatch = { program = \"claude\" }\n"
	rebound := same + "[layer.keys]\nAG00 = { key = \"y\" }\n"
	down := func(e *Engine, at time.Duration) {
		e.Input(protocol.Input{Kind: protocol.InputKey, Key: "AG00", Down: true}, t0.Add(at))
	}
	up := func(e *Engine, at time.Duration) {
		e.Input(protocol.Input{Kind: protocol.InputKey, Key: "AG00"}, t0.Add(at))
	}
	ms := time.Millisecond
	for _, c := range []struct {
		name, cfg string
		steps     func(e *Engine, sw func())
		want      []string
	}{
		{"same layer, switch before the first release", same, func(e *Engine, sw func()) {
			down(e, 0)
			sw()
			up(e, 30*ms)
			down(e, 150*ms)
			up(e, 180*ms)
		}, []string{"show b1 zoom=false", "show b1 zoom=true"}},
		{"rebound, switch before the first release", rebound, func(e *Engine, sw func()) {
			down(e, 0)
			sw()
			up(e, 30*ms)
			down(e, 150*ms)
			up(e, 180*ms)
		}, []string{"show b1 zoom=false", `keys "" y`}},
		{"rebound, switch between the taps", rebound, func(e *Engine, sw func()) {
			down(e, 0)
			up(e, 30*ms)
			sw()
			down(e, 150*ms)
			up(e, 180*ms)
		}, []string{"show b1 zoom=false", `keys "" y`}},
		{"rebound, switch during the second press", rebound, func(e *Engine, sw func()) {
			down(e, 0)
			up(e, 30*ms)
			down(e, 150*ms)
			sw()
			up(e, 180*ms)
			down(e, 300*ms)
			up(e, 330*ms)
		}, []string{"show b1 zoom=false", "show b1 zoom=true", `keys "" y`}},
	} {
		e, r := setup(t, c.cfg)
		e.SetPanes(panes, slots)
		c.steps(e, func() { e.SetContext("Rex", "claude") })
		e.Advance(t0.Add(time.Second))
		if !slices.Equal(r.calls, c.want) {
			t.Errorf("%s: calls %q, want %q", c.name, r.calls, c.want)
		}
	}

	// Any key, not only an Agent Key, finishes a double it is in the middle
	// of with the binding it began with.
	e, r = setup(t, "[[layer]]\nname = \"base\"\n[layer.keys]\nACT06 = { press = { key = \"a\" }, double = { key = \"b\" } }\n[[layer]]\nname = \"claude\"\nmatch = { program = \"claude\" }\n[layer.keys]\nACT06 = { key = \"y\" }\n")
	act := func(downKey bool, at time.Duration) {
		e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT06", Down: downKey}, t0.Add(at))
	}
	act(true, 0)
	act(false, 30*ms)
	act(true, 150*ms)
	e.SetContext("Rex", "claude")
	act(false, 180*ms)
	e.Advance(t0.Add(time.Second))
	want(t, r, `keys "" b`)

	e, r = setup(t, "")
	e.SetPanes(panes, slots)
	press(e, "AG00", t0)
	press(e, "AG00", t0.Add(400*time.Millisecond)) // no timer ran in between
	want(t, r, "show b1 zoom=false", "show b1 zoom=false")

	for _, keys := range []string{
		`ACT06 = { press = { builtin = "agent.show" }, double = { builtin = "agent.show_zoom" } }`,
		`AG00 = { down = { key = "y", target = "agent" }, press = { builtin = "agent.show" }, double = { builtin = "agent.show_zoom" } }`,
	} {
		e, r = setup(t, "[[layer]]\nname = \"a\"\n[layer.keys]\n"+keys+"\n")
		e.SetPanes(panes, slots)
		key := keys[:5]
		if key[4] == ' ' {
			key = key[:4]
		}
		e.Input(protocol.Input{Kind: protocol.InputKey, Key: key, Down: true}, t0)
		e.Input(protocol.Input{Kind: protocol.InputKey, Key: key, Down: false}, t0.Add(30*time.Millisecond))
		for _, c := range r.calls {
			if strings.HasPrefix(c, "show") {
				t.Fatalf("%s showed before the double window passed: %v", key, r.calls)
			}
		}
	}
}

// A refresh that reorders the keys while a press waits for a possible double
// must not send that press, or its double, to another pane.
func TestAgentKeyKeepsThePaneItWasPressedOn(t *testing.T) {
	e, r := setup(t, "[agents]\norder = \"priority\"\n")
	var a agents.Assigner
	before := []rex.Pane{{Block: "A", App: "claude-code", State: "working", SessionIndex: 1}}
	after := append([]rex.Pane{{Block: "B", App: "codex", State: "blocked", SessionIndex: 1}}, before...)

	e.SetPanes(before, a.Assign(before, e.cfg.Agents))
	press(e, "AG00", t0)
	want(t, r, "show A zoom=false")
	e.SetPanes(after, a.Assign(after, e.cfg.Agents)) // B takes AG00
	press(e, "AG00", t0.Add(150*time.Millisecond))
	want(t, r, "show A zoom=true")

	// A press that waits (its double is not just a zoom): the pane moves to
	// another window meanwhile, so show it where it is now.
	e, r = setup(t, "[agents]\npress = \"show_zoom\"\ndouble = \"show\"\n")
	a = agents.Assigner{}
	inW1 := []rex.Pane{{Block: "A", Window: "W1", App: "claude-code", State: "working", SessionIndex: 1}}
	inW2 := []rex.Pane{{Block: "A", Window: "W2", App: "claude-code", State: "working", SessionIndex: 1}}
	e.SetPanes(inW1, a.Assign(inW1, e.cfg.Agents))
	press(e, "AG00", t0)
	e.SetPanes(inW2, a.Assign(inW2, e.cfg.Agents))
	e.Advance(t0.Add(400 * time.Millisecond))
	want(t, r, "show A zoom=true in W2")
}

func TestHoldSuppressesPress(t *testing.T) {
	e, r := setup(t, "[[layer]]\nname = \"a\"\n[layer.keys]\nACT06 = { press = { shell = \"p\" }, hold = { shell = \"h\" } }\n")
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT06", Down: true}, t0)
	e.Advance(t0.Add(600 * time.Millisecond))
	want(t, r, "shell h")
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT06", Down: false}, t0.Add(700*time.Millisecond))
	want(t, r)
	press(e, "ACT06", t0.Add(2*time.Second))
	want(t, r, "shell p")
}

func TestLayersFallThroughAndCycle(t *testing.T) {
	cfg := "[[layer]]\nname = \"agents\"\n[layer.keys]\nACT08 = { key = \"escape\" }\nENC_CLK = { builtin = \"layer.next\" }\n" + "\n[[layer]]\nname = \"tools\"\ncolor = \"#00FFFF\"\n[layer.keys]\nACT07 = { rex = [\"run\", \"--\", \"lazygit\"] }\n"
	e, r := setup(t, cfg)
	var changed []int
	e.OnLayer = func(i int) { changed = append(changed, i) }
	press(e, "ENC_CLK", t0)
	if e.Layer() != 1 || !reflect.DeepEqual(changed, []int{1}) {
		t.Fatalf("layer = %d, changed = %v", e.Layer(), changed)
	}
	press(e, "ACT07", t0)
	want(t, r, "cli run -- lazygit")
	press(e, "ACT08", t0) // not in tools: falls through to the base layer
	want(t, r, `keys "" escape`)
	press(e, "ENC_CLK", t0) // ENC_CLK falls through too, wrapping to layer 1
	if e.Layer() != 0 {
		t.Fatalf("layer = %d after wrap", e.Layer())
	}
}

func TestStickFiresOncePerPush(t *testing.T) {
	e, r := setup(t, "")
	for _, d := range []float64{0.3, 0.7, 0.9, 0.8} {
		e.Input(protocol.Input{Kind: protocol.InputStick, Angle: 0.01, Dist: d}, t0)
	}
	want(t, r, "perform pane.focus.right map[]")
	e.Input(protocol.Input{Kind: protocol.InputStick, Angle: 0, Dist: 0}, t0)
	e.Input(protocol.Input{Kind: protocol.InputStick, Angle: 0.23, Dist: 1}, t0)
	want(t, r, "perform pane.focus.down map[]")
}

func TestDirection(t *testing.T) {
	// Recorded on hardware: up 0.77, right 0.01, down 0.23, left 0.49.
	cases := map[float64]string{0.77: "UP", 0.75: "UP", 0.01: "RIGHT", 0.97: "RIGHT", 0.23: "DOWN", 0.49: "LEFT", 0.6: "LEFT"}
	for a, w := range cases {
		if got := Direction(a, 0); got != w {
			t.Errorf("Direction(%v) = %s, want %s", a, got, w)
		}
	}
	if got := Direction(0.75, 0.25); got != "RIGHT" {
		t.Errorf("offset: got %s", got)
	}
	for _, off := range []float64{-1.5, -0.25, 1} { // never panics on odd offsets
		_ = Direction(0.77, off)
	}
}

func TestAgentTargetWithoutAgentIsSkipped(t *testing.T) {
	e, r := setup(t, "[[layer]]\nname = \"a\"\n[layer.keys]\nACT07 = { key = \"enter\", target = \"agent\" }\nACT08 = { text = \"go\" }\n")
	e.SetPanes([]rex.Pane{{Block: "shell"}}, [agents.Keys]agents.Slot{})
	press(e, "ACT07", t0)
	press(e, "ACT08", t0)
	want(t, r) // never falls back to whatever pane is focused
}

func TestTextBindingPassesSubmitFlag(t *testing.T) {
	e, r := setup(t, "[[layer]]\nname = \"a\"\n[layer.keys]\nACT07 = { text = \"continue\" }\nACT08 = { text = \"-go\", submit = true }\n")
	p := rex.Pane{Host: "M1", Block: "b1", App: "claude-code", State: "blocked"}
	e.SetPanes([]rex.Pane{p}, [agents.Keys]agents.Slot{{Pane: &p, State: "blocked"}})
	press(e, "ACT07", t0)
	press(e, "ACT08", t0.Add(time.Second))
	want(t, r, `text "b1" "continue" on M1`, `text "b1" "-go" submit on M1`)
}

func TestPushToTalkSurvivesLayerChangeAndReset(t *testing.T) {
	cfg := "[[layer]]\nname = \"a\"\n[layer.keys]\nMIC = { down = { shell = \"start\" }, up = { shell = \"stop\" } }\nACT06 = { builtin = \"layer.next\" }\n[[layer]]\nname = \"b\"\n[layer.keys]\nMIC = { builtin = \"none\" }\n"
	e, r := setup(t, cfg)
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT10", Down: true}, t0)
	press(e, "ACT06", t0) // switch layers while MIC is held
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT10", Down: false}, t0)
	want(t, r, "shell start", "shell stop")

	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT10", Down: true}, t0) // layer b: MIC does nothing
	e.Reset()
	want(t, r)
	press(e, "ACT06", t0) // layer b has no ACT06: falls through to a's layer.next, back to a
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT10", Down: true}, t0)
	e.Reset() // pad unplugged mid-dictation: the up action still runs
	want(t, r, "shell start", "shell stop")
	press(e, "ACT07", t0) // and keys work again afterwards
}

const appLayers = `
[[layer]]
name = "base"
color = "#8B5CF6"
[layer.keys]
ACT07 = { key = "enter" }
ENC_CLK = { builtin = "layer.next" }
ENC_CW = { key = "page_down" }

[[layer]]
name = "browser"
color = "#22C55E"
match = { app = "Google Chrome" }
[layer.keys]
ENC_CW = { shortcut = "cmd+shift+]" }
AG00 = { shortcut = "cmd+t" }

[[layer]]
name = "git"
match = { program = "lazygit" }
[layer.keys]
ENC_CW = { key = "j" }

[[layer]]
name = "spare"
`

func dial(e *Engine) {
	e.Input(protocol.Input{Kind: protocol.InputDial, Key: "ENC_CW"}, t0)
}

func layerName(e *Engine) string { return e.LayerConfig().Name }

func TestFrontAppPicksLayer(t *testing.T) {
	e, r := setup(t, appLayers)
	e.SetContext("Google Chrome", "")
	if layerName(e) != "browser" {
		t.Fatalf("layer = %s", layerName(e))
	}
	dial(e)
	want(t, r, "shortcut cmd+shift+]")
	press(e, "ACT07", t0) // unbound in browser: falls through to the base
	want(t, r, `keys "" enter`)

	e.SetContext("Rex Beta", "zsh")
	if layerName(e) != "base" {
		t.Fatalf("back in Rex: layer = %s", layerName(e))
	}
	e.SetContext("Rex Beta", "lazygit") // program rules apply inside Rex
	dial(e)
	want(t, r, `keys "" j`)
	e.SetContext("Google Chrome", "lazygit") // ...and only there
	if layerName(e) != "browser" {
		t.Fatalf("layer = %s", layerName(e))
	}
}

func TestManualLayerHoldsUntilContextCallsForAnother(t *testing.T) {
	e, _ := setup(t, appLayers)
	e.SetContext("Rex", "zsh")
	press(e, "ENC_CLK", t0) // by hand: base -> browser
	press(e, "ENC_CLK", t0) // -> git
	press(e, "ENC_CLK", t0) // -> spare
	if layerName(e) != "spare" {
		t.Fatalf("layer = %s", layerName(e))
	}
	e.SetContext("Rex", "zsh") // another shell pane: same context
	e.SetContext("", "")       // nothing in front
	cfg, _ := config.Parse(appLayers)
	e.SetConfig(cfg) // an edit and reload
	if layerName(e) != "spare" {
		t.Fatalf("manual layer lost: %s", layerName(e))
	}
	e.SetContext("Google Chrome", "")
	e.SetContext("Rex", "zsh")
	if layerName(e) != "base" {
		t.Fatalf("returning to Rex: layer = %s", layerName(e))
	}
}

func TestReturningToRexRestoresBaseWithoutRules(t *testing.T) {
	e, _ := setup(t, "[[layer]]\nname = \"a\"\n[layer.keys]\nENC_CLK = { builtin = \"layer.next\" }\n[[layer]]\nname = \"b\"\n")
	e.SetContext("Rex", "zsh")
	press(e, "ENC_CLK", t0)
	e.SetContext("Rex Beta", "zsh") // same app, same program
	if layerName(e) != "b" {
		t.Fatalf("manual layer lost: %s", layerName(e))
	}
	e.SetContext("Rex", "claude") // another program
	if layerName(e) != "a" {
		t.Fatalf("new program: layer = %s", layerName(e))
	}
	press(e, "ENC_CLK", t0)
	e.SetContext("Google Chrome", "")
	e.SetContext("Rex", "claude")
	if layerName(e) != "a" {
		t.Fatalf("back in Rex: layer = %s", layerName(e))
	}
}

func TestLayerRebindsAgentKey(t *testing.T) {
	panes := []rex.Pane{{Block: "b1", App: "claude-code", State: "working", SessionIndex: 1}}
	var a agents.Assigner
	e, r := setup(t, appLayers)
	e.SetPanes(panes, a.Assign(panes, e.cfg.Agents))
	if _, ok := e.Rebound(0); ok {
		t.Fatal("AG00 rebound in the base layer")
	}
	e.SetContext("Google Chrome", "")
	press(e, "AG00", t0)
	want(t, r, "shortcut cmd+t")
	if c, ok := e.Rebound(0); !ok || c != "#22C55E" {
		t.Fatalf("Rebound(0) = %q, %v", c, ok)
	}
	if _, ok := e.Rebound(1); ok {
		t.Fatal("AG01 has no binding but reports rebound")
	}

	// agents.always keeps every Agent Key on its agent.
	e, r = setup(t, "[agents]\nalways = true\n"+appLayers)
	e.SetPanes(panes, a.Assign(panes, e.cfg.Agents))
	e.SetContext("Google Chrome", "")
	press(e, "AG00", t0)
	e.Advance(t0.Add(time.Second))
	want(t, r, "show b1 zoom=false")
	if _, ok := e.Rebound(0); ok {
		t.Fatal("rebound despite agents.always")
	}
}

func TestProgramRuleBeatsAppRule(t *testing.T) {
	e, _ := setup(t, `
[[layer]]
name = "base"
[[layer]]
name = "rex"
match = { app = "Rex" }
[[layer]]
name = "git"
match = { program = "lazygit" }
`)
	e.SetContext("Rex Beta", "lazygit")
	if layerName(e) != "git" {
		t.Fatalf("layer = %s", layerName(e))
	}
	e.SetContext("Rex Beta", "zsh")
	if layerName(e) != "rex" {
		t.Fatalf("layer = %s", layerName(e))
	}
}

func TestReloadFindsActiveLayerByName(t *testing.T) {
	text := "[[layer]]\nname = \"base\"\n[[layer]]\nname = \"unused\"\n[[layer]]\nname = \"browser\"\nmatch = { app = \"Google Chrome\" }\n"
	e, _ := setup(t, text)
	e.SetContext("Google Chrome", "")
	cfg, _ := config.Parse(strings.Replace(text, "[[layer]]\nname = \"unused\"\n", "", 1))
	e.SetConfig(cfg) // the editor deleted an earlier layer
	e.SetContext("Google Chrome", "")
	if layerName(e) != "browser" {
		t.Fatalf("layer = %s", layerName(e))
	}
	cfg, _ = config.Parse("[[layer]]\nname = \"base\"\n[[layer]]\nname = \"web\"\nmatch = { app = \"Google Chrome\" }\n")
	e.SetConfig(cfg) // the active layer was renamed: the context picks again
	if layerName(e) != "web" {
		t.Fatalf("after rename: layer = %s", layerName(e))
	}
}

func TestShortcutCarriesItsContext(t *testing.T) {
	e, r := setup(t, "[[layer]]\nname = \"base\"\n[layer.keys]\nACT06 = { shortcut = \"cmd+w\" }\n")
	e.SetContext("Rex Beta", "lazygit")
	press(e, "ACT06", t0)
	if r.ctx != "Rex Beta/lazygit" {
		t.Fatalf("ctx = %q", r.ctx)
	}
}

func TestHeldShortcutKeepsTheContextItWasPressedIn(t *testing.T) {
	e, r := setup(t, "[[layer]]\nname = \"base\"\n[layer.keys]\nACT06 = { press = { shortcut = \"cmd+w\" }, hold = { builtin = \"none\" } }\n")
	e.SetContext("Google Chrome", "")
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT06", Down: true}, t0)
	e.SetContext("TextEdit", "")
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT06", Down: false}, t0.Add(100*time.Millisecond))
	want(t, r, "shortcut cmd+w")
	if r.ctx != "Google Chrome/" {
		t.Fatalf("ctx = %q; the guard must check the app it was pressed in", r.ctx)
	}
}

// skipper is a recorder whose shortcuts report ErrSkipped while skip is set.
type skipper struct {
	recorder
	skip bool
}

func (s *skipper) Shortcut(c, app, program string) error {
	s.recorder.Shortcut(c, app, program)
	if s.skip {
		return ErrSkipped
	}
	return nil
}

const toggleMIC = "[[layer]]\nname = \"base\"\n[layer.keys]\nMIC = { down = { shortcut = \"right_option\" }, up = { shortcut = \"right_option\" } }\n"

func micDown(e *Engine) {
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT10", Down: true}, t0)
}
func micUp(e *Engine) {
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT10", Down: false}, t0.Add(time.Second))
}

func TestToggleReleaseFollowsItsPress(t *testing.T) {
	cfg, err := config.Parse(toggleMIC)
	if err != nil {
		t.Fatal(err)
	}
	var queue []func()
	var essential []bool
	run := func(f func(), ess bool) { queue = append(queue, f); essential = append(essential, ess) }

	// The press ran: the release always goes out, even after focus moved.
	s := &skipper{}
	e := New(cfg, s, run, t.Logf)
	e.SetContext("Rex", "zsh")
	micDown(e)
	e.SetContext("Google Chrome", "")
	micUp(e)
	for _, f := range queue {
		f()
	}
	if len(s.calls) != 2 || s.ctx != "/" || !essential[1] {
		t.Fatalf("calls %q ctx %q essential %v", s.calls, s.ctx, essential)
	}

	// Shutdown dropped the press: the release must not toggle on its own.
	queue, essential = nil, nil
	s = &skipper{}
	e = New(cfg, s, run, t.Logf)
	e.SetContext("Rex", "zsh")
	micDown(e)
	micUp(e)
	queue[1]() // only the essential release runs
	if len(s.calls) != 0 {
		t.Fatalf("release ran without its press: %q", s.calls)
	}

	// The press was skipped (its app left the front): skip the release too.
	queue = nil
	s = &skipper{skip: true}
	e = New(cfg, s, run, t.Logf)
	e.SetContext("Rex", "zsh")
	micDown(e)
	micUp(e)
	queue[0]()
	s.skip = false
	queue[1]()
	if len(s.calls) != 1 {
		t.Fatalf("calls %q", s.calls)
	}
}

func TestImmediateReleaseAfterQueuedShortcut(t *testing.T) {
	for _, up := range []string{"layer.next", "keys.show"} {
		cfg, err := config.Parse("[[layer]]\nname = \"base\"\n[layer.keys]\nMIC = { down = { shortcut = \"right_option\" }, up = { builtin = \"" + up + "\" } }\n[[layer]]\nname = \"two\"\n")
		if err != nil {
			t.Fatal(err)
		}
		for _, skip := range []bool{true, false} {
			var runDown func()
			e := New(cfg, &skipper{skip: skip}, func(f func(), _ bool) { runDown = f }, t.Logf)
			micDown(e)
			runDown() // the worker knows the result before the key is released
			micUp(e)
			if (e.Layer() == 1) != (up == "layer.next" && !skip) || e.KeysShown() != (up == "keys.show" && !skip) {
				t.Errorf("up %s, skipped %v: layer %d, keys shown %v", up, skip, e.Layer(), e.KeysShown())
			}
		}
	}
}

func TestUnrelatedUpShortcutKeepsFocusCheck(t *testing.T) {
	e, r := setup(t, "[[layer]]\nname = \"base\"\n[layer.keys]\nACT06 = { down = { shortcut = \"cmd+l\" }, up = { shortcut = \"cmd+w\" } }\n")
	e.SetContext("Google Chrome", "")
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT06", Down: true}, t0)
	e.SetContext("TextEdit", "")
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT06", Down: false}, t0.Add(time.Second))
	if r.ctx != "Google Chrome/" {
		t.Fatalf("cmd+w ctx = %q; only a toggle's second tap may skip the focus check", r.ctx)
	}
}

// blocker is a recorder whose shell commands wait until release closes.
type blocker struct {
	recorder
	began, release chan struct{}
}

func (b *blocker) Shell(c string, d bool, env []string) error {
	if c == "slow" {
		close(b.began)
		<-b.release
	}
	return b.recorder.Shell(c, d, env)
}

func TestReleaseRunsBesideADownStillRunning(t *testing.T) {
	cfg, err := config.Parse("[[layer]]\nname = \"base\"\n[layer.keys]\nMIC = { down = { shell = \"slow\" }, up = { shell = \"mic-off\" } }\n")
	if err != nil {
		t.Fatal(err)
	}
	var queue []func()
	b := &blocker{began: make(chan struct{}), release: make(chan struct{})}
	e := New(cfg, b, func(f func(), _ bool) { queue = append(queue, f) }, t.Logf)
	micDown(e)
	micUp(e)
	done := make(chan struct{})
	go func() { queue[0](); close(done) }()
	<-b.began
	queue[1]() // shutdown runs the release while the down still runs
	close(b.release)
	<-done
	if !strings.Contains(strings.Join(b.calls, ","), "shell mic-off") {
		t.Fatalf("calls %q", b.calls)
	}
}

func TestHeldShortcutFollowsThePadKey(t *testing.T) {
	cfg, err := config.Parse("[[layer]]\nname = \"base\"\n[layer.keys]\nMIC = { shortcut = \"right_option\", held = true }\nACT06 = { shell = \"sleep 3\" }\n")
	if err != nil {
		t.Fatal(err)
	}
	r := &recorder{}
	var queued int
	e := New(cfg, r, func(func(), bool) { queued++ }, t.Logf) // a worker stuck on a slow action
	e.SetContext("Rex", "zsh")
	press(e, "ACT06", t0)
	micDown(e)
	want(t, r, "hold right_option down=true") // not behind the queued shell
	e.SetContext("Google Chrome", "")
	micUp(e)
	want(t, r, "hold right_option down=false")
	if queued != 1 {
		t.Fatalf("queued %d effects; held edges must not queue", queued)
	}
}

// A shell binding learns its key, gesture and layer, and the selected agent
// as it was when the key was pressed (the agent a key with target = "agent"
// would reach), not when the queued command finally runs.
func TestShellEnvNamesTheSelectedAgentAsPressed(t *testing.T) {
	cfg, err := config.Parse("[[layer]]\nname = \"base\"\n[layer.keys]\nACT09 = { shell = \"answer\" }\nACT12 = { key = \"y\", target = \"agent\" }\n")
	if err != nil {
		t.Fatal(err)
	}
	var queue []func()
	r := &recorder{}
	e := New(cfg, r, func(f func(), _ bool) { queue = append(queue, f) }, t.Logf)
	panes := []rex.Pane{
		{Block: "b1", Session: "s1", Window: "w1", Host: "BV", App: "codex", State: "blocked", Kind: "question", Msg: "Deploy now?", Label: "api", SessionLabel: "ops"},
		{Block: "b2", Session: "s2", App: "claude-code", State: "working"},
	}
	var a agents.Assigner
	e.SetPanes(panes, a.Assign(panes, e.cfg.Agents))
	press(e, "ACT12", t0)
	press(e, "ACT09", t0)
	e.selected = "b2" // another agent is shown before the queued command runs
	for _, f := range queue {
		f()
	}
	if r.calls[0] != `keys "b1" y on BV` { // on the host the pane was on
		t.Fatalf("the agent target went to %q", r.calls[0])
	}
	got := strings.Join(r.env, "\n")
	for _, kv := range []string{
		"REX_MICRO_KEY=ACT09", "REX_MICRO_GESTURE=press", "REX_MICRO_LAYER=base",
		"REX_MICRO_AGENT_BLOCK=b1", "REX_MICRO_AGENT_SESSION=s1", "REX_MICRO_AGENT_WINDOW=w1",
		"REX_MICRO_AGENT_HOST=BV", "REX_MICRO_AGENT_APP=codex", "REX_MICRO_AGENT_STATE=blocked",
		"REX_MICRO_AGENT_KIND=question", "REX_MICRO_AGENT_MSG=Deploy now?",
		"REX_MICRO_AGENT_LABEL=api", "REX_MICRO_AGENT_SESSION_LABEL=ops",
	} {
		if !strings.Contains("\n"+got+"\n", "\n"+kv+"\n") {
			t.Errorf("missing %s in\n%s", kv, got)
		}
	}
}

// With no agent pane, the agent names are absent, not empty, so a script can
// test for them with ${REX_MICRO_AGENT_BLOCK:?}.
func TestShellEnvWithoutAnAgent(t *testing.T) {
	e, r := setup(t, "[[layer]]\nname = \"base\"\n[layer.keys]\nACT09 = { shell = \"answer\" }\n")
	e.SetPanes([]rex.Pane{{Block: "shell"}}, [agents.Keys]agents.Slot{})
	press(e, "ACT09", t0)
	want(t, r, "shell answer")
	if got := strings.Join(r.env, " "); strings.Contains(got, "REX_MICRO_AGENT_") || !strings.Contains(got, "REX_MICRO_KEY=ACT09") {
		t.Fatalf("env = %s", got)
	}
}

// A hold fires after the key has been down a while, and a double-press tap
// after the double window; an agent selected or a layer switched meanwhile
// must not change what the gesture acts on.
func TestShellEnvIsTheGesturesStart(t *testing.T) {
	e, r := setup(t, "[[layer]]\nname = \"base\"\n[layer.keys]\nACT09 = { hold = { shell = \"held\" } }\nACT08 = { press = { shell = \"tapped\" }, double = { builtin = \"none\" } }\n[[layer]]\nname = \"other\"\n[layer.keys]\nACT09 = { hold = { shell = \"held\" } }\n")
	panes := []rex.Pane{{Block: "b1", App: "codex", State: "blocked"}, {Block: "b2", App: "claude-code", State: "working"}}
	var a agents.Assigner
	e.SetPanes(panes, a.Assign(panes, e.cfg.Agents))
	check := func(call, layer string) {
		t.Helper()
		want(t, r, call)
		got := strings.Join(r.env, " ")
		if !strings.Contains(got, "REX_MICRO_AGENT_BLOCK=b1") || !strings.Contains(got, "REX_MICRO_LAYER="+layer) {
			t.Fatalf("env = %s", got)
		}
		r.calls = nil
	}

	press(e, "ACT08", t0)
	e.selected = "b2"
	e.Advance(t0.Add(time.Second))
	check("shell tapped", "base")

	e.selected = ""
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT09", Down: true}, t0.Add(2*time.Second))
	e.selected = "b2"
	e.SelectLayer(1)
	e.Advance(t0.Add(4 * time.Second))
	check("shell held", "base")
}

// A down that shows an agent (agent.attention) makes the press of the same
// gesture act on that agent, for key, text and shell bindings alike.
func TestPressFollowsTheAgentItsDownShowed(t *testing.T) {
	for _, press := range []string{`{ key = "enter", target = "agent" }`, `{ text = "go" }`, `{ shell = "s" }`} {
		e, r := setup(t, "[[layer]]\nname = \"base\"\n[layer.keys]\nACT09 = { down = { builtin = \"agent.attention\" }, press = "+press+" }\n")
		panes := []rex.Pane{{Block: "b1", App: "codex", State: "working"}, {Block: "b2", App: "claude-code", State: "blocked"}}
		var a agents.Assigner
		e.SetPanes(panes, a.Assign(panes, e.cfg.Agents))
		e.selected = "b1"
		e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT09", Down: true}, t0)
		e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT09", Down: false}, t0.Add(30*time.Millisecond))
		got := strings.Join(r.calls, ",") + " " + strings.Join(r.env, " ")
		if strings.Contains(got, "b1") || !strings.Contains(got, "b2") {
			t.Errorf("%s: %s", press, got)
		}
	}
}

// A tap waiting out its double window is a finished press: a layer switch
// (another key, the front app or the Rex program) or the pad going away
// fires it at once with the binding it began with, instead of dropping it.
// The new layer takes the taps that follow.
func TestWaitingTapFiresWhenItsWaitIsCut(t *testing.T) {
	cfg := "[[layer]]\nname = \"base\"\n[layer.keys]\nACT06 = { press = { key = \"a\" }, double = { key = \"b\" } }\nACT07 = { builtin = \"layer.next\" }\n" +
		"[[layer]]\nname = \"two\"\nmatch = { program = \"htop\" }\n[layer.keys]\nACT06 = { key = \"y\" }\n"
	for _, c := range []struct {
		name string
		cut  func(e *Engine)
	}{
		{"another key switches the layer", func(e *Engine) { press(e, "ACT07", t0.Add(100*time.Millisecond)) }},
		{"the Rex program switches the layer", func(e *Engine) { e.SetContext("Rex", "htop") }},
		{"the pad goes away", func(e *Engine) { e.Reset() }},
	} {
		e, r := setup(t, cfg)
		e.SetContext("Rex", "zsh")
		press(e, "ACT06", t0)
		c.cut(e)
		if !slices.Equal(r.calls, []string{`keys "" a`}) {
			t.Errorf("%s: calls %q right after, want the tap's press", c.name, r.calls)
		}
		e.Advance(t0.Add(time.Second))
		if len(r.calls) != 1 {
			t.Errorf("%s: calls %q, want the press once", c.name, r.calls)
		}
	}

	// A key whose down switches the layer still gets its up, although the
	// switch fires another key's waiting tap in the middle of that down.
	e, r := setup(t, "[[layer]]\nname = \"base\"\n[layer.keys]\nACT06 = { press = { key = \"a\" }, double = { key = \"b\" } }\nACT09 = { down = { builtin = \"layer.next\" }, up = { key = \"u\" } }\n[[layer]]\nname = \"two\"\n")
	press(e, "ACT06", t0)
	press(e, "ACT09", t0.Add(100*time.Millisecond))
	want(t, r, `keys "" a`, `keys "" u`)

	// Even when an earlier release switches layers, a waiting tap cannot
	// delay the push-to-talk stop or take the next layer's binding.
	e, r = setup(t, `[[layer]]
name = "base"
[layer.keys]
ACT06 = { press = { key = "a" }, double = { key = "b" } }
ACT07 = { down = { builtin = "none" }, up = { builtin = "layer.next" } }
MIC = { down = { shell = "start" }, up = { shell = "stop" } }
[[layer]]
name = "two"
[layer.keys]
ACT06 = { key = "y" }
`)
	var layers []int
	e.OnLayer = func(i int) { layers = append(layers, i) }
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT07", Down: true}, t0)
	e.Input(protocol.Input{Kind: protocol.InputKey, Key: "ACT10", Down: true}, t0.Add(50*time.Millisecond))
	press(e, "ACT06", t0.Add(100*time.Millisecond))
	e.Reset()
	e.Advance(t0.Add(time.Second))
	if !slices.Equal(layers, []int{1}) {
		t.Fatalf("layer changes = %v, want [1]", layers)
	}
	want(t, r, "shell start", "shell stop", `keys "" a`)
}

// Taps that come due together fire oldest first, and one that switches the
// layer fires the rest in the same order: identical input, identical actions.
// The pad and lights hear the layer the engine ends on last.
func TestDueTapsFireInTheOrderTheyWereMade(t *testing.T) {
	cfg := "[[layer]]\nname = \"base\"\n[layer.keys]\n" +
		"ACT06 = { press = { builtin = \"layer.next\" }, double = { key = \"x\" } }\n" +
		"ACT07 = { press = { key = \"a\" }, double = { key = \"b\" } }\n" +
		"ACT08 = { press = { key = \"c\" }, double = { key = \"d\" } }\n" +
		"ACT09 = { press = { builtin = \"layer.next\" }, double = { key = \"z\" } }\n" +
		"[[layer]]\nname = \"two\"\n[[layer]]\nname = \"three\"\n"
	for run := 0; run < 50; run++ {
		e, r := setup(t, cfg)
		e.logf = func(string, ...any) {}
		told := -1
		e.OnLayer = func(i int) { told = i }
		press(e, "ACT08", t0)
		press(e, "ACT06", t0.Add(40*time.Millisecond))
		press(e, "ACT09", t0.Add(80*time.Millisecond))
		press(e, "ACT07", t0.Add(120*time.Millisecond))
		e.Advance(t0.Add(time.Second)) // one late tick: every window is over
		if w := []string{`keys "" c`, `keys "" a`}; !slices.Equal(r.calls, w) {
			t.Fatalf("run %d: calls %q, want %q", run, r.calls, w)
		}
		if e.Layer() != 2 || told != 2 {
			t.Fatalf("run %d: layer %d, last told %d; want both 2", run, e.Layer(), told)
		}
	}
}

// A key's up runs only if its down acted: a down that was skipped for want
// of a pane or session skips its up too. A down that switches the layer, or
// is "none", acted.
func TestUpSkipsWithItsDown(t *testing.T) {
	for _, c := range []struct {
		down string
		ran  bool
	}{
		{`{ text = "hi" }`, false},
		{`{ key = "y", target = "agent" }`, false},
		{`{ builtin = "session.3" }`, false},
		{`{ builtin = "agent.show" }`, false},
		{`{ builtin = "agent.attention" }`, false},
		{`{ builtin = "layer.next" }`, true},
		{`{ builtin = "none" }`, true},
	} {
		e, r := setup(t, "[[layer]]\nname = \"base\"\n[layer.keys]\nACT06 = { down = "+c.down+", up = { key = \"enter\" } }\n[[layer]]\nname = \"two\"\n")
		e.SetPanes([]rex.Pane{{Block: "shell", SessionIndex: 1}}, [agents.Keys]agents.Slot{})
		press(e, "ACT06", t0)
		if ran := slices.Contains(r.calls, `keys "" enter`); ran != c.ran {
			t.Errorf("down %s: up ran = %v, want %v (calls %q)", c.down, ran, c.ran, r.calls)
		}
	}
	// An up that acts at once (a layer switch, the keys overlay) is skipped
	// with its down as well.
	for _, up := range []string{`{ builtin = "layer.next" }`, `{ builtin = "keys.show" }`} {
		e, _ := setup(t, "[[layer]]\nname = \"base\"\n[layer.keys]\nACT06 = { down = { builtin = \"agent.show\" }, up = "+up+" }\n[[layer]]\nname = \"two\"\n")
		press(e, "ACT06", t0) // no agent to show
		if e.Layer() != 0 || e.KeysShown() {
			t.Errorf("up %s ran after a skipped down: layer %d, keys shown %v", up, e.Layer(), e.KeysShown())
		}
	}
}
