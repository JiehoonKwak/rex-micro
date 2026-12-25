package rex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"
)

// TestWorkerScriptOps verifies worker.lua against a fake Lua Rex runtime:
// show, show+zoom, zoom on/off, send_keys (block and focused pane), send_text
// (raw and submit with trailing newline stripped), perform, clients, and
// remote host reconnect after a stale server handle fails.
func TestWorkerScriptOps(t *testing.T) {
	L := lua.NewState()
	defer L.Close()

	var acted []string
	var blockCalls []string
	var replies []workerResp
	remoteFailsOnce := true

	makeServer := func(host string, data map[string]any) *lua.LTable {
		prefix := ""
		if host != "" {
			prefix = host + " "
		}
		attached := map[string]bool{}
		tbl := L.NewTable()
		tbl.RawSetString("call", L.NewFunction(func(L *lua.LState) int {
			method := L.CheckString(1)
			args := L.CheckTable(2)
			if host == "M1" && method == "session.attach" && remoteFailsOnce {
				remoteFailsOnce = false
				L.Push(lua.LNil)
				L.Push(lua.LString("remote connection reset"))
				return 2
			}
			switch method {
			case "client.list":
				L.Push(toLua(L, data["client.list"]))
				return 1
			case "session.attach":
				attached[args.RawGetString("session_id").String()] = true
				L.Push(lua.LNil)
				return 1
			case "session.focus_block", "session.zoom_block", "client.perform":
				if method != "client.perform" && !attached[args.RawGetString("session_id").String()] {
					L.Push(lua.LNil)
					L.Push(lua.LString("not attached"))
					return 2
				}
				b, _ := json.Marshal(fromLua(args))
				acted = append(acted, prefix+method+" "+string(b))
				L.Push(lua.LNil)
				return 1
			}
			L.Push(lua.LNil)
			L.Push(lua.LString("unexpected method " + method))
			return 2
		}))
		blk := L.NewTable()
		blk.RawSetString("call", L.NewFunction(func(L *lua.LState) int {
			creator := L.CheckString(1)
			method := L.CheckString(2)
			b, _ := json.Marshal(fromLua(L.CheckTable(3)))
			blockCalls = append(blockCalls, prefix+creator+"."+method+" "+string(b))
			L.Push(lua.LNil)
			return 1
		}))
		tbl.RawSetString("block", blk)
		return tbl
	}

	rexT := makeServer("", fakeServer)
	serverOpens := 0
	rexT.RawSetString("server", L.NewFunction(func(L *lua.LState) int {
		host := L.CheckString(1)
		serverOpens++
		L.Push(makeServer(host, hostServers[host]))
		return 1
	}))
	jsonT := L.NewTable()
	jsonT.RawSetString("encode", L.NewFunction(func(L *lua.LState) int {
		b, _ := json.Marshal(fromLua(L.CheckAny(1)))
		L.Push(lua.LString(b))
		return 1
	}))
	jsonT.RawSetString("decode", L.NewFunction(func(L *lua.LState) int {
		var v any
		if err := json.Unmarshal([]byte(L.CheckString(1)), &v); err != nil {
			L.RaiseError("%v", err)
		}
		L.Push(toLua(L, v))
		return 1
	}))
	rexT.RawSetString("json", jsonT)
	L.SetGlobal("rex", rexT)

	boolPtr := func(v bool) *bool { return &v }
	reqs := []workerReq{
		{Op: "show", Session: "sA", Window: "wsA", Block: "bA", Zoom: boolPtr(true)},
		{Op: "show", Host: "M1", Session: "rs1", Window: "rw1", Block: "rb1", Zoom: boolPtr(false)},
		{Op: "zoom", Host: "M1", Session: "rs1", Block: "rb1", Zoom: boolPtr(false)},
		{Op: "send_keys", Session: "sA", Block: "bA", Keys: []string{"ctrl+c", "enter"}},
		{Op: "send_keys", AppID: "client:app", Keys: []string{"y"}},
		{Op: "send_text", Session: "sA", Block: "bA", Text: "hello\n", Submit: true},
		{Op: "send_text", Session: "sA", Block: "bA", Text: "raw\n", Submit: false},
		{Op: "perform", AppID: "client:app", Action: "pane.zoom"},
		{Op: "clients"},
	}
	var lines []string
	for _, r := range reqs {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(b))
	}
	idx := 0
	stdin := L.NewTable()
	stdin.RawSetString("read", L.NewFunction(func(L *lua.LState) int {
		if idx >= len(lines) {
			L.Push(lua.LNil)
			return 1
		}
		L.Push(lua.LString(lines[idx]))
		idx++
		return 1
	}))
	stdout := L.NewTable()
	var buf strings.Builder
	stdout.RawSetString("write", L.NewFunction(func(L *lua.LState) int {
		for i := 2; i <= L.GetTop(); i++ {
			s := L.CheckString(i)
			buf.WriteString(s)
			if strings.HasSuffix(s, "\n") {
				var resp workerResp
				if err := json.Unmarshal([]byte(strings.TrimSpace(buf.String())), &resp); err != nil {
					t.Fatalf("bad worker reply %q: %v", buf.String(), err)
				}
				replies = append(replies, resp)
				buf.Reset()
			}
		}
		return 0
	}))
	stdout.RawSetString("flush", L.NewFunction(func(*lua.LState) int { return 0 }))
	ioT := L.NewTable()
	ioT.RawSetString("stdin", stdin)
	ioT.RawSetString("stdout", stdout)
	L.SetGlobal("io", ioT)

	if err := L.DoString(workerScript()); err != nil {
		t.Fatalf("worker.lua failed: %v", err)
	}
	if len(replies) != len(reqs) {
		t.Fatalf("got %d replies, want %d", len(replies), len(reqs))
	}
	for i, r := range replies {
		if !r.OK {
			t.Fatalf("req %d (%s) failed: %s", i, reqs[i].Op, r.Err)
		}
	}
	// Remote M1 handle failed once during first show, reconnected (2 opens total),
	// and was then reused by the subsequent M1 zoom call (still 2 opens).
	if serverOpens != 2 {
		t.Fatalf("serverOpens = %d, want 2 (1 initial + 1 reconnect, then cached)", serverOpens)
	}
	wantActed := []string{
		`session.focus_block {"block_id":"bA","session_id":"sA"}`,
		`session.zoom_block {"block_id":"bA","session_id":"sA","zoom":true}`,
		`client.perform {"action":"session.select","args":{"session_id":"sA","window_id":"wsA"},"client_id":"client:app"}`,
		`M1 session.focus_block {"block_id":"rb1","session_id":"rs1"}`,
		`M1 client.perform {"action":"session.select","args":{"session_id":"rs1","window_id":"rw1"},"client_id":"client:mine"}`,
		`M1 session.zoom_block {"block_id":"rb1","session_id":"rs1","zoom":false}`,
		`client.perform {"action":"pane.send_key","args":{"key":"y"},"client_id":"client:app"}`,
		`client.perform {"action":"pane.zoom","args":{},"client_id":"client:app"}`,
	}
	if strings.Join(acted, "\n") != strings.Join(wantActed, "\n") {
		t.Fatalf("acted =\n%s\nwant =\n%s", strings.Join(acted, "\n"), strings.Join(wantActed, "\n"))
	}
	wantBlocks := []string{
		`com.superlogical.terminal.input {"block_id":"bA","parts":[{"key":"ctrl+c"},{"key":"enter"}],"session_id":"sA"}`,
		`com.superlogical.terminal.input {"block_id":"bA","parts":[{"paste":"hello"},{"key":"enter"}],"session_id":"sA"}`,
		`com.superlogical.terminal.write {"block_id":"bA","data":"raw\n","session_id":"sA"}`,
	}
	if strings.Join(blockCalls, "\n") != strings.Join(wantBlocks, "\n") {
		t.Fatalf("blockCalls =\n%s\nwant =\n%s", strings.Join(blockCalls, "\n"), strings.Join(wantBlocks, "\n"))
	}
}

