package rex

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"
)

// TestWorkerScriptOps verifies worker.lua against a fake Lua Rex runtime that
// mirrors real Rex behavior: block calls require prior session.attach (failing
// with 409 conflict otherwise), rex.server(host) caches its server table per
// process, re-attach handles server-side detach, and ordinary errors (such as
// a closed block) are NOT retried in Lua.
func TestWorkerScriptOps(t *testing.T) {
	L := lua.NewState()
	defer L.Close()

	var acted []string
	var blockCalls []string
	var replies []workerResp
	attachCount := map[string]int{}
	closedBlockCalls := 0
	detachOnce := true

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
			switch method {
			case "client.list":
				L.Push(toLua(L, data["client.list"]))
				return 1
			case "session.attach":
				sid := args.RawGetString("session_id").String()
				attached[sid] = true
				attachCount[prefix+sid]++
				L.Push(lua.LNil)
				return 1
			case "session.focus_block", "session.zoom_block", "client.perform":
				if method != "client.perform" {
					sid := args.RawGetString("session_id").String()
					if !attached[sid] {
						L.Push(lua.LNil)
						L.Push(lua.LString(`stream response "control-2" failed: stream is not attached to session ` + sid + ` (status=409 code=conflict)`))
						return 2
					}
				}
				if method == "session.zoom_block" && args.RawGetString("block_id").String() == "closed-block" {
					closedBlockCalls++
					L.Push(lua.LNil)
					L.Push(lua.LString(`stream response "control-9" failed: block is closed (status=404 code=not_found)`))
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
			args := L.CheckTable(3)
			sid := args.RawGetString("session_id").String()
			// Simulate server-side detach on one subsequent call to verify
			// with_session clears its cache entry and re-attaches once.
			if host == "" && sid == "sA" && method == "write" && detachOnce {
				detachOnce = false
				delete(attached, sid)
			}
			if !attached[sid] {
				L.Push(lua.LNil)
				L.Push(lua.LString(`stream response "control-2" failed: stream is not attached to session ` + sid + ` (status=409 code=conflict)`))
				return 2
			}
			b, _ := json.Marshal(fromLua(args))
			blockCalls = append(blockCalls, prefix+creator+"."+method+" "+string(b))
			L.Push(lua.LNil)
			return 1
		}))
		tbl.RawSetString("block", blk)
		return tbl
	}

	rexT := makeServer("", fakeServer)
	cachedHosts := map[string]*lua.LTable{}
	serverOpens := 0
	rexT.RawSetString("server", L.NewFunction(func(L *lua.LState) int {
		host := L.CheckString(1)
		if tbl, ok := cachedHosts[host]; ok {
			L.Push(tbl)
			return 1
		}
		serverOpens++
		tbl := makeServer(host, hostServers[host])
		cachedHosts[host] = tbl
		L.Push(tbl)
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
	// Targeted send_keys and send_text run BEFORE any show on fresh local (sA)
	// and remote M1 (rs1) sessions, reproducing urgent-agent targeting before
	// any Agent Key has shown the pane.
	reqs := []workerReq{
		{Op: "send_keys", Session: "sA", Block: "bA", Keys: []string{"ctrl+c", "enter"}},
		{Op: "send_keys", Host: "M1", Session: "rs1", Block: "rb1", Keys: []string{"y"}},
		{Op: "send_text", Host: "M1", Session: "rs2", Block: "rb2", Text: "remote\n", Submit: true},
		{Op: "send_text", Session: "sA", Block: "bA", Text: "hello\n", Submit: true},
		{Op: "send_text", Session: "sA", Block: "bA", Text: "raw\n", Submit: false}, // triggers detach+reattach
		{Op: "show", Session: "sA", Window: "wsA", Block: "bA", Zoom: boolPtr(true)},
		{Op: "show", Host: "M1", Session: "rs1", Window: "rw1", Block: "rb1", Zoom: boolPtr(false)},
		{Op: "zoom", Host: "M1", Session: "rs1", Block: "rb1", Zoom: boolPtr(false)},
		{Op: "zoom", Host: "M1", Session: "rs1", Block: "closed-block", Zoom: boolPtr(true)},
		{Op: "send_keys", AppID: "client:app", Keys: []string{"y"}},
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
		if reqs[i].Block == "closed-block" {
			if r.OK || !strings.Contains(r.Err, "block is closed") {
				t.Fatalf("closed-block reply = %+v, want block-is-closed error", r)
			}
			continue
		}
		if !r.OK {
			t.Fatalf("req %d (%s) failed: %s", i, reqs[i].Op, r.Err)
		}
	}
	if serverOpens != 1 {
		t.Fatalf("serverOpens = %d, want 1 (cached by rex.server)", serverOpens)
	}
	if closedBlockCalls != 1 {
		t.Fatalf("closedBlockCalls = %d, want 1 (ordinary errors must not be retried in Lua)", closedBlockCalls)
	}
	// sA attached initially + once on simulated detach; M1 rs1 and rs2 attached once each.
	if attachCount["sA"] != 2 || attachCount["M1 rs1"] != 1 || attachCount["M1 rs2"] != 1 {
		t.Fatalf("attachCount = %v, want sA=2, M1 rs1=1, M1 rs2=1", attachCount)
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
		`M1 com.superlogical.terminal.input {"block_id":"rb1","parts":[{"key":"y"}],"session_id":"rs1"}`,
		`M1 com.superlogical.terminal.input {"block_id":"rb2","parts":[{"paste":"remote"},{"key":"enter"}],"session_id":"rs2"}`,
		`com.superlogical.terminal.input {"block_id":"bA","parts":[{"paste":"hello"},{"key":"enter"}],"session_id":"sA"}`,
		`com.superlogical.terminal.write {"block_id":"bA","data":"raw\n","session_id":"sA"}`,
	}
	if strings.Join(blockCalls, "\n") != strings.Join(wantBlocks, "\n") {
		t.Fatalf("blockCalls =\n%s\nwant =\n%s", strings.Join(blockCalls, "\n"), strings.Join(wantBlocks, "\n"))
	}
}

// TestPersistentWorkerReusesOneProcessAndRecovers verifies process reuse across
// all 6 worker ops (with zero one-shot subprocesses), explicit zoom=false,
// configured app label resolution, non-retry of ordinary errors vs worker
// recycle on transport disconnects, non-client Perform fallback, crash
// recovery, timeout kill-and-respawn, and actual child termination on Close.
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
      *'"block":"closed-block"'*)
        printf '%s\n' '{"ok":false,"err":"stream response \"control-9\" failed: block is closed (status=404 code=not_found)"}'
        ;;
      *'"block":"transport-reset"'*)
        if [ ! -f ` + dir + `/reset-once ]; then
          touch ` + dir + `/reset-once
          printf '{"ok":false,"err":"remote connection reset by peer"}\n'
        else
          printf '{"ok":true}\n'
        fi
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
	// Perform) must have run inside ONE persistent rex worker process with ZERO
	// one-shot subprocesses.
	rawSpawns, err := os.ReadFile(spawns)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(strings.Fields(string(rawSpawns))); got != 1 {
		t.Fatalf("worker spawned %d times for 6 actions, want 1", got)
	}
	if _, err := os.Stat(oneshot); !errors.Is(err, os.ErrNotExist) {
		raw, _ := os.ReadFile(oneshot)
		t.Fatalf("expected 0 one-shot invocations before fallback, got %q (err=%v)", raw, err)
	}
	rawReqs, err := os.ReadFile(reqsLog)
	if err != nil {
		t.Fatal(err)
	}
	reqLines := strings.Split(strings.TrimSpace(string(rawReqs)), "\n")
	if len(reqLines) != 6 {
		t.Fatalf("got %d worker requests, want 6:\n%s", len(reqLines), rawReqs)
	}
	wantOps := []string{"show", "zoom", "send_keys", "send_text", "clients", "perform"}
	for i, wantOp := range wantOps {
		var r workerReq
		if err := json.Unmarshal([]byte(reqLines[i]), &r); err != nil {
			t.Fatalf("req %d unmarshal: %v", i, err)
		}
		if r.Op != wantOp {
			t.Fatalf("req %d op = %q, want %q", i, r.Op, wantOp)
		}
		if wantOp == "zoom" && (r.Zoom == nil || *r.Zoom || !strings.Contains(reqLines[i], `"zoom":false`)) {
			t.Fatalf("Zoom(false) omitted explicit false: %s", reqLines[i])
		}
	}

	// Configured app label ("M3") must resolve to client ID ("client:app") for
	// both Perform and focused SendKeys (otherwise Rex returns 400 bad_request).
	c.SetApp("M3")
	if err := c.Perform("pane.zoom", nil); err != nil {
		t.Fatalf("Perform with label M3: %v", err)
	}
	if err := c.SendKeys(Pane{}, "y"); err != nil {
		t.Fatalf("focused SendKeys with label M3: %v", err)
	}
	rawReqs, _ = os.ReadFile(reqsLog)
	reqLines = strings.Split(strings.TrimSpace(string(rawReqs)), "\n")
	for _, line := range reqLines[len(reqLines)-2:] {
		var r workerReq
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r.AppID != "client:app" {
			t.Fatalf("configured label M3 resolved to app_id=%q, want client:app (%s)", r.AppID, line)
		}
	}

	// Ordinary error (closed block) must NOT retry or recycle the worker.
	beforeLines := len(reqLines)
	if err := c.Zoom(Pane{Host: "M1", Session: "rs1", Block: "closed-block"}, true); err == nil || !strings.Contains(err.Error(), "block is closed") {
		t.Fatalf("closed-block error = %v", err)
	}
	rawReqs, _ = os.ReadFile(reqsLog)
	if got := len(strings.Split(strings.TrimSpace(string(rawReqs)), "\n")); got != beforeLines+1 {
		t.Fatalf("closed-block sent %d requests, want 1 (must not retry)", got-beforeLines)
	}
	rawSpawns, _ = os.ReadFile(spawns)
	if got := len(strings.Fields(string(rawSpawns))); got != 1 {
		t.Fatalf("closed-block recycled worker (spawns=%d), want 1", got)
	}

	// Transport disconnect error recycles the worker process from Go and retries
	// once for idempotent ops, establishing a genuinely fresh connection.
	if err := c.Zoom(Pane{Host: "M1", Session: "rs1", Block: "transport-reset"}, true); err != nil {
		t.Fatalf("transport disconnect recovery failed: %v", err)
	}
	rawSpawns, _ = os.ReadFile(spawns)
	if got := len(strings.Fields(string(rawSpawns))); got != 2 {
		t.Fatalf("transport disconnect spawns = %d, want 2 (recycled process)", got)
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

	// Verify Close() actually terminates the running child PID.
	rawSpawns, _ = os.ReadFile(spawns)
	pids := strings.Fields(string(rawSpawns))
	lastPID, err := strconv.Atoi(pids[len(pids)-1])
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(lastPID, 0); err != nil {
		t.Fatalf("worker pid %d not alive before Close: %v", lastPID, err)
	}
	c.Close()
	if err := syscall.Kill(lastPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("worker pid %d still alive after Close (kill err=%v, want ESRCH)", lastPID, err)
	}
}

