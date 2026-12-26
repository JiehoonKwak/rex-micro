# Agent Keys reach the right pane

- Covers: `internal/daemon/`, `internal/engine/`, `internal/agents/`, `internal/rex/`, `internal/cli/cli.go`, `.agents/skills/verify-rex-micro/scripts/check_rex_micro.py` @ 860132c
- Tier: gui
- Why GUI: focus can move on the server while the app still shows another tab. The live Rex client must display the target and zoom its split.
- Positive control: a live press of a key whose pane is in another session passes, and `judge-controls` accepts the recorded good results.
- Negative control: `judge-controls` must reject a pane focused but its session not shown, the wrong pane focused, a same-ID session on another host, an Agent Key list that drops another host's agent (the v0.1.3 regression) and a key naming the wrong host.

## Sub-features

1. Pressing `AGnn` shows that key's pane: it becomes the focused block of its session's active window, and that session is the one on screen, whether it is the session already viewed or another one, on this Mac or a host.
2. Double press also zooms it (`agents.double`, default `show_zoom`).
3. The Agent Keys follow agents on this Mac and on every host in `rex hosts`, as the Rex sidebar does.

## How to get to it (user POV)

The user presses an Agent Key on the pad; the key's color shows its agent's state. `rex-micro status` lists each key's host, session and pane.

## Driving it with the helper

Run `python3 -I $S judge-controls` first. Use the local Rex app and `mode = "auto"` for the coverage check. Require a known starting `shown_pane` and check `rex-micro keys` and the config before each press. Layers can override AG00–AG05. Use only the expected show and show_zoom gestures. Save the original view for recovery.

1. `python3 -I $S agents`: Rex's own list of agent panes per host (from each terminal's `program_status`) against `status`'s `agent_keys`. Every key's pane must be an agent on the host it names; with `mode = "auto"` and six or fewer agents, every agent must have a key. Compare with the Rex sidebar if in doubt (`rex -S HOST ls`).
2. Pick from `rex-micro status --json`: one key in another session (compare host and session ID) and one in another pane of the shown session. Include a remote target when available. Run `python3 -I $S press KEY` for each. PASS means `rex [-S host] session inspect SESSION --json` has `active_window_id` equal to the key's `window` and that window's `focused_block_id` equal to its `block`, and (for another session or tab) this Mac's app sized the pane after the press, which is how Rex shows the app put it on screen.
3. Watch Rex during consecutive presses through the same daemon, including a return from a remote session. Check the helper restored the original pane each time. A restore warning needs manual recovery even on PASS.
4. For the default double gesture choose another pane in the same unzoomed split view. Run `python3 -I $S press KEY --double --keep`. The helper checks focus only here. Require the target to fill the tab and its siblings to disappear. Undo zoom in Rex and restore the saved pane even on failure. For key-down timing run `go test ./internal/engine -run '^TestAgentKeysShowSlotAndDoubleZooms$'`. The live helper sees only the settled result.
5. If local Rex stops answering, expect `rex_error`, empty slots even through reload, and the same keys back in stable order when the same agents return. Do not force an outage. Exercise this with `go test ./internal/daemon -run '^TestAgentKeysEmptyWhileRexIsGone$'`. Empty lists on both sides cannot establish live coverage.

## Gotchas

- `shown_pane` and `agent_keys` come from rex-micro; the verdict uses only Rex's answers. Do not judge a press by `rex-micro press` output alone.
- A key whose pane is already on screen proves nothing; the helper refuses it.
- In the tab already on screen the app does not resize panes it shows, so only focus is judged there; another tab of the shown session needs the size record.
- Several keys on one pane fail the `agents` check, as does an agent without a key while keys are free.
- Keys reorder with `order = "priority"`; the helper reads the target just before pressing.
- A host that does not answer is skipped by both rex-micro and the helper (reported as unreachable), so an all-hosts PASS needs every host reachable.
- The app finds the session `session.select` names only on the server that relays it (Rex Mac 2128), so a host's pane is selected through `rex -S HOST -C <this app's client there>`; a local `-C` times out with `SessionNotFoundOnServerError`.
- With no agent on any host, make a test agent there and kill it afterwards: `rex -S HOST new rexmicro-verify -- sh -c 'printf "\033]7501;state=working:app=rexmicro-verify\033\\"; exec sleep 1800'` (Program Status Protocol, OSC 7501). With `order = "priority"` a working agent outranks idle and done ones. Confirm it got a key before pressing. Run `rex -S HOST kill SESSION` only for the session ID you created.
