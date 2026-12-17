# Session control

The `neferwl` CLI connects to a session's [control socket](dev/control.md)
to query state, run actions, send input and capture frames. Commands can target
a temporary session, a [persistent server](server.md) or, with an
[allowlist](#the-desktop-session), the desktop.

## Sessions

A session is one headless compositor with its own Wayland display, control
socket, state and captures.

```sh
neferwl session new --id demo --ttl 10m     # start a session, print its readiness JSON
neferwl session ls                          # list live sessions
neferwl session rm demo                     # stop it
```

`session new` starts the compositor detached and prints one JSON line once it
is ready:

```json
{"id":"demo","wayland":"wayland-3","control":"/run/user/1000/neferwl/sessions/demo/control.sock","display":":2"}
```

`display` is the X11 display, empty with `--no-xwayland`. `--env` prints
`NEFERWL_SESSION=` and `WAYLAND_DISPLAY=` lines instead.

| Flag | Default | Meaning |
|---|---|---|
| `--id ID` | random | Session ID |
| `--profile` | `ephemeral` | `ephemeral` or `persistent`; see [Headless and server mode](server.md#profiles) |
| `--size WxH[,WxH...]` | `1920x1080` (ephemeral) | Output sizes, laid out left to right (`HEADLESS-1`, `HEADLESS-2`, ...) |
| `--config PATH` | XDG default | Config file; use a throwaway one for tests |
| `--ttl DURATION` | none | The session exits after this time |
| `--start-timeout DURATION` | `30s` | Give up if the session is not ready in time |
| `--dbus-session` | off | Keep the parent D-Bus session bus (removed by default) |
| `--env` | off | Print shell assignments instead of JSON |

Compositor flags go after `--`, for example
`neferwl session new --id demo -- --no-xwayland --no-terminal`. The ephemeral
profile opens the configured terminal at startup unless `--no-terminal` is
given.

The session does not inherit the caller's `WAYLAND_DISPLAY`, `DISPLAY` or
session targets, so apps it starts never open on your desktop. Logs go to
`$XDG_STATE_HOME/neferwl/sessions/<id>/latest.log`.

`neferwl-server.service` runs the persistent [server](server.md) as the session
`server`.

## Targeting

Control commands pick their session in this order:

1. `-s ID`;
2. `NEFERWL_SESSION`;
3. `NEFERWL_CONTROL` (a control socket path);
4. the session whose Wayland display is `WAYLAND_DISPLAY`. This never picks the
   [desktop](#the-desktop-session).

Programs started inside a session get `NEFERWL_SESSION`, `NEFERWL_CONTROL` and
`WAYLAND_DISPLAY`, so `neferwl key` run from a session's terminal controls that
session. In scripts, always pass `-s ID`. Without a target, the command fails
and lists live sessions.

Start your own clients with the session's `wayland` display
(`WAYLAND_DISPLAY=wayland-3 foot &`), or let the compositor start them with
`neferwl -s demo do spawn foot`.

## Act, then observe

Each action or input command waits for its effect, then replies with what
changed:

```sh
neferwl -s demo do spawn foot --until 'window-mapped app_id=foot'
```

```json
{"ok":true,"done":"settled","diff":{"mapped":[2],"focus_from":1,"focus_to":2,"focus_changed":true},...}
```

| Command | Effect |
|---|---|
| `do ACTION [ARG...]` | Run a bind action or a `;` chain: `do 'mode resize; spawn notify-send resize'`, `do focus-workspace-next`, `do spawn foot` |
| `key COMBO` | Press and release a combination: `key Super+Return` |
| `type TEXT` | Type text with the session's keymap |
| `press COMBO`, `release COMBO` | Hold or release keys |
| `move X Y` | Move the pointer to global logical coordinates |
| `click [left\|right\|middle]` | Click a button (left by default) |
| `down [left\|right\|middle]`, `up [left\|right\|middle]` | Press or release a button (left by default), e.g. a pointer drag with `move` between them |
| `swipe 3\|4 up\|down\|left\|right` | Touchpad swipe |

Action names are the bind actions of the [configuration](config.md). Compositor
binds such as `Super+o` also work through `key`. These flags go before or after
the arguments:

| Flag | Default | Meaning |
|---|---|---|
| `--wait LEVEL` | `settled` | `committed`: the action is applied. `settled`: animations are done and windows have committed their new sizes. `presented`: the result is on screen. |
| `--until PREDICATE` | none | Also wait for `window-mapped app_id=APP`, `focused app_id=APP` or `unmapped id=N`. `window-mapped mark=NAME` holds once a window gains the mark, `focused mark=NAME` while the focused window holds it |
| `--target mark:NAME` or `--target id:N` | none | `do` only: run the action on the window with that mark or ID (see [below](#act-on-a-marked-window)) |
| `--timeout DURATION` | `10s` | Wait at most this long, up to `5m` |
| `--shot` | off | Capture every output once the result is presented |

`diff` lists mapped and unmapped window IDs, the focus change and the workspace
now shown on each changed output (`HEADLESS-1:2`). On timeout the command
prints `timeout` and exits with status 1. The reply still carries the partial
diff; the action may have run, so check the state before retrying.

Quote an action whose arguments start with `--`: `do 'spawn --mark music foot'`.

`--` ends flag parsing for arguments that start with a dash:
`neferwl -s demo move -- -640 0`, `neferwl -s demo type -- -x`.

There is no sleep command: hold keys with `press` and `release` and buttons with `down` and `up`, and wait with `--until` and `--wait`.

### Act on a marked window

`do --target mark:NAME ACTION` selects the window holding a [mark](config.md#marks). `do --target id:N ACTION` selects a mapped window by its positive decimal ID from `state.windows`. Both forms only match windows listed in `state.windows`; any other target is `no-target`. They run one action on the target without moving keyboard focus or switching the shown workspaces:

```sh
neferwl -s demo do 'spawn --mark music foot' --until 'window-mapped mark=music'
neferwl -s demo state | jq '.windows[] | select(.marks | index("music")) | .id'
neferwl -s demo do --target id:42 mark favorite # replace 42 with the reported ID
neferwl -s demo do --target mark:favorite close-window
```

- Allowed actions: `close-window`, `toggle-floating`, `toggle-fullscreen`, `toggle-window-stash`, `move-window-to-workspace N`, and `mark NAME`. N is a workspace of the window's own output, clamped as for the bind; the focus does not follow.
- Checks run in order: any other action, a chain or a malformed target returns `bad-request`; a locked session returns `locked`; no window matching the mark or ID returns `no-target`.
- `close-window` always closes the target, even in a hidden stash or under another window's fullscreen. `mark NAME` sets the mark on the target, removing it from any previous holder without changing focus or workspaces. The remaining actions do nothing, and reply ok, when the target cannot take its workspace's focus: it is in a hidden stash, under another window's fullscreen, or a held fullscreen member. A floating target is raised.
- `move-window-to-workspace N` does nothing when workspace N has a fullscreen window or the target is fullscreen. It moves the window without changing the focus or scrolling either workspace; in a fixed layout, a maximized column on workspace N is restored, as for any new window there.
- Targeted actions do not close the window switcher or take the keyboard from a launcher.
- While the overview is open on the window's output, nothing happens.

## Observe state

```sh
neferwl -s demo state                      # outputs, workspaces, windows, focus
neferwl -s demo state | jq '.windows[] | {id, app_id, workspace, visible}'
neferwl -s demo query state                # the same state inside a reply envelope
```

The state has the shape of the desktop [state file](desktop.md#state-for-scripts)
and never contains window titles. It also gives every output's `x`, `y`,
`width`, `height` and `scale`, and every floating window's `rect`.

To follow changes, `subscribe` streams the state over the socket, one JSON line
per change. The first line is the ack and the next one is the full state.
Every later state line has the `rev` of its state, the `prev` it follows and
`changed`, the parts that differ (`focus`, `window`, `workspace`, `geometry`, `other`). A reply to an action
carries the `rev` of the state it describes, so a script can wait for that
`rev` on the stream.

```sh
SOCK=$XDG_RUNTIME_DIR/neferwl/sessions/demo/control.sock
{ echo '{"id":1,"op":"subscribe"}'; sleep infinity; } | socat - UNIX-CONNECT:$SOCK |
  jq -c 'select(.event == "state") | {rev, prev, changed}'
```

The stream also sends `{"event":"input"}` for non-control input, including
physical input, Wayland virtual input and text committed by an input method
(not its preedit). Control-socket injection does not produce this line, even
when an input method grabs the injected keys and commits text for them.
Pending input coalesces, and subscribers receive none while locked or without
`read`. For privacy, it exposes only activity timing: at most one line per
100 ms, the same rate limit as input-idle notifications. It carries no key,
text, button or pointer data. The `hello` reply lists supported stream kinds in
`events`; check for `input` before relying on it.

A server holds 8 subscriptions at most (`busy`), and closes a subscriber
it cannot write a line to within 2 s. See
[Subscriptions](dev/control.md#subscriptions) for the lines.

## Captures

```sh
neferwl -s demo shot                       # every output
neferwl -s demo shot --output HEADLESS-1   # repeat --output for several
neferwl -s demo shot --inline              # also return base64 PNG data
```

A shot waits for the next presented frame and writes one 8-bit sRGB PNG per
output under `$XDG_RUNTIME_DIR/neferwl/sessions/<id>/shots/`. The reply lists
`{output, path, seq}` for each, where `seq` is the presented scene. `--shot` on
an action captures its result in the same round trip. Single shots do not show
the cursor. If a requested output disappears while waiting, the reply reports
`bad-request` and still includes shots for surviving outputs whose scenes have
presented. Presentation waits without shots still succeed when an output is removed.

### Every frame and video

```sh
neferwl -s demo shot --every-frame                   # start writing frames
neferwl -s demo swipe 4 down --wait presented
neferwl -s demo shot --stop                          # stop and close the index
frames="$XDG_RUNTIME_DIR/neferwl/sessions/demo/shots/frames"
ffmpeg -f concat -safe 0 -i "$frames/frames.ffconcat" -vf "fps=60,format=yuv420p" -c:v libx264 -crf 18 demo.mp4
```

Continuous capture writes `frame-NNNNNN.png` per presented frame, `latest.png`
(a hard link to the newest frame) and `frames.ffconcat` with the frame timing.
`--dir DIR` selects another directory and `--output NAME` limits capture to
that output. With several outputs, each gets a subdirectory named after it.
The directory grows until `shot --stop`. Starting on an output that is already
recording returns `bad-request`, and an unwritable directory returns
`capture-failed`. If a write fails later, that output stops recording and the
compositor logs a warning.

On an HDR output, `--every-frame --raw` also writes `latest-pq.png`, the newest
frame in raw PQ.

## Runtime outputs

```sh
neferwl -s demo output add 1280x720@60 --name side
neferwl -s demo output rm side
```

An added output lasts until `output rm` or the end of the session. The reply
comes once the state lists or drops it. `--edid-id ID` gives the runtime
output a monitor identity for tests: it is placed and focused like a physical
monitor and its workspaces return to it on replug; it stays virtual for output
management.

## The desktop session

On a DRM session, NeferWL serves a control socket registered as the session
`desktop`, only when you set `control.desktop = on` in your config. It is off
by default, read at startup only: a config reload never starts or stops the
socket, so restart NeferWL after changing it. Without it, `neferwl -s desktop`
fails with an error naming `control.desktop`. Reach the socket only by name:

```sh
neferwl -s desktop state
NEFERWL_SESSION=desktop neferwl do focus-workspace-next
```

- The `WAYLAND_DISPLAY` fallback never picks it, so a client that inherited the
  desktop's display does not control it by accident.
- Programs the desktop starts do not get `NEFERWL_SESSION` or
  `NEFERWL_CONTROL`.
- `neferwl session rm desktop` is refused.
- The [state file](desktop.md#state-for-scripts) keeps its path.
- If another desktop session is live, this one serves no control socket.

Unlike a headless session, the desktop gives a client only the rights the
allowlist grants its program. Two locks guard it: your opt-in
(`control.desktop`) and the root-owned [allowlist](#the-allowlist). The config
file is writable by your user, so the opt-in is a switch, not a security
boundary; the allowlist is what limits programs.

### The allowlist

`/etc/neferwl/control-allow` lists the programs that may use the desktop
socket and what each may do. One program per line:

```text
# <absolute executable path> <cap>[,<cap>...]
/usr/bin/waybar       read
/usr/local/bin/mybar  read,act
/opt/tools/automate   read,act,input,capture,admin
```

- Caps are `read`, `act`, `input`, `capture` and `admin`. `input` requires
  `admin`.
- Blank lines and lines starting with `#` are ignored.
- A relative path, an unknown cap, a repeated program, a line without caps or
  `input` without `admin` voids the whole file.
- The file must be owned by root, not writable by group or others, and sit in
  directories that are real, root-owned and not writable by others. Otherwise
  it is invalid.
- A missing or invalid file grants nothing, and the compositor logs why. A
  client can still send `hello` and gets `"caps":[]`.
- The compositor reloads the file when it changes, including for connections
  that are already open.
- Entries must be real paths. A symlinked or missing entry is logged as a
  warning.

### What each cap allows

| Cap | Allows |
|---|---|
| `read` | `query state`, `--until` predicates, and the `state`, `diff` and `late` fields of replies |
| `act` | `do` with actions that start no program |
| `input` | `key`, `type`, `press`, `release`, `move`, `click`, `down`, `up`, `swipe` |
| `capture` | `shot`, and `--shot` on an action |
| `admin` | `do spawn`, `do stash`, `do spawn-terminal`, `do quit`, `do focus-mark NAME COMMAND`, and any action that would start a program (below) |

A request without `read` still works, but its reply carries no state.

`admin` is also needed when an action starts a program on its own: the stash
terminal, slots, and the terminals of `terminal.auto-open`. A client without
`admin` that closes a window or switches workspace never makes the compositor
start one; the compositor skips it and does not queue it.

`hello` returns the caller's caps and only the commands it may run. A request
beyond the caller's caps is refused with `forbidden`.

On the desktop, `output add`, `output rm` and continuous shots
(`shot --every-frame`) are refused with `bad-request`, for every client.

### Locked desktop

While the desktop is locked (`ext-session-lock-v1`), `query`, `do`, input and
captures end with `locked`, and so does `quit`. Pending action, input and
output waits end with `locked` the moment the lock engages. Connections stay
open and requests work again after unlock. State subscriptions are suspended:
each gets a `locked` line, no state, and a full-state line after unlock.

Headless sessions are unchanged: their creator holds every cap, the admin-only
actions are the same list, and `quit` still works while locked.

## Security model and limits

The desktop control socket is reachable only by processes of the session user
(same uid). The root-owned `/etc/neferwl/control-allow` decides what each one
may do. With no entry, a client can only ask `hello` and gets `[]`.

**Identity.** A client is identified by the executable file its process runs
(device and inode), checked against the listed path as the compositor sees it.
A copy, or a bind mount inside a private mount namespace, never matches; a
symlink to the listed file is the listed file. A listed path that is itself a
symlink grants the file it points to (the compositor warns about such
entries). The identity is pinned when the connection is accepted: a client
that later runs another program loses every right. A reload of the file
applies to open connections.

**What it protects against.** A same-user program that is not listed using the
socket directly, impersonating a listed path, or running another program on a
connection it already has.

**What it does not protect against.** An entry trusts every process of the
user that can run the listed program or take over its execution:

- running it with its own arguments, so never list a shell, an interpreter or
  a general CLI such as `neferwl` itself unless every same-user process should
  hold those rights;
- injecting code into it (`LD_PRELOAD`, ptrace, or `pidfd_getfd` on one's own
  child);
- connecting and then running a listed program before the compositor accepts,
  which a same-user process can force by briefly stopping the compositor
  (`SIGSTOP`).

The allowlist limits accidental and casual use by unlisted programs. It is not
a boundary against hostile code that already runs as the session user.

**State file.** The desktop still writes
`$XDG_RUNTIME_DIR/neferwl/<display>.json` for bars and scripts. Every
same-user process can read it, and it keeps updating while the desktop is
locked. `read`, and refusing `query` while locked, only apply to the socket.

**`act` and auto-open.** With `terminal.auto-open=all`, an `act` client that
closes the last window of a visible workspace can make the configured terminal
open, exactly as a user closing that window would. It cannot choose the
command.

### Headless sessions

- The socket and its directory are private to the user (`0600`, `0700`), and
  the compositor checks the peer's uid with `SO_PEERCRED`. Any process of the
  same user gets full control, including input and captures; other users are
  rejected.
- While the session is locked (`ext-session-lock-v1`), actions, input and
  captures are refused with `locked`, and continuous capture writes no frames.
  `quit` is still accepted so `session rm` can stop a locked session. Same-uid
  access does not bypass the lock.

## Limits

- On a DRM desktop, only listed programs reach the socket, and runtime outputs
  and continuous shots are unavailable; see [the desktop session](#the-desktop-session).
- Single shots are 8-bit sRGB; raw PQ is only available with `--every-frame`.
- On a device without sync-file export (software Vulkan such as lavapipe, in
  CI or VMs), shots are read back on the CPU: slower, same pixels.
- At most 64 requests wait at once per session; more get `busy`.

Injection requests accept at most 4096 text runes, 256 combo bytes, and 8192 translated input events (excluding the device announcement); larger requests return `bad-request`.