// TestWorkerCloseDoesNotBlockOnHungRequest verifies that Close() kills an
// unresponsive worker immediately instead of waiting for an in-flight 5s
// remote request's mutex/timeout, and that the in-flight call fails cleanly.
func TestWorkerCloseDoesNotBlockOnHungRequest(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	pidFile := filepath.Join(dir, "pid")
	fake := filepath.Join(dir, "rex")
	script := `#!/bin/sh
echo "$$" > ` + pidFile + `
while IFS= read -r line; do
  touch ` + started + `
  sleep 5
done
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Client{Runner: ExecRunner{CLI: &CLI{Fixed: fake}}, Timeout: 5 * time.Second}
	defer c.Close()

	callErr := make(chan error, 1)
	go func() {
		callErr <- c.Zoom(Pane{Host: "M1", Session: "rs1", Block: "rb1"}, true)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker never received hung request")
		}
		time.Sleep(10 * time.Millisecond)
	}

	t0 := time.Now()
	c.Close()
	closeElapsed := time.Since(t0)
	if closeElapsed > 500*time.Millisecond {
		t.Fatalf("Close() blocked for %v while request was hung (want <500ms)", closeElapsed)
	}

	select {
	case err := <-callErr:
		if err == nil {
			t.Fatal("in-flight call succeeded unexpectedly after Close")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("in-flight call did not unwind promptly after Close")
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("worker pid %d survived Close (err=%v)", pid, err)
	}
}
