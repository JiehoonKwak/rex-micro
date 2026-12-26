# Shortcuts fire with Rex in front

- Covers: `internal/macos/`, `internal/daemon/effects.go`, `internal/daemon/follow.go`, `internal/daemon/press.go`, `internal/engine/engine.go`, `internal/config/config.go` @ unconfirmed
- Tier: gui
- Why GUI: macOS delivers the shortcut to the app receiving keyboard input. A successful post cannot prove Rex switched tabs.
- Foreground: user
- Positive control: a known working next-tab shortcut selects the expected tab and previous-tab restores the original.
- Negative control: compare two inspections without pressing anything. Reject the unchanged window as a successful switch, even if the final window matches the original.

## Driving it

1. Arrange about 30 seconds with Rex in front. Ask before changing foreground and restore the previous app afterwards. Without permission, skip and report the live result unverified. Never probe by sending a shortcut into another app. Two joystick fixes passed CLI checks but failed on the pad (2026-11-09).
2. Check the macOS menu bar and `rex-micro status --json`. A visible Rex window can sit behind Finder even when Finder has no windows. Allow the daemon to poll, then require `front_app` to name Rex (including Rex Beta), `accessibility` to be `granted`, and the expected `layer` and, for a program match, `program`. A persistent mismatch with the observed app or layer fails the check.
3. Use `rex-micro keys` and the active config to verify two reversible **shortcut** bindings, e.g. next and previous tab (`cmd+shift+]` and `cmd+shift+[`). Check both tabs keep the same bindings. A browser-only example, a Rex action or a pane `key` cannot test macOS posting. Skip if no safe pair exists.
4. Choose a shown session with two tabs. Save `shown_pane` and confirm the session, focused pane and original `active_window_id` against Rex and `rex session inspect SESSION --json` (use `rex -S HOST` for a remote session). Run the negative control. Record the other window's ID.
5. Recheck foreground and bindings before each press. Run `rex-micro press NEXT_KEY` and inspect again after Rex settles. Require the other ID and that tab on screen. Only then press the reverse key and require the original ID and pane. Save all three observations. On interruption or failure restore the saved view using the skill's focus/select steps.

A skipped shortcut in the press log after an app or program change means the run did not exercise posting. Recheck the setup. With stable context and permission, a skipped or ineffective press fails. Exercise the race safely with `go test ./internal/daemon -run '^TestShortcutSkippedWhenAnotherAppCameToFront$'` (fake poster, changed app and changed program).
