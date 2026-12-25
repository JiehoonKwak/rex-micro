package cli

import (
	"reflect"
	"strings"
	"testing"

	"github.com/JiehoonKwak/rex-micro/internal/agents"
	"github.com/JiehoonKwak/rex-micro/internal/config"
	"github.com/JiehoonKwak/rex-micro/internal/engine"
	"github.com/JiehoonKwak/rex-micro/internal/protocol"
)

func TestStickCentersMatchTheEngine(t *testing.T) {
	for dir, a := range stickCenters {
		if got := "STICK_" + engine.Direction(a, 0); got != dir {
			t.Errorf("center %.2f reads as %s, want %s", a, got, dir)
		}
	}
}

// Readings from the 2026-11-05 hardware test: correct directions, and a stray
// dial tick recorded on the UP step. No offset should be suggested.
func TestStickHintIgnoresCorrectReadings(t *testing.T) {
	steps := []*step{
		{Expect: []string{"STICK_UP"}, Got: []string{"ENC_CC"}},
		{Expect: []string{"STICK_RIGHT"}, Got: []string{"STICK_RIGHT (a=0.01)"}, Angle: 0.01},
		{Expect: []string{"STICK_DOWN"}, Got: []string{"STICK_DOWN (a=0.23)"}, Angle: 0.23},
		{Expect: []string{"STICK_LEFT"}, Got: []string{"STICK_LEFT (a=0.49)"}, Angle: 0.49},
	}
	if h := stickHint(steps); h != "" {
		t.Errorf("suggested %q for correct readings", h)
	}
	for _, s := range steps[1:] {
		s.Angle += 0.25 // a stick mounted a quarter turn off
		s.Got[0] = strings.Replace(s.Got[0], "STICK_", "STICK_X", 1)
	}
	if h := stickHint(steps); !strings.Contains(h, "= 0.7") {
		t.Errorf("rotated stick: hint %q", h)
	}
}

func TestAgentKeyOrderRejectsInvalidAndNonPassingSteps(t *testing.T) {
	states := []string{"working", "blocked", "error", "done", "idle", "empty"}

	cases := []struct {
		name  string
		steps []*step
	}{
		{
			name: "dial bump during AG step",
			steps: []*step{
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG00"}},
				{Expect: []string{"AG*"}, Result: "fail", Got: []string{"ENC_CW"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG02"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG03"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG04"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG05"}},
			},
		},
		{
			name: "stick bump during AG step",
			steps: []*step{
				{Expect: []string{"AG*"}, Result: "fail", Got: []string{"STICK_UP (a=0.75)"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG01"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG02"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG03"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG04"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG05"}},
			},
		},
		{
			name: "action key during AG step",
			steps: []*step{
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG00"}},
				{Expect: []string{"AG*"}, Result: "fail", Got: []string{"ACT06"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG02"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG03"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG04"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG05"}},
			},
		},
		{
			name: "duplicate AG key even if marked pass",
			steps: []*step{
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG00"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG00"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG02"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG03"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG04"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG05"}},
			},
		},
		{
			name: "out-of-range AG ID",
			steps: []*step{
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG00"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG06"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG02"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG03"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG04"}},
				{Expect: []string{"AG*"}, Result: "pass", Got: []string{"AG05"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ids := collectAgentIDs(tc.steps)
			if len(ids) == agents.Keys {
				t.Fatalf("collectAgentIDs(%s) returned full set %v", tc.name, ids)
			}
			order, known := resolveAgentOrder(ids)
			if known {
				t.Fatalf("resolveAgentOrder(%v) reported known=true", ids)
			}
			if !reflect.DeepEqual(order, defaultAgentOrder) {
				t.Fatalf("order = %v, want %v", order, defaultAgentOrder)
			}
			slots := buildAgentTestSlots(ids, states)
			for i, want := range states {
				if slots[i].State != want {
					t.Fatalf("slots[%d].State = %q, want %q", i, slots[i].State, want)
				}
			}
		})
	}

	// Direct invalid orders passed to resolveAgentOrder/buildAgentTestSlots also fall back safely without panicking.
	for _, bad := range [][]string{
		{"AG00", "ENC_CW", "AG02", "AG03", "AG04", "AG05"},
		{"AG00", "STICK_UP (a=0.75)", "AG02", "AG03", "AG04", "AG05"},
		{"AG00", "ACT06", "AG02", "AG03", "AG04", "AG05"},
		{"AG00", "AG00", "AG02", "AG03", "AG04", "AG05"},
		{"AG00", "AG06", "AG02", "AG03", "AG04", "AG05"},
	} {
		order, known := resolveAgentOrder(bad)
		if known || !reflect.DeepEqual(order, defaultAgentOrder) {
			t.Fatalf("resolveAgentOrder(%v) = %v, %v; want default, false", bad, order, known)
		}
		_ = buildAgentTestSlots(bad, states)
	}
}

func TestAgentKeyOrderPreservesValidCustomOrder(t *testing.T) {
	custom := []string{"AG05", "AG04", "AG03", "AG02", "AG01", "AG00"}
	var steps []*step
	for _, id := range custom {
		steps = append(steps, &step{Expect: []string{"AG*"}, Result: "pass", Got: []string{id}})
	}
	ids := collectAgentIDs(steps)
	order, known := resolveAgentOrder(ids)
	if !known || !reflect.DeepEqual(order, custom) {
		t.Fatalf("resolveAgentOrder = %v, %v; want %v, true", order, known, custom)
	}
	states := []string{"working", "blocked", "error", "done", "idle", "empty"}
	slots := buildAgentTestSlots(order, states)
	for pos, id := range custom {
		idx, ok := agentKeyIndex(id)
		if !ok || slots[idx].State != states[pos] {
			t.Fatalf("slot for %s (idx %d) = %q, want %q", id, idx, slots[idx].State, states[pos])
		}
	}
}

func TestRunStepRejectsOutOfRangeAgentKey(t *testing.T) {
	cfg, _ := config.Parse("")
	// Unbuffered channel so inputs are not drained by runStep's startup loop.
	inputs := make(chan protocol.Input)
	typed := make(chan byte)
	seen := map[string]bool{}
	s := &step{Expect: []string{"AG*"}}
	go func() {
		inputs <- protocol.Input{Kind: protocol.InputKey, Key: "AG06", Down: true}
		inputs <- protocol.Input{Kind: protocol.InputKey, Key: "AG06", Down: false}
	}()
	if got := runStep(s, inputs, typed, cfg, seen); got != "fail" {
		t.Fatalf("runStep(AG06) = %q, want fail", got)
	}
	if !reflect.DeepEqual(s.Got, []string{"AG06"}) {
		t.Fatalf("s.Got = %v, want [AG06] (must evaluate key, not time out)", s.Got)
	}
	if seen["AG06"] {
		t.Fatal("invalid key should not be recorded in seenAG")
	}
}
