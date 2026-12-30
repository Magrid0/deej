# AGENTS.md

deej is a hardware volume mixer: an Arduino with sliders sends their positions over USB serial, and this Go program
applies them to app volumes. A GTK window and a DankMaterialShell widget show the board live, and the window changes
settings. This is a fork of [omriharel/deej](https://github.com/omriharel/deej) that improves Linux
support, mainly for a headless setup on Arch with PipeWire and the niri compositor. Work happens on the
`linux-autodetect-current-window` branch; `master` follows upstream.

**Keep this file up to date**: when a change affects anything described here, update it in the same change. Describe how
things are now and why; what changed belongs in commit messages.

## Commands

Run from the repository root. Always use `-tags headless` on Linux: without it the tray icon needs GTK, AppIndicator and
webkit2gtk-4.0, which aren't all installed here.

```sh
go vet -tags headless ./... && go test -tags headless -race ./...
GOOS=windows go vet ./pkg/deej ./pkg/deej/cmd     # the shared code must keep compiling for Windows

# end-to-end: real binary, private PipeWire, fake board, fake niri. safe to run at any time, takes ~50 s. its two parts run
# at the same time, --volumes or --clients runs just one
CGO_ENABLED=0 go build -buildvcs=false -tags headless -ldflags "-X main.buildType=local" -o deej-dev ./pkg/deej/cmd
pkg/deej/scripts/linux/e2e-test.py ./deej-dev     # --keep keeps the logs, further arguments go to deej
```

Run the end-to-end test after touching serial, session or config code. Most past bugs were about timing or about how
PipeWire behaves, which unit tests don't show.

`GOOS=windows go build` fails with "unknown relocation type 7" on recent Go versions because of the bundled
`rsrc_windows.syso`. That's not caused by the code; it links with `GOTOOLCHAIN=go1.21.13`.

To try a build with the real board, stop the service first (the port can only be opened once):

```sh
systemctl --user stop deej.service
(cd ~/.config/deej && DEEJ_NO_TRAY_ICON=1 /path/to/repo/deej-dev --verbose)
systemctl --user start deej.service
```

## Code map

The daemon is in `pkg/deej`, with the entry point in `cmd/main.go`. The UIs are in `gui`.

| File | Purpose |
| --- | --- |
| `deej.go` | Creates, starts and stops everything |
| `config.go`, `slider_map.go` | Config loading, file watching, slider to target mapping |
| `config_save.go` | Changes settings in the config file while keeping everything else in it |
| `brightness.go` | `deej.brightness`, through `ddcutil` |
| `control.go` | Socket for the UIs: live state, changing settings |
| `recent_apps.go` | Remembers which apps have played something, for the window |
| `levels_linux.go` | Measures how loud apps are, for the UIs |
| `serial.go` | Connects and reconnects to the board, parses its lines, emits slider events |
| `serial_port_linux.go` | Finds the board for `com_port: auto` through sysfs |
| `serial_open_linux.go`, `serial_open_other.go` | Opens the port |
| `session_map.go` | Finds the sessions for a target and applies volumes |
| `session_finder_linux.go`, `session_linux.go` | PulseAudio protocol: listing sessions, change events, volumes |
| `util/util_linux.go` | niri IPC for `deej.current`, process names |
| `*_windows.go`, `tray.go` | Upstream's Windows and tray support. Not tested in this fork |
| `gui/deej-gui`, `gui/deej_gui/` | Settings window: `client.py` (socket), `board.py` (drawing), `targets.py` (names, icons), `window.py` |
| `gui/dms-plugin/` | DankMaterialShell bar widget. Right-clicking a knob assigns an app, everything else is view-only |

## How it works, and why

### Serial

- Lines look like `512|1023|0|7|300\r\n`, sent about every 30 ms. Lines with malformed or >1023 values are dropped, since
  those would otherwise turn into volumes of up to 977%. A different number of sliders is only believed after 3 lines
  in a row, because corrupted lines can lose or gain a separator.
- The port is opened with `TIOCEXCL`. Wine/Proton probes serial ports when games start, which changes the terminal
  settings for everyone and made deej lose its connection about 8 times per game launch. The downside is that deej has to
  be stopped to flash the board.
- Slider values survive a reconnect, so losing the connection doesn't cause any volume changes by itself.
- Opening the port resets the board (as with any Arduino Nano), so it takes ~0.6 s until the first line.

### Sessions

- After `initialize`, all session map state belongs to the goroutine in `sessionMap.run`, so there are no locks. Other
  goroutines communicate with it through channels (`requestRefresh`, config reloads, slider events).
- An app only has a session (sink input) while it has an audio stream. If a slider moves while there's none, its value is
  kept in `pendingVolumes` and applied when the session appears. This is also what sets the volumes after logging in,
  when deej starts before PipeWire has any devices.
- PipeWire sets a new stream's initial volume shortly *after* announcing it, undoing what deej has just set. That's why
  volumes get checked for another 2 seconds (`sessionSettleTime`), also if the session was there already when the slider
  moved, because it could be brand new. After that, deej leaves the volume alone until the slider moves, so it doesn't
  fight with other volume controls.
- New streams start with the last volume that deej has set for their app (`targetVolumes`). PipeWire remembers
  volumes by stream name, so e.g. Discord's pings would be at 100% during a quiet call.
- PulseAudio events trigger refreshes, except those about volume changes: deej causes these itself. When the connection is
  lost, refreshing reconnects, and gets retried every second. Refreshing on slider moves (every 45 s, or if a target isn't
  found) is mostly there for Windows, which has no events.
- `github.com/jfreymuth/pulse` must stay at v0.1.3 or newer. Requests never return after losing the connection in older
  versions.
- `master` and `mic` look up the current default device each time they're used. PipeWire's `auto_null` placeholder sink
  doesn't count as one.

### Names and targets

- A session's name is its `application.process.binary`, or else `application.name`, `media.name` or `node.name`. It also
  goes by its application name and, if properties are missing, the names of the process that owns the client. Example:
  Tauon has no properties on its stream, but can be addressed as `tauon` or `tauonmb`.
- Names are compared without case, spaces and punctuation: `Watch_Dogs 2` is `WatchDogs2`.
- `deej.current` looks for sessions by the focused window's `app_id`, then its process names, then its title, and stops at
  the first of these that matches something. Process names can be shared by unrelated apps (`electron`,
  `wine64-preloader`), and for XWayland apps niri's PID can be that of `xwayland-satellite`.
- Windows of Proton games are called `steam_app_<id>`, while their streams only mention the `.exe` and
  `wine64-preloader`. The link between them is `SteamAppId` in the environment of the process that owns the stream, so
  sessions also go by `steam_app_<id>` (see `SteamWindowNames`). Such names work in the config, too. Plain Wine doesn't
  need this, since it calls windows like their `.exe`.
- `deej.current` leaves apps alone that have their own slider, since the two would fight each other. `focused` in the control
  socket's `apps` still includes them.
- If that leaves nothing in the focused window, `deej.current` goes through the other windows, latest first, so a game can still be
  turned down after switching to a chat. niri knows when each window was focused (`focus_timestamp`), so deej doesn't have to keep
  track. Titles don't count for these windows. Older versions of niri don't have this, and just control the focused window.
- Popups (bars, launchers) take niri's focus without being windows, so `FocusedWindow` is empty while deej's own widget is
  open. The active window of the focused workspace is used then.
- Special targets that can be anywhere (`movesGradually`: `deej.current` and `deej.brightness`) change from their actual value
  instead of jumping to the slider's position (`moveGradually`). Both meet at the end of the slider at the latest, and behave
  like any other target from then on. This needs no tracking of focus changes.
- `deej.brightness` controls all monitors that support DDC/CI. `ddcutil` takes ~0.1 s per command, so it has its own goroutine,
  and slider moves are combined in the meantime. The brightness is read again before the first move after a while,
  and monitors are looked for again every 10 minutes (30 s if one is missing). Tests must
  use a fake `ddcutil` and never the real monitor.
- `deej.current` and `deej.brightness` ignore `Initial` slider events (startup, config reload), as these don't come
  from someone moving a slider.
- **Beta: dimming other monitors** (`dim_other_monitors`, off by default). `ddcutil` lists monitors that it can't control as "Invalid
  display", with their connector. The widget draws a see-through black layer on those, in `DeejWidget.qml`, that follows the
  brightness of the first controllable monitor. It never makes them look darker than about half as bright, and disappears if deej
  stops. The backlight stays the same, screenshots get darker, too, and changes by other programs are only noticed when the
  slider moves or a UI asks for the brightness. To remove the feature, revert the commit "Add dimming of other monitors (beta)".
- `$NIRI_SOCKET` is just the first socket to be tried, since the service can start before niri and outlive it.

### Config

- `config.yaml` is read from the working directory. `/usr/bin/deej` changes to `~/.config/deej` for that reason.
- Config fields get replaced on reload, so other files should read them through the accessors (`connection()`,
  `sliderMapping()`, `sliderBehavior()`).
- The directory is watched rather than the file, so that saving by replacing the file and symlinks work.

- Saving from the window edits the parsed YAML nodes of a freshly read file, so comments, unknown keys and manual changes
  survive. The encoder drops empty lines, which `restoreEmptyLines` puts back. The previous version is kept in
  `config.yaml.bak`. The change is applied by the same file watcher as manual edits, just without a notification.
- The config is read as YAML 1.1 but written by a YAML 1.2 encoder, so words like `yes` and `on` need explicit quotes
  (`ambiguousTextPattern`).
- Only changes to settings that affect volumes make the sliders apply again (`behavior`), so renaming one is harmless.

### Control socket

`$XDG_RUNTIME_DIR/deej.sock`, only accessible to the user. One JSON object per line. deej has the serial port open
exclusively, so this is the only way for UIs to see the board. It's optional: deej works the same if it can't be created.

| Direction | `type` | Content |
| --- | --- | --- |
| to deej | `watch` | `topics`: which of the messages below to get, replacing the previous choice. Sends the latest ones right away |
| to deej | `set` | `settings`: only what changes, see `configSettings`. Empty values remove a slider's setting |
| to UI | `result` | Answer to both, with the request's `id` and an `error` (empty if it worked) |
| to UI | `board` | `connected`, `port`, `problem`, available `ports`, deej's `version` |
| to UI | `config` | `sliders` (targets, name, color, alignment), `invert_sliders`, `noise_reduction`, `com_port`, `dim_other_monitors` |
| to UI | `positions` | `raw` (0-1023, before noise reduction) and `values` (resulting volumes) |
| to UI | `apps` | `apps` that are playing, `recent` ones that aren't any more (latest first), `targets`: which apps (or monitors) each configured target refers to now, and `focused` |
| to UI | `levels` | `levels`: how loud each slider's apps are, 0 to 1 from -60 to -6 dB |
| to UI | `dimming` | `monitors` to dim (`name`, `connector`), none if that's off, and the `brightness` to follow |

```sh
# needs socat
echo '{"type": "watch", "topics": ["board", "positions"]}' | socat -t 10 - UNIX-CONNECT:$XDG_RUNTIME_DIR/deej.sock
```

- Each client has at most one unsent message per topic, and newer ones replace it. A stuck UI never blocks deej.
- Session state still belongs to `sessionMap.run`. The control server asks it for a description 10 times per second, but
  only while someone watches `apps` or `levels`.
- `Describe` suggests the target for an app: its binary, or its application name if the binary is shared by many
  (`wine64-preloader`, `electron`).

- Recent apps are kept in `~/.local/state/deej/recent.json`. Notification sounds don't count.
- Levels are the average (RMS) of each app over 64 ms, 30 times per second, on a scale from -60 to -6 dB. That's after its volume:
  the maintainer wants meters to go higher when the volume does. `master` shows the loudest app, after the output's volume.
- Measuring happens on a separate connection that's only open while someone watches `levels`. Microphones are left out, since
  recording one turns on the desktop's microphone indicator. The recordings are called "monitor" so that DankMaterialShell ignores
  them.
- PipeWire doesn't answer requests to record a paused (corked) app until it continues. So these are left out, and recordings are
  started again if nothing arrives any more. After a timeout, the connection has to be closed to get rid of the recording.

### Window and widget

- The board is drawn after the maintainer's: a grey junction box with three knobs above two. The positions are in
  `FIVE_KNOBS`; other numbers of sliders get plain rows. A full turn is assumed to be 300 degrees.
- The window saves every change immediately and offers to undo it. Adding an app that's on another knob moves it, since two
  knobs for the same app would fight each other.
- The outer ring is the sound meter, with a segment that holds the peak for a second. The maintainer wants it to look like real
  audio equipment, and disliked a spectrum around the knobs. The inner ring is the knob's position, and the dot on it marks the
  actual volume or brightness if that's somewhere else.
- Caps aren't put on the potentiometers at the same angle, so knobs can be calibrated (`slider_alignment`, in degrees). This only
  turns the drawn knob, the rings and values stay the same.
- The panel next to the board can be hidden. The window remembers that in `~/.local/state/deej/window.json`, since it's not
  something that deej needs to know.
- Volume and brightness replace each other on a knob, since they make no sense together.
- The widget only watches `board` and `dimming` until its popup opens.
- Every bar has its own instance of the widget. `claimDimming` makes sure that only one of them draws the layers.
- After installing a new version of the widget, `dms ipc call plugins reload deej` loads it without restarting the shell. Keep
  everything in `DeejWidget.qml` for this to work, since a running shell doesn't notice added or changed files next to it.
  If reloading fails, the widget is disabled until `dms ipc call plugins enable deej`.
- To try changes: `gui/deej-gui` uses the code next to it and connects to the running deej. For the widget, link
  `gui/dms-plugin` to `~/.config/DankMaterialShell/plugins/deej`, and remove that link afterwards.

### Logging

`buildType` (set through `-ldflags`) decides: `dev` or nothing is debug level with colors and stack traces, `release` logs
to `logs/`, and anything else (`arch`, `headless`, `local`) is info level for the journal. `--verbose` adds debug logs.

## Slider config

Normally changed with the window (`deej-gui`). In the file:

```yaml
slider_mapping:       # numbers start at 0
  0: master           # or mic, deej.current, deej.unmapped, deej.brightness
  1: [firefox, mpv]   # a group: every app in it gets the same volume
  2:
    - discord
    - spotify
```

A single name followed by list items (`2: discord` and then `- spotify`) is invalid YAML. Changes apply on save.

With `com_port: auto`, exactly one known USB serial adapter must be connected. Otherwise set `usb_vid`/`usb_pid`.

## Arch package

`packaging/arch` builds `deej-git`, which provides and conflicts with `deej`.

```sh
cd packaging/arch
makepkg -sif          # not as root; asks for the sudo password to install
systemctl --user daemon-reload
systemctl --user restart deej.service
```

- **It packages the latest local commit**: uncommitted changes aren't included, and pushing isn't necessary.
- makepkg updates `pkgver` in the PKGBUILD by itself. Commit and push that too, after building the package.
- If makepkg fails with "is not a clone of" or "unable to normalize alternate object path" (after moving the repository),
  delete its caches: `rm -rf src pkg deej-git`. All of these, and the built packages, are ignored by git.
- `.SRCINFO` is only needed for publishing to the AUR, and outdated: it still has GitHub as the source. Don't regenerate it
  as is, since that would put the local path of this repository in it.
- To go back to an older version: `sudo pacman -U deej-git-<version>-x86_64.pkg.tar.zst`.

| Installed file | Purpose |
| --- | --- |
| `/usr/bin/deej` | Launcher, creates `~/.config/deej/config.yaml` if it's missing |
| `/usr/lib/deej/deej` | The actual binary |
| `/usr/lib/systemd/user/deej.service` | User service |
| `/usr/bin/deej-gui`, `/usr/lib/deej/gui` | Settings window. Its GTK dependencies are optional |
| `/usr/share/applications/io.github.magrid0.deej.desktop` | Its launcher entry |
| `/etc/xdg/quickshell/dms-plugins/deej` | Widget, in DankMaterialShell's directory for system plugins |
| `/usr/share/deej/config.yaml` | Default config. Upgrading or removing the package never touches the user's |

The service is deliberately not `PartOf=graphical-session.target`: it's started by `default.target`, so it would be stopped
when logging out of niri but not started again by logging back in.

## Troubleshooting

```sh
systemctl --user status deej.service
journalctl --user -u deej.service -f
ls -l /dev/serial/by-id/; fuser -v /dev/ttyUSB0     # is the board there, and who's using it?
pactl list sink-inputs | grep -E 'Sink Input|application|media.name'     # what an app calls itself
pactl get-default-sink; wpctl status
niri msg focused-window
```

- *"Can't connect to the board"* is logged once per reason, not for every attempt. "device or resource busy" means another
  program (or another deej) has the port open exclusively.
- *Is a knob working?* `deej-gui` shows its raw value live.
- *A slider does nothing*: compare the target's name to what `pactl` says while the app is playing.

## The maintainer's machine

Not about deej's code, but related to it. Last checked on 2026-12-30; verify before relying on it.

- Board: Arduino Nano clone (ATmega328P) with a CH340 (`1a86:7523`), 5 sliders, upstream's unmodified firmware. There's
  no reason to flash it.
- Monitors: LG ULTRAGEAR (DP-3, supports DDC/CI) and HP S2031 (HDMI-A-1, doesn't).
- Sliders: `deej.brightness`, `firefox`, `deej.current`, `discord`, `[spotify, tauon]`.
- Outputs: Pebble V3 speakers (default), and KZ Castor IEMs on a Corsair VOID ELITE USB adapter (`1b1c:0a53`), which
  WirePlumber renames to "KZ Castor Pro".

### Microphone audible in the IEMs

The Corsair adapter has two controls called "Headset Playback Volume", and PipeWire picks the wrong one as its volume:

| Control | Actual purpose | Range | Should be |
| --- | --- | --- | --- |
| `numid=7` (index 0) | Microphone sidetone | 0-4096 (0 to +16 dB) | **0** |
| `numid=9` (index 1) | Headphone volume | 0-55 (-50 to +5 dB) | 50 (0 dB). 55 can be too loud or clip |
| `numid=5` | Automatic gain control | on/off | off |

So changing the volume, for example with deej's master slider, made the microphone audible. This is fixed outside of this
repository, and rebuilding deej has no effect on it:

1. `~/.config/wireplumber/wireplumber.conf.d/52-corsair-no-sidetone.conf` is the actual fix. It sets
   `api.alsa.soft-mixer = true` for the card, so that PipeWire changes the volume in software and leaves the controls alone.
2. `~/.config/alsarestore.sh` sets `numid=7` to 0 and `numid=5` to off. niri runs it on login (`spawn-at-startup`), just in
   case. The older version (`.bak`) restored the state of all cards from `~/.config/micloopoff.state`.

If it comes back:

```sh
grep -l 1b1c:0a53 /proc/asound/card*/usbid        # card number, it can change. 4 is used below
amixer -c 4 cget numid=7                          # should be 0, also after changing the volume
pw-dump | grep api.alsa.soft-mixer                # should be true
pactl list short sinks                            # does the name still match device.name in the WirePlumber rule?
systemctl --user restart wireplumber && ~/.config/alsarestore.sh
```

To undo the fix, remove the WirePlumber rule, restore `alsarestore.sh.bak` and restart WirePlumber.
