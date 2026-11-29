package daemon

import (
	"errors"
	"log"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/JiehoonKwak/rex-micro/internal/agents"
	"github.com/JiehoonKwak/rex-micro/internal/config"
	"github.com/JiehoonKwak/rex-micro/internal/engine"
	"github.com/JiehoonKwak/rex-micro/internal/hid"
	"github.com/JiehoonKwak/rex-micro/internal/micro"
	"github.com/JiehoonKwak/rex-micro/internal/protocol"
	"github.com/JiehoonKwak/rex-micro/internal/rex"
)

// backlightFails is a pad whose backlight writes fail while fail is set.
type backlightFails struct {
	fakeDevice
	fail atomic.Bool
}

func (b *backlightFails) Send(frame func(string) [][]byte) error {
	var dec protocol.Decoder
	for _, r := range frame(hid.TransportUSB) {
		for _, m := range dec.Feed(r) {
			if b.fail.Load() && strings.Contains(string(m.Raw), "v.oai.rgbcfg") {
				return errors.New("IOHIDDeviceSetReport failed")
			}
		}
	}
	return b.fakeDevice.Send(frame)
}

// A light update that fails after the Agent Keys went out leaves the pad
// showing lights render no longer knows. The next render must send again,
// not skip as unchanged, or the pad keeps the wrong lights until the
// periodic resend.
func TestLightsAfterAFailedWrite(t *testing.T) {
	cfg, _ := config.Parse("")
	dev := &backlightFails{fakeDevice: fakeDevice{events: make(chan hid.Event)}}
	d := &daemon{logger: log.New(testWriter{t}, "", 0), cfg: cfg, pad: micro.New(dev, micro.Hooks{})}
	d.eng = engine.New(cfg, nil, nil, nil)
	d.status.Connected = true
	pane := &rex.Pane{Block: "b1", App: "claude-code"}
	set := func(state string) { d.slots[0] = agents.Slot{Pane: pane, State: state} }

	set("blocked")
	d.render(false)
	set("working")
	dev.fail.Store(true)
	d.render(false) // the Agent Keys go out, the backlight fails
	dev.fail.Store(false)
	set("blocked") // back to what was last sent in full
	d.render(false)

	want := string(protocol.AgentKeys(agents.Lights(d.slots, cfg.Lighting)))
	last := ""
	for _, m := range dev.sent() {
		if strings.Contains(m, "v.oai.thstatus") {
			last = m
		}
	}
	if !strings.Contains(want, last) {
		t.Fatalf("the pad's Agent Keys are %s, want %s", last, want)
	}
}
