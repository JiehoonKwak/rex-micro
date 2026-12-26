---
name: verify-rex-micro
description: Verify rex-micro changes in the real Rex app without the physical pad - Agent Key presses focus the right pane in the right session, the Agent Keys cover agents on every Rex host, and shortcut bindings fire with Rex in front. Use before reporting any rex-micro change to keys, Agent Keys, layers, bindings or Rex following as done.
---

# Verify rex-micro

Judge a change by what Rex does, never by rex-micro's own report alone and never by asking the user to press the pad. `rex-micro press KEY [--double|--hold]` makes the running daemon handle a key exactly as a pad press (same engine, active layer and Agent Key resolution) and returns after its actions ran; the checks below read Rex itself to see whether the press did the right thing.

## Launch and doctor

1. The daemon under test must be the build you changed. A release reaches the service through `brew upgrade rex-micro` and its self-update within 30 s: `rex-micro status --json` `.executable` is the service copy, and `doctor` shows the new version. Ask the user before putting an unreleased build in the service's place; prefer releasing.
2. Check `rex-micro doctor`, `rex-micro status --json` and `rex hosts`. Resolve errors and require an unpaused daemon. A disconnected pad warning still allows synthetic presses. Report hardware coverage separately.
3. The Rex CLI guide: `rex __internal skill --feature-session-naming=false`.

## Drive and judge

Read [features/README.md](features/README.md) for which recipe a change needs. The helper prints PASS/FAIL with the observations behind it, exits 0/1, and exits 2 when the setup (not the change) is the problem:

```sh
S=.agents/skills/verify-rex-micro/scripts/check_rex_micro.py
(
unset REX_BLOCK REX_SESSION  # do not inherit a Rex pane scope
python3 -I $S judge-controls          # the judges still tell good from bad
python3 -I $S agents                  # Agent Keys vs agent panes Rex lists on every host
python3 -I $S press "${KEY:?choose a safe Agent Key first}"
)
```

Safety while driving the user's real Rex app:

- Press only keys whose effect you mean. Bindings that type Enter or Escape into a pane, or close a pane or tab, act on real agents: never press them as a test. Match `status --json`'s `layer` to `rex-micro keys --layer NAME` and check the daemon uses the same config with no `config_error`.
- `press` restores the pane shown before (`--keep` skips that). For any other key, put the view back yourself (`rex focus` plus `rex -C <app label> do session.select session_id=... window_id=...`; for a session on another host, send both through `rex -S HOST`, to this app's client there, since the app only finds a session on the server that relays the select).
- Never restart the Rex server, the app or terminals to make a check pass.

## Evidence and cleanup

Keep the helper's output in the report or the verification record: `python3 ~/.agents/scripts/agent_lint verify record <recipe> --result pass|fail|skip --note "<command and result>"`. Check the restored view and remove any temporary test session. Synthetic presses do not increment binding usage, so usage counts cannot confirm them.
