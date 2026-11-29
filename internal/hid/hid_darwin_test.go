//go:build darwin

package hid

import (
	"runtime/cgo"
	"testing"
	"time"
)

// While the consumer lags (the daemon's loop in a slow pad write), every
// report still arrives, in order, and so does the pad's removal: a lost
// key-up or Disconnected would leave a key, such as push-to-talk, held.
func TestEventsSurviveALaggingConsumer(t *testing.T) {
	d := newDarwinDevice()
	defer d.stopPump()
	h := cgo.NewHandle(d)
	defer h.Delete()
	d.current = &padRef{ref: 0xdead} // connected; not in pads, so removal releases nothing
	n := 3 * cap(d.events)
	for i := range n {
		d.emit(Event{Kind: Report, Data: []byte{byte(i), byte(i >> 8)}})
	}
	goHIDRemoved(_Ctype_uintptr_t(h), 0xdead)
	next := func() Event {
		t.Helper()
		select {
		case e := <-d.events:
			return e
		case <-time.After(time.Second):
			t.Fatal("an event never arrived")
			return Event{}
		}
	}
	for i := range n {
		if e := next(); e.Kind != Report || e.Data[0] != byte(i) || e.Data[1] != byte(i>>8) {
			t.Fatalf("event %d = %+v, want report %d", i, e, i)
		}
	}
	if e := next(); e.Kind != Disconnected {
		t.Fatalf("last event = %+v, want Disconnected", e)
	}
}
