<p align="center">
  <img
    src="docs/media/hero.png"
    alt="rex-micro: a Codex Micro whose Agent Keys show the state of agent panes in Rex"
    width="100%"
  >
</p>

# rex-micro

Use a [Work Louder Codex Micro](https://worklouder.cc) or **Creator Micro 2** as a controller for the Rex terminal. It doesn't need the Work Louder Input app or ChatGPT.

- **Agent Keys follow your agents.** Each of the six keys tracks a pane running Claude Code, Codex or another agent, on this Mac or any Rex host it connects to, and shows its state in color. Press a key to jump to that agent's session and pane, or double-press to also zoom it.
- **Answer from the pad.** APPROVE sends Enter and REJECT sends Escape to the focused pane. The stick moves focus between panes, and the dial scrolls.
- **Make every key yours.** Bind any key, dial turn or stick direction to a Rex action, a key press, text, a `rex` command or a shell command. Add as many layers as you like and switch between them with the dial, or store up to six on the pad so its touch sensor switches them and its LEDs show the active one.
- **See what the keys do.** Hold the dial and the active layer's keys appear on screen, shaped like the pad, without taking focus.

<p align="center">
  <img
    src="docs/media/demo.gif"
    alt="Demo: an agent asks for permission, its key turns amber, one press jumps there and APPROVE answers"
    width="100%"
  >
</p>

## Install

```sh
brew install JiehoonKwak/tap/rex-micro
rex-micro service install
rex-micro doctor
```

macOS asks once whether rex-micro may receive keystrokes. Allow it under **System Settings → Privacy & Security → Input Monitoring**. The pad sends its keys over a private HID channel, and macOS treats reading that channel as input monitoring.

macOS ties that permission to the executable's path and signature. The service runs a copy at `~/Library/Application Support/rex-micro/bin/` and refreshes it within 30 seconds of a `brew upgrade`, so you grant the permission only once. Releases are signed with the same self-signed certificate every time. A build you sign yourself, or an ad-hoc build, asks again after each change.

The Work Louder Input app and the ChatGPT desktop app also drive the pad, so quit Input. ChatGPT has no setting to let go of the pad, but it only talks to the pad while it has Input Monitoring: switch ChatGPT off under **Input Monitoring** and restart it. ChatGPT keeps working; you lose only its global dictation and modifier-only shortcuts such as Fn. `rex-micro doctor` warns while either app runs and reports when another app has changed the lights.

rex-micro only sees keys that still have their factory keycodes on the pad's first layer. If you remapped a key in Input, for example MIC to a dictation shortcut, that key keeps typing its shortcut, and `rex-micro test` lists it as handled by the device.

Requirements: macOS 13 or later, the Rex app, and either a Codex Micro or a Creator Micro 2 connected by USB-C or Bluetooth. On Creator Micro 2, switch to the firmware-generated Codex/ChatGPT layer to send the vendor key events and show the six Agent Key lights. Keep `[pad] layers = "off"` unless you explicitly want rex-micro to replace the device keymap with synchronized layers. rex-micro runs the `rex` CLI of the Rex server that is running, so it always matches the server's version, even right after a Rex update; `REX_MICRO_REX=/path/to/rex` overrides that.

<details>
<summary>Without Homebrew</summary>

```sh
git clone https://github.com/JiehoonKwak/rex-micro && cd rex-micro
go build -o ~/.local/bin/rex-micro ./cmd/rex-micro
rex-micro service install      # starts at login via launchd
```

</details>

<details>
<summary>Verify a download</summary>

Releases are immutable and carry a build attestation. Check that a tarball was built by the release workflow from its tag, and that it belongs to that release:

```sh
gh attestation verify rex-micro_X.Y.Z_darwin_universal.tar.gz -R JiehoonKwak/rex-micro \
  --signer-workflow JiehoonKwak/rex-micro/.github/workflows/release.yml \
  --source-ref refs/tags/vX.Y.Z
gh release verify-asset vX.Y.Z rex-micro_X.Y.Z_darwin_universal.tar.gz -R JiehoonKwak/rex-micro
```

</details>

## Default layout

| Control          | Action                                                                                    |
| ---------------- | ----------------------------------------------------------------------------------------- |
| Agent Keys       | Jump to that agent's pane. Double-press to also zoom it.                                  |
| FAST             | Zoom the focused pane                                                                     |
| APPROVE / REJECT | Send Enter / Escape                                                                       |
| SPLIT            | Split the focused pane                                                                    |
| CODEX            | Send Enter                                                                                |
| MIC              | Unbound by default; bind your dictation tool here                                         |
| Stick            | Move focus up, down, left or right                                                        |
| Dial             | Turn to scroll (Page Up / Page Down); press to open Rex's Activity; hold to show the keys |

Agent Key colors:

| Color            | State                                    |
| ---------------- | ---------------------------------------- |
| Blue, breathing  | working                                  |
| Amber, breathing | waiting for you (permission or question) |
| Red, breathing   | error                                    |
| Green            | done                                     |
| Dim white        | idle                                     |
| Off              | no agent assigned                        |

A blocked agent may say what it waits for (permission, question or auth); `blocked_permission = { ... }` and the like under `[lighting.states]` give that kind its own look.

## Configuration

```sh
rex-micro edit           # full-screen editor: press a control on the pad to pick it
rex-micro config init    # or write ~/.config/rex-micro/config.toml yourself
rex-micro keys           # what every key does, per layer
```

`rex-micro edit` shows the pad. Press a key, turn the dial or push the stick to select that control, then choose what each gesture does from a searchable list of Rex actions, key presses, shortcuts, text and commands. The layer menu (`l`) adds, renames, colors and deletes layers and sets when a layer turns on by itself. The editor changes only the lines it must, so your comments stay.

The daemon reloads the file when you save it. The [default config](internal/config/default.toml) documents every setting and ends with example layers to uncomment: sessions and tabs, a browser layer, and Copy Mode on the stick and dial. Here is a second layer for tools and a push-to-talk MIC key:

```toml
[[layer]]
name = "agents"
color = "#8B5CF6"

[layer.keys]
# A dictation app on a modifier hotkey: hold it as long as MIC is held, so the
# app tells a tap (toggle) from a hold (push-to-talk) itself.
MIC = { shortcut = "right_option", held = true }
# One with start/stop URLs instead:
# MIC = { down = { shell = "open -g 'myapp://dictation/start'" }, up = { shell = "open -g 'myapp://dictation/stop'" } }

[[layer]]
name = "tools"
color = "#06B6D4"

[layer.keys]
ACT06 = { rex = ["run", "--", "lazygit"] }
ACT07 = { action = "pane.split.right" }
ACT08 = { key = "ctrl+c", target = "agent" }
AG00  = { builtin = "session.1" }

[[layer]]
name = "browser"
color = "#22C55E"
match = { app = "Google Chrome" }   # on whenever Chrome is in front

[layer.keys]
ENC_CW = { shortcut = "cmd+shift+]" }   # next tab
ENC_CC = { shortcut = "cmd+shift+[" }   # previous tab
```

A binding is one of: a Rex action, key presses to a pane or agent, a keyboard shortcut (a lone modifier works as a dictation hotkey), text (add `submit = true` to paste and press Enter atomically on Rex 1.0.2+), `rex` CLI arguments, a shell command, or a builtin such as `layer.next`. A key can also take one binding per gesture (`press`, `double`, `hold`, `down`, `up`). A layer can turn on by itself for the app in front or the program in the Rex pane you see, and the Agent Keys follow agent panes (in a fixed order or the Rex sidebar's Activity order), sessions or named slots. The [default config](internal/config/default.toml) shows every option with an example; `rex-micro config default` prints it.

A shell binding learns the key, the layer and the selected agent's pane through `REX_MICRO_*` variables. [Recipes](docs/recipes.md) use them to open the dev server an agent started, on any host, or to approve only a permission prompt.

Shortcut bindings need Accessibility: the daemon asks for it the first time your config uses one, and `rex-micro doctor` checks it.

### Seeing the keys

`{ builtin = "keys.show" }` puts the active layer's keys on screen, drawn as the pad looks in a dark room, over every app and without taking focus. On a `hold` (the default dial hold) they stay while the key is held; on a press, for five seconds or until the next pad input. Give a binding `label = "..."` to name it there and in the editor:

```toml
ACT06 = { shortcut = "cmd+shift+z", label = "Focus mode" }
```

An Agent Key is lit in its light's color and shows its state (a blocked agent by what it waits for), the session, the host when it is not this Mac, and the status message Rex's Activity shows (else the app). The dial is drawn as a knob with its turns on either side, and the stick with its four directions around it. On a layer above the first, the layer's own bindings glow in its color and the keys it leaves to the first layer stay unlit.

### Layers on the pad

The pad has layers of its own: the touch sensor at its bottom left cycles them, and three LEDs show which is on. Set

```toml
[pad]
layers = "sync"
```

and rex-micro stores one pad layer per `[[layer]]` (at most six). The touch sensor then switches rex-micro's layers, and a layer that turns on by `match` or the dial shows on the LEDs, so the dial press is free for something else. The keymap this replaces (what Work Louder Input wrote) is saved and written back when you set `layers = "off"`; do that before uninstalling. Quit Work Louder Input while sync is on, since it rewrites the pad's keymap.

A layout that keeps Rex in charge: leave the Agent Keys on agents in every layer (`[agents] always = true`), let layers turn on by `program` (lazygit, a diff tool) or `app` (a browser), and keep a hand-picked layer for things like moving between sessions and splits.

### Usage record

The daemon counts how often each binding is used, per day, in `usage.json` beside its socket, on this Mac only. `rex-micro usage` lists every binding of every layer with its uses over the last 30 days (`--days N` for another window), the days it was used on, and when it was last used, least used first, so the keys worth rebinding come first:

```text
layer agents
  KEY    GESTURE  DOES        USES  DAYS  LAST
  ACT09  press    Forward        0     0  never
  ACT07  press    Close pane     4     2  2026-12-09
```

A binding counts once per use (a push-to-talk's down and up are one), under the layer that binds it; a key rebound to another action starts from zero, a new label alone keeps the count. Nothing is counted while a `rex-micro press` runs. A `usage.json` that cannot be read is left as it is and never written over; `rex-micro usage` names it, and after you fix or remove it, `rex-micro service install` restarts the daemon to record again. Turn it off with

```toml
[usage]
record = false
```

## For agents

rex-micro ships an agent skill that teaches coding agents to edit this config safely:

```sh
rex-micro skill install            # ~/.claude/skills/rex-micro/SKILL.md
rex-micro skill install ~/.codex/skills
```

Then ask your agent something like "make the dial switch Rex tabs on a second layer".

## Commands

| Command                 | Purpose                                                                                        |
| ----------------------- | ---------------------------------------------------------------------------------------------- |
| `rex-micro edit`        | Edit bindings and layers on screen                                                             |
| `rex-micro doctor`      | Check Rex, the pad, permissions, the config and conflicting apps                               |
| `rex-micro status`      | Show the pad connection, the active layer and the pane each Agent Key follows                  |
| `rex-micro press KEY`   | Handle a key as if pressed on the pad (`--double`, `--hold`), to try a binding without the pad |
| `rex-micro usage`       | How often each binding was used, least used first (`--days N`)                                 |
| `rex-micro test`        | Guided hardware check: press each key and confirm the lights (`--lights` for the lights only)  |
| `rex-micro monitor`     | Print raw pad events                                                                           |
| `rex-micro lights demo` | Play the Agent Key colors (useful for recordings)                                              |

Logs: `~/Library/Logs/rex-micro.log`.

## How it works

The pad's keys don't send ordinary keystrokes. Every key, the dial and the stick report over a vendor HID channel (usage page `0xFF00`) as JSON-RPC, and the same channel drives the LEDs. rex-micro opens that channel with IOKit. It follows Rex through one long-running `rex do` script that rebuilds a snapshot of every pane's agent state inside the server when Rex reports a change (and every `[rex] poll` in case one was missed), and sends key actions back through the `rex` CLI. Protocol facts come from [FreeMicro](https://github.com/eliBenven/freemicro)'s reverse-engineered [PROTOCOL.md](https://github.com/eliBenven/freemicro/blob/main/docs/PROTOCOL.md) and from measurements on firmware 0.6.2: `device.status` reports the pad's layer (`layer_index`, counted from 1), `fs.read`/`fs.writebin` read and replace its `keymap.json`, and `host.focused_app` switches to the layer linked to an app. Pad layers rely on these.

## License

MIT. Not affiliated with Work Louder, OpenAI or Rex.