// TestPersistentWorkerReusesOneProcessAndRecovers verifies process reuse,
// explicit zoom=false serialization, non-client Perform fallback, crash
// recovery, timeout kill-and-respawn, and clean Close.
func TestPersistentWorkerReusesOneProcessAndRecovers(t *testing.T) {
	dir := t.TempDir()
	spawns := filepath.Join(dir, "spawns.log")
	oneshot := filepath.Join(dir, "oneshot.log")
	reqsLog := filepath.Join(dir, "reqs.log")
	fake := filepath.Join(dir, "rex")
	script := `#!/bin/sh
if [ "$2" = "do" ] && [ "$3" = "-e" ]; then
  echo "$$" >> ` + spawns + `
  while IFS= read -r line; do
    echo "$line" >> ` + reqsLog + `
    case "$line" in
      *'"op":"clients"'*)
        printf '{"ok":true,"result":{"clients":[{"client_id":"client:app","info":{"kind":"app","label":"M3"},"principal":{"transport":"unix"}}]}}\n'
        ;;
      *'"action":"custom_lua_action"'*)
        printf '{"ok":false,"err":"does not offer custom_lua_action (status=400 code=not_supported)"}\n'
        ;;
      *'"block":"crash-once"'*)
        if [ ! -f ` + dir + `/crashed ]; then
          touch ` + dir + `/crashed
          exit 1
        fi
        printf '{"ok":true}\n'
        ;;
      *'"block":"hang"'*)
        sleep 5
        ;;
      *)
        printf '{"ok":true}\n'
        ;;
    esac
  done
  exit 0
fi
echo "$@" >> ` + oneshot + `
exit 0
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Client{Runner: ExecRunner{CLI: &CLI{Fixed: fake}}, Timeout: 300 * time.Millisecond}
	defer c.Close()

	p := Pane{Session: "s1", Window: "w1", Block: "b1"}
	if err := c.ShowZoom(p, true); err != nil {
		t.Fatalf("ShowZoom: %v", err)
	}
	if err := c.Zoom(p, false); err != nil {
		t.Fatalf("Zoom(false): %v", err)
	}
	if err := c.SendKeys(p, "enter"); err != nil {
		t.Fatalf("SendKeys: %v", err)
	}
	if err := c.SendText(p, "ship it", true); err != nil {
		t.Fatalf("SendText: %v", err)
	}
	if err := c.Perform("pane.zoom", nil); err != nil {
		t.Fatalf("Perform(pane.zoom): %v", err)
	}

	// All 6 operations (ShowZoom, Zoom, SendKeys, SendText, AppClient->clients,
	// Perform) must have run inside ONE persistent rex worker process.
	rawSpawns, err := os.ReadFile(spawns)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(strings.Fields(string(rawSpawns))); got != 1 {
		t.Fatalf("worker spawned %d times for 6 actions, want 1", got)
	}
	rawReqs, _ := os.ReadFile(reqsLog)
	if !strings.Contains(string(rawReqs), `"zoom":false`) {
		t.Fatalf("Zoom(false) omitted explicit false: %s", rawReqs)
	}

	// A non-client Lua action returning not_supported falls back cleanly to one-shot `rex do`.
	if err := c.Perform("custom_lua_action", nil); err != nil {
		t.Fatalf("Perform(custom_lua_action): %v", err)
	}
	rawOne, err := os.ReadFile(oneshot)
	if err != nil || !strings.Contains(string(rawOne), "-C client:app do custom_lua_action") {
		t.Fatalf("fallback oneshot = %q err=%v", rawOne, err)
	}

	// Idempotent op recovers transparently when the worker exits unexpectedly.
	if err := c.Zoom(Pane{Session: "s1", Block: "crash-once"}, true); err != nil {
		t.Fatalf("crash recovery failed: %v", err)
	}
	// A hung request times out, kills the stuck worker, and the next call succeeds on a fresh worker.
	if err := c.Zoom(Pane{Session: "s1", Block: "hang"}, true); err == nil {
		t.Fatal("hung worker call succeeded unexpectedly")
	}
	if err := c.Zoom(p, true); err != nil {
		t.Fatalf("call after timeout kill failed: %v", err)
	}
	c.Close()
}
