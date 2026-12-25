# Configuration

NeferWL reads `~/.config/neferwl/config` (or `$XDG_CONFIG_HOME/neferwl/config`). Changes apply when you save, except `startup`, `xwayland` and `xwayland.xsettings`, which apply at the next start.

```sh
neferwl --config <path>            # use another file
neferwl validate-config [path]     # check a file
```

`validate-config` checks keys and values; it does not check drop edge actions against the layouts.

Missing keys use defaults. Empty keyboard values use the system setting. No startup commands or named workspaces are configured by default. The log lists changed keys after a reload.

## Format

- One `key = value` per line. `#` starts a comment.
- Lists are comma-separated; booleans are `on` / `off`.
- An invalid line logs a warning and keeps the default. If a key appears twice, the last one wins.

See [examples/config](../examples/config) for every key with its default.

## Keys

| Key | Default | Meaning |
|---|---|---|
| `keyboard.layout`, `.variant`, `.options` | empty | xkb names, e.g. `fr`, `caps:escape` |
| `keyboard.repeat-rate` / `.repeat-delay` | `25` / `600` | Repeats per second / delay in ms |
| `keyboard.cmd` | `super` | Modifier meant by `cmd` in binds: `super`, `alt` or `ctrl` |
| `terminal` | `$TERMINAL` or `foot` | Terminal command |
| `terminal.auto-open` | `first` | Open a terminal on the first workspace (`first`), on every empty one (`all`), or never (`off`) |
| `startup` | none | Commands run at session start, separated by `;` |
| `xwayland` | `builtin` | `off`, `satellite`, `builtin` or a satellite binary path |
| `xwayland.xsettings` | `on` | With `xwayland = builtin`, publish `Gtk/CursorThemeName`, `Gtk/CursorThemeSize`, `Xft/DPI`, `Gdk/WindowScalingFactor` and `Gdk/UnscaledDPI` to X11 apps through XSETTINGS (restart required); the scale is always announced as 1 (96 dpi) because X11 apps see logical sizes and neferwl upscales their windows; `off` leaves them to the apps |
| `background` | `#111111` | Background color |
| `font` | built-in Go Mono | Path of a `.ttf` or `.otf` font for all text the compositor draws (tab titles, drop and hint labels, window info); `~/` is your home. An unreadable file is a config warning; a file that does not load keeps the built-in font |
| `border.radius` | `0` | Corner radius in logical pixels, `0` to `64`; floats always, tiles only with gaps |
| `border.width` | `2` | Border width in pixels; `0` hides borders |
| `border.active` / `.inactive` | `#808080` / `#111111` | Border colors of the focused / other windows |
| `floating.dim` | `0.3` | Darkening behind floating windows and the overview, 0 to 1 |
| `layout.gaps` | `0` | Space between windows |
| `layout.max-columns` | `2` | Columns that share the screen |
| `layout.overflow` | `cascade` | What happens past `max-columns`: [`cascade`](#cascade) into bands below, `scroll` right, or `fixed` spiral split |
| `layout.<output>.max-columns`, `.overflow` | layout values | Per-output layout |
| `drop.window.<side>` | see [anchors](#moving-windows-with-the-pointer) | Drop on a window side (`center`, `left`, `right`, `top`, `bottom`) |
| `drop.gap` | `column` | Drop between two columns: `column` or `none` |
| `drop.edge.<side>` | `auto` | Drop on an output edge (`left`, `right`, `top`, `bottom`) |
| `drop.<output>.<key>` | global values | Per-output drop policy, e.g. `drop.DP-1.edge.right = stash` |
| `stash.width` | `80` | Width of the selected [stashed](#stash) window, in % of the screen (10–90) |
| `stash.gap` | `2` | Gap around the selected stashed window, in % (0–10) |
| `stash.dim` | `0.5` | Darkening of the stash neighbors, 0 to 1 |
| `stash.capture` | `on` | A window opened while the stash shows joins the stash |
| `stash.spawn-terminal` | `on` | `toggle-stash-visible` on an empty stash opens `terminal` in it |
| `stash.scope` | `workspace` | Who owns a [stash](#stash): `workspace`, `output` or `global` |
| `touchpad.natural-scroll` | `off` | Content follows the fingers |
| `touchpad.tap` | `on` | Tap to click |
| `touchpad.accel-speed` | `0` | Pointer speed, `-1` to `1` |
| `touchpad.accel-profile` | `adaptive` | `adaptive` or `flat` |
| `touchpad.left-handed` | `off` | Swap left and right buttons |
| `touchpad.scroll-factor` | `1` | Scroll speed multiplier, up to `10` |
| `mouse.natural-scroll`, `.accel-speed`, `.accel-profile`, `.left-handed` | as touchpad | Same, for mice, trackballs and trackpoints |
| `cursor.hide-after` | `5s` | Hide the cursor after this long without motion, or `off` |
| `animations` | `on` | Animate layout changes and make swipes follow the fingers |
| `animations.speed` | `normal` | `slow`, `normal`, `fast`, or a factor from `0.1` to `10` |
| `navigation.edge` | `screen` | Focus past a content edge: `screen` visits only a neighbor screen; `workspace` also visits workspaces on the layout's workspace axis |
| `focus.follow-move` | `off` | Follow a column moved to another workspace |
| `focus.follow-mouse-delay` | `150ms` | Dwell before hover focus; non-negative duration, `0` for immediate focus |
| `focus.follow-mouse` | `off` | Focus the window the pointer moves into; a keyboard focus change holds until the pointer enters another window |
| `focus.position-hint` | `on` | Show [position dots](#position-hint) near the output bottom for 600ms after a position change, then fade for 150ms (no fade with animations off); with animations on, the white dot pours like a drop into the next dot on workspace switches and swipes, and between a workspace's own dots on band and viewport changes; shown over fullscreen windows; hidden in overview and session lock; never captured |
| `focus.flash` | `on` | Briefly draw an inner border, inside the window border, on the window or column an action changed |
| `focus.flash-width` | `2` | Flash border width in logical pixels, `1` to `8` |
| `focus.flash-opacity` | `0.6` | Starting opacity of the flash, `0.1` to `1` |
| `focus.flash-duration` | `200ms` | Fade duration, `50ms` to `1s`; not scaled by `animations.speed` |
| `focus.flash-color` | `border.active` | Flash color `#rrggbb`; empty uses `border.active` |
| `osd.enable` | `on` | Show the [window info overlay](#window-info-overlay): hold `cmd` to show it, double-tap `cmd` to keep it shown or hide it |
| `help.enable` | `on` | Turn on the [shortcut sheet](#shortcut-sheet) and its default bind `cmd+shift+question` |
| `help.anchor` | `bottom-right` | Where the [shortcut sheet](#shortcut-sheet) sits: `top-left`, `top-center`, `top-right`, `bottom-left`, `bottom-center`, `bottom-right` or `center` |
| `control.desktop` | `off` | Serve the [desktop control socket](control.md#the-desktop-session) on a DRM session (restart required); headless sessions ignore it |
| `hint.enable` | `off` | Turn on [hint mode](#hint-mode) (restart required) |
| `hint.sources` | `atspi, ocr` | Ordered distinct sources: `atspi`, `ocr`, `detector` (restart required); empty resets the default |
| `hint.targets` | `clickable` | `links` filters AT-SPI targets to links; reload applies to the next scan |
| `hint.text-click` | `Ctrl+Shift` | Modifiers for clicks on OCR targets without an openable URL; `none` sends a plain click; reload applies at click time |
| `hint.detector` | `nefer-hints` | The [hint mode](#hint-mode) detector binary: a path, or a name looked up in `PATH` (restart required) |
| `hint.model` | `$XDG_DATA_HOME/nefer-hints/models` | Directory of the detector's model files; `~/.local/share/nefer-hints/models` when `XDG_DATA_HOME` is unset; a leading `~/` is expanded (restart required) |
| `hint.threshold` | model default | Optional minimum detection score override, 0.01 to 0.99; unset or empty uses the model’s own threshold (`model.json`), else the runner default. Lower finds more targets and more false ones (restart required) |
| `hint.capture` | `off` | Show hint labels in captures requested by Wayland clients (screenshots, screencasts); the compositor's own hint scans never see them; applies on reload |
| `hint.size` | `auto` | Label text size in logical pixels (6 to 72), or `auto` for screen pixel density |
| `hint.background` | empty | Label background (`#rrggbb`); empty uses `border.active` |
| `hint.foreground` | empty | Label text (`#rrggbb`); empty chooses a contrasting colour |
| `workspace.<name>.monitor` | focused output | Home monitor of a named workspace |
| `workspace.<name>.size` | `inherit` | [Smaller viewport](#workspace-size), e.g. `1920x1080` |
| `workspace.<name>.max-columns`, `.overflow` | output values | Per-workspace layout |
| `workspace.<name>.column.<N>` | none | Column slot: `<cells>, <command>` |
| `workspace.<name>.drop.<key>` | output values | Per-workspace drop policy |
| `rule.<name>.*` | none | [Window rules](#window-rules) |
| `output.<name>` | `preferred` | `WxH`, `WxH@Hz`, `preferred`, `off`, or `virtual WxH[@Hz]` (60 Hz by default; dimensions 1–16384; name uses letters, digits, `.`, `_`, `-`) |
| `output.<name>.input` | none | Device-name glob (`path.Match` syntax); one glob per line, repeat the key to append more. Invalid globs warn without dropping earlier entries. First matching connected output in config order wins; absent targets leave devices unbound. |
| `output.<name>.scale` | `1` | 1 to 4, e.g. `1.5` or `4/3` |
| `output.<name>.transform` | `normal` | `90`, `180`, `270`, `flipped`, `flipped-90`, … |
| `output.<name>.primary` | `off` | Focused at startup |
| `output.<name>.right-of`, `.left-of`, `.above`, `.below`, `.offset` | automatic | [Output placement](#output-placement) |
| `output.<name>.hdr` | `off` | [HDR](#hdr) on capable displays and on virtual outputs |
| `output.<name>.sdr-brightness` | `203` | Brightness of SDR content in HDR, in nits (80–1000) |
| `output.<name>.keep-focus` | `off` | Keeps an X11 window on this output X11-active while a native window has the keyboard; see [Virtual outputs](#virtual-outputs) |
| `drm.devices` | empty (all GPUs) | Comma-separated [GPUs](#gpus) NeferWL uses (restart required) |
| `drm.ignore` | empty | Comma-separated [GPUs](#gpus) NeferWL leaves alone (restart required) |
| `render.device` | automatic | [GPU](#gpus) that renders; `NEFERWL_RENDER_DEVICE` overrides it (restart required) |
| `render.multi-gpu` | `auto` | Outputs on another GPU: `auto`, `direct` or `off` (restart required) |
| `render.direct-scanout` | `on` | Send fullscreen windows straight to the display |
| `render.tearing` | `on` | Allow tearing for fullscreen games |
| `render.vrr` | `on` | Variable refresh rate for fullscreen windows |
| `render.vrr-flip-gap` | `1ms` | See [Performance](performance.md#vrr) |
| `performance.realtime` | `on` | Real-time scheduling |
| `log.level` / `log.debug` | `info` / empty | Log level / debug categories or `all` |
| `bind.<keys>` | see [Default binds](#default-binds) | [Binds](#binds) |

With `layout.gaps = 0`, borders are tmux-style lines between tiles. With gaps, every tile gets a full border, even alone. `border.radius` rounds floating windows always and tiles with gaps; fullscreen windows, popups and layers stay square.

`<output>` is a connector such as `DP-2`, or a monitor key (`make model serial`).

### Position hint

The position hint follows workspace, band and viewport changes and monitor
focus, regardless of input method. It shows one line of dots per workspace, in
monitor order: numbered workspaces (including the empty spare), then hidden
named workspaces that hold windows or are on screen; like the overview, it skips
empty ones.

- Cascade: workspaces are side by side, each a column with one dot per band.
- Scroll: workspaces are stacked, each a row with one dot per viewport, i.e. per
  screenful of columns (`max-columns` of them at equal widths). With
  `max-columns = 3`, 3 columns are one dot and a 4th adds a second one. The
  white dot is the viewport nearest to the view, the last one only at the end of
  the row: any other means that more columns follow on the right. The hint also
  shows when a new or wider column adds a viewport.
- Fixed: workspaces are stacked, one dot each.

A workspace whose layout steps along the other axis has a single dot. The hint
shows at most 16 workspaces, the active one kept visible, and 16 dots each; in
scroll the 16th is still the end of the row. It shows over a fullscreen window
too, which is composed meanwhile instead of scanned out directly; toggling
fullscreen, or windows opening behind it, do not show it.

### Navigation edge policy

Directional focus at a content edge uses `navigation.edge`. The default,
`screen`, visits a neighbor screen or stays put. With `workspace`, horizontal
edges prefer a neighbor screen, then an occupied workspace; vertical edges
prefer an occupied workspace, then a neighbor screen. Both finally try the
trailing empty workspace on the layout's workspace axis. Cascade up/down never
crosses screens. Workspace binds, the overview and workspace swipes are unchanged.

The focus flash marks the window or column an action changes with a brief
inner border. When a flash-triggering action crosses screens, it marks the focused window on the
destination output; an empty destination does not flash. Directional monitor focus
and focus past a screen edge select the visible window nearest the entry edge
(rightmost when moving left, bottommost when moving up, and conversely). Hidden
and off-screen windows are ignored. If none are visible, the destination keeps
its focus and does not flash. A switch to another workspace of the same screen
flashes that workspace's focused window once, after the slide settles: the
`focus-workspace`, prev/next and named `workspace` binds, a focus bind with `navigation.edge = workspace` that
crosses the workspace edge, a move bind with `focus.follow-move`, a committed
three-finger swipe and an overview pick. A cancelled swipe and an empty
workspace do not flash. A click or hover focus (`focus.follow-mouse`) flashes the window it focuses. A window flashes
at most once per second, so a quick switch A→B→A may skip the second flash.
It runs when `animations = on`.

`xwayland = satellite` uses `xwayland-satellite` from `PATH`; a custom path also selects satellite. `off` disables X11. With the default `xwayland = builtin`, neferwl starts `Xwayland` itself and manages X11 windows as its window manager: windows tile, take focus, close with `close-window` (`WM_DELETE_WINDOW`) and show their title and class.

Menus, popups and tooltips (override-redirect windows) are drawn above their window at the right place and never appear as windows in `neferwl state`.

X11 apps get the cursor theme and size from `XCURSOR_THEME` and `XCURSOR_SIZE`, a scale-1 DPI (96) through XSETTINGS (X11 apps see logical sizes; neferwl upscales their windows) (`xwayland.xsettings = off` turns it off), and the themed arrow on the X background.

The clipboard and the primary selection are shared with X11 apps in both directions (text only; nothing crosses while the session is locked or otherwise protected).

## Automatic terminal

The command comes from `terminal`, then `$TERMINAL`, then `foot`.

| `terminal.auto-open` | Behaviour |
| --- | --- |
| `first` | Open once on the initial numbered workspace |
| `all` | Open on each visible empty workspace without predefined slots |
| `off` | Do not open automatically |

`--no-terminal` disables automatic opening for one run; `spawn-terminal` still works. Launched programs inherit `$SHELL`, `$EDITOR` and `$VISUAL`.

## Per-output defaults

Per-output defaults (replace `<name>` with a connector such as `DP-1`):

```text
output.<name> = preferred
output.<name>.scale = 1
output.<name>.transform = normal
output.<name>.primary = off
# output.<name>.offset = 0  # requires a placement relation
output.<name>.hdr = off
output.<name>.sdr-brightness = 203
output.<name>.keep-focus = off
output.<name>.sdr-expand = auto
output.<name>.sdr-expand-intensity = 0.5
output.<name>.sdr-expand-peak = 0
output.<name>.sdr-decode = gamma22
```

Outputs are arranged automatically unless `.right-of`, `.left-of`, `.above` or `.below` is set. Per-output layouts inherit `layout.*`; named workspaces inherit their output's layout and size, use the focused output unless `.monitor` is set, and have no predefined columns. Media keys have no default bindings.

## Window rules

Rules place an app's windows when they first open. A window a rule opens on another output, even an isolated one, takes the focus there and that output becomes focused, as it would have taken the focus on the focused output; a window that would open in the background (behind another app's fullscreen window, during overview or lock) stays unfocused. A rule matches its app ID and, when set, its title. A title rule's output/workspace placement also applies when a later title first matches, at most once per rule per window. This later move never changes floating state or column width. When the focused window moves, it stays the focused window on the destination output, even an isolated one, and that output becomes focused (not while the source output's overview is open); otherwise focus and view are unchanged. With `output.<name>.input` bindings, input from an unbound device returns focus to the last unbound output. SDR expansion settings follow the current title match.

| Key | Meaning |
|---|---|
| `rule.<name>.app-id` | Required. [Regular expression](https://pkg.go.dev/regexp/syntax) matching the whole app ID |
| `rule.<name>.title` | Optional regular expression matching the title (substring match; use `^` and `$` for a whole-title match) |
| `rule.<name>.floating` | `on` to float, `off` to tile |
| `rule.<name>.workspace` | Workspace number or name |
| `rule.<name>.output` | Output |
| `rule.<name>.width` | Column width in [cells](#column-widths), 1 to 16 |
| `rule.<name>.sdr-expand` | `game` (classify as game), `on` (force eligibility), or `off` |
| `rule.<name>.sdr-expand-intensity` | Highlight intensity, 0 to 1 |
| `rule.<name>.sdr-expand-peak` | Peak override in nits: 0 (automatic), or 200 to 10000 |
| `rule.<name>.sdr-decode` | `gamma22` or `srgb`, for expanded SDR only |

`rule.<name>.monitor` has been renamed to `rule.<name>.output`; the old key warns and is ignored. `workspace.<name>.monitor` is unchanged.


```ini
rule.games.app-id = steam_app_\d+
rule.games.workspace = 3
workspace.chat.column.1 = 1, foot
bind.cmd+c = workspace chat
rule.chat.app-id = discord|org\.telegram\..*
rule.chat.workspace = chat
rule.chat.width = 1
rule.calc.app-id = org\.gnome\.Calculator
rule.calc.floating = on
```

- Every matching rule applies, in file order; later rules win.
- A rule never moves your focus or view, except a new window or a focused window it sends to another output (above).
- Proton games (X11) use `steam_app_<id>` as app ID, taken from `WM_CLASS`.
- An X11 window that opens exactly on one output's area opens on that output, unless a rule sets `output`.
- A rule can float a Proton game: `rule.games.app-id = steam_app_\d+` with `rule.games.floating = on`. Without a rule, X11 games tile until they ask for fullscreen.
- To find an app ID: `neferwl state | jq '.windows[].app_id'`.

## Virtual outputs

Declare a virtual output in the config; it exists while its entry remains:

```ini
output.tv = virtual 1920x1080@60
```

Refresh defaults to 60 Hz. Dimensions must be 1–16384; names use ASCII
letters, digits, `.`, `_` and `-`, and must not collide with a physical head.
Invalid declarations warn and are ignored.

Virtual outputs are SDR by default. `output.tv.hdr = on` makes one HDR
(PQ/BT.2020, reported as a 1000-nit display) when the renderer supports it,
else it falls back to SDR and logs why. `.sdr-brightness`, `.sdr-expand`,
`.sdr-expand-intensity`, `.sdr-expand-peak` and `.sdr-decode` apply as on
physical outputs. Reloading after a change to `.hdr` or `.sdr-brightness`
restarts the output's rendering; its windows, workspaces and screen casts
stay. `.sdr-expand-peak` applies at once.

Without placement, `tv` is isolated: automatic layout, unbound pointers,
directional focus and startup focus skip it. Isolated outputs share a column
2024 logical pixels beyond the layout's right edge; the first starts at the
layout's top, and subsequent outputs are stacked below with a 2024-pixel gap.
X11 only sees output rectangles whose extents relative to the X origin fit
within 32767 on both axes. Outputs beyond this limit are omitted from private
X-space output descriptions with a warning; native Wayland output behavior is
unchanged. X11 apps cannot use an isolated output beyond that limit.
Add a relation to make it reachable:

```ini
output.tv.right-of = DP-1
```

Edit the mode and reload, or use output management without recreating the output:

```sh
wlr-randr --output tv --custom-mode 1280x720@30
```

Removing the declaration and reloading removes the output. Its workspaces move
to the focused output and do not move back when the virtual output returns.

Bind input devices by name, one glob per line (Go `path.Match` syntax):

```ini
output.tv.input = Mouse passthrough*
output.tv.input = Tablet*
```

The first matching connected output in config order wins. Bound pointers stay
inside that output; absolute coordinates map to it. Using a bound device focuses
its output; an unbound device restores the last unbound focus. This is one shared
seat, not independent seats or separate keyboard modifier states.

Title rules can send a streaming window there after its title changes:

```ini
rule.big.app-id = steam
rule.big.title = (?i)big picture
rule.big.output = tv
```

Steam Big Picture picks its controller layout from the X11 focus. With
`output.tv.keep-focus = on`, an X11 (Xwayland) window on `tv` keeps the X11
input focus and `_NET_ACTIVE_WINDOW` while a native window on another output
has the keyboard: the window focused on `tv`, else the most recently mapped
visible one. Wayland keyboard focus is unchanged, so typed keys go to the
focused window only. It applies to X11 windows only; an X11 window with the
keyboard elsewhere takes precedence, and a locked session clears it. With
several such outputs, the first in config order wins. Sunshine's virtual
keyboard and mouse still follow normal focus.

For Sunshine, a `global_prep_cmd` command can select the client's mode:
`wlr-randr --output tv --custom-mode ${SUNSHINE_CLIENT_WIDTH}x${SUNSHINE_CLIENT_HEIGHT}@${SUNSHINE_CLIENT_FPS}`.
Use `wayvnc -o tv` for remote access, or select `tv` in OBS's screen-capture
source. Capture clients still need the normal [capture permissions](capture.md).

## Output placement

By default, outputs sit left to right in config order. Place one against another, and use `offset` (logical pixels) to align the edges:

```ini
output.DP-2.right-of = DP-1
output.DP-2.offset = 360    # DP-2 starts 360 px lower than DP-1
```

```
┌────────────┐
│            │┌─────────┐
│    DP-1    ││  DP-2   │
│ 2560x1440  ││1920x1080│
│            │└─────────┘
└────────────┘
```

`offset` moves down for `right-of`/`left-of`, and right for `above`/`below`. kanshi, wdisplays and wlr-randr override these settings until the next reload.

### Unplugging monitors

- The workspaces of an unplugged monitor move to the focused one. They return when it is plugged in again: on any port when its EDID identifies it unambiguously, on the same port when its EDID cannot be read.
- Plugging another monitor into a port counts as unplugging the first one, even when the disconnect goes unnoticed: its EDID tells them apart.
- A returning workspace you are looking at stays until you leave it. When every screen was off, it returns right away and the focus follows it, once that monitor is on.
- Identical monitors (same EDID identity) are told apart by their port. If that fails, the workspace stays where it is until you move it with `move-workspace-to-monitor-left`, `-right`, `-up` or `-down`, which it then remembers.
- These homes last for the session.

## GPUs

`drm.devices`, `drm.ignore` and `render.device` take these identifiers:

- a card: `/dev/dri/card1`, or a stable symlink such as `/dev/dri/by-path/pci-0000:03:00.0-card`;
- a render node: `/dev/dri/renderD128`;
- a PCI address, with or without the domain: `0000:03:00.0` or `03:00.0`.

An unknown identifier, or a `render.device` that `drm.ignore` excludes, is a startup error.

One GPU renders every frame. It is chosen in this order:

1. `render.device`, or `NEFERWL_RENDER_DEVICE` when set;
2. the GPU driving an internal panel;
3. the `boot_vga` GPU;
4. the first GPU.

Outputs on another GPU follow `render.multi-gpu`:

| Value | Behaviour |
|---|---|
| `auto` | Zero-copy direct scanout of the rendered image (LINEAR) when the display GPU accepts it, otherwise one GPU blit per frame |
| `direct` | Direct only; an output that cannot do it stays off |
| `off` | Outputs on other GPUs stay off |

Pixels never cross the CPU. Cards plugged in at runtime follow `drm.devices` and `drm.ignore`.

Hybrid laptop, rendering on the integrated GPU:

```
render.device = 00:02.0
```

## Workspace size

`workspace.<name>.size` gives a named workspace a smaller centered viewport, for example to present at 1080p on a 4K screen:

```ini
workspace.presentation.size = 1920x1080
bind.cmd+p = workspace presentation
```

## Touchpad

| Gesture | Action |
|---|---|
| Three fingers left/right | Scroll columns (switch workspace in cascade) |
| Three fingers up/down | Switch workspace (scroll bands in cascade) |
| Four fingers up | Open the overview, or hide the stash |
| Four fingers down | Close the overview, or show/hide the stash |

A swipe moves one step at most. Other gestures (pinch, hold, two-finger scroll) go to the app under the pointer.

## HDR

`output.<name>.hdr = on` sends HDR10 to displays that support it. If the display, driver or GPU cannot, NeferWL falls back to SDR and logs why. NVIDIA is not supported yet.

- HDR-aware apps (games, browsers, video players) can show HDR content. Some need HDR turned on in their own settings. X11 apps stay SDR.
- The desktop stays SDR, shown at `sdr-brightness` nits.
- Fullscreen HDR windows go straight to the display.
- Screenshots and captures are SDR (tone-mapped).
- If NeferWL crashes, the next compositor may show distorted colours until it sets its own colour pipeline.

## Binds

`bind.<keys> = <action>`. Modifiers: `cmd` (see `keyboard.cmd`), `shift`, `ctrl`, `alt`, `super`.

- Keys are what your layout prints: `cmd+é` on AZERTY. Write `=`, `#` and space by name: `cmd+equal`, `cmd+numbersign`, `cmd+space`.
- `code:N` is a physical key, the same on every layout: `code:2` to `code:10` are the digits 1 to 9.
- Other keys use their xkb name (`wev` shows it).
- `none` removes a default bind.
- `spawn <command>` runs one program without a shell. See [Running commands](desktop.md#running-commands).
- `;` chains actions, run in order: `bind.cmd+x = focus-column-left; focus-column-left`. Each program needs its own `spawn` action: `bind.cmd+shift+r = mode resize; spawn notify-send resize`. A chain does not repeat when held. `none` cannot be chained, and `switch-column-next`/`-prev` must be the last action of a chain.
- Holding a move bind repeats it: focus, move, resize and workspace steps, first after 250 ms, then 8 times a second. Toggles, spawns and closes run once. The overview's arrows and `h/j/k/l` repeat the same way.

```ini
bind.XF86AudioRaiseVolume = spawn wpctl set-volume -l 1.0 @DEFAULT_AUDIO_SINK@ 5%+
bind.XF86AudioLowerVolume = spawn wpctl set-volume @DEFAULT_AUDIO_SINK@ 5%-
bind.XF86AudioMute = spawn wpctl set-mute @DEFAULT_AUDIO_SINK@ toggle
bind.XF86MonBrightnessUp = spawn brightnessctl set +5%
bind.XF86MonBrightnessDown = spawn brightnessctl set 5%-
```

### Actions

| Action | Effect |
|---|---|
| `spawn <command>` | Run a program |
| `spawn-terminal` | Run `terminal` |
| `stash <command>` | Run a program and open its window in the [stash](#stash) |
| `spawn --mark <name> <command>` / `stash --mark <name> <command>` | Run a program and [mark](#marks) its first window |
| `close-window` | Close the focused window |
| `toggle-fullscreen` | Fullscreen the focused window. Its dialogs and same-app arrivals in fixed layout can show above it |
| `toggle-floating` | Make the focused window [float](#free-floating-windows), or put it back in its column |
| `toggle-window-stash` | Move the focused window to the [stash](#stash), or back to its column |
| `toggle-stash-visible` | Show or hide the stash |
| `toggle-overview` | Open or close the [overview](#overview) |
| `osd-pin` | Toggle the pinned [window info overlay](#window-info-overlay) |
| `toggle-help` | Show or hide the [shortcut sheet](#shortcut-sheet) |
| `reset-outputs` | Turn the displays off for about a second, then on: for a monitor that stays black after waking. Virtual outputs are left alone. It also works [while locked](desktop.md#while-locked). Displays a client turned off end on, and pending captures on the cycled outputs fail. `do reset-outputs` needs the `admin` cap. No default bind |
| `hint` | Label the clickable elements on the focused screen, then click the one you type; OCR URLs open with `xdg-open` ([hint mode](#hint-mode)) |
| `switch-column-next` / `-prev` | Switch to the previously used column. Hold `cmd` and press again to go further back |
| `maximize-column` | Toggle full width for the focused column |
| `toggle-column-tabbed` | Show the focused column as [tabs](#tabbed-columns), or back as a stack |
| `tab-window-left`, `tab-window-right` | Move the focused window into the column on that side as its visible [tab](#tabbed-columns) |
| `focus-tab-next`, `focus-tab-prev` | Show the next or previous [tab](#tabbed-columns) of the focused column |
| `move-tab-next`, `move-tab-prev` | Move the visible [tab](#tabbed-columns) one place in the tab order |
| `cycle-column-width` | Grow the focused column by one [cell](#column-widths), then back to equal widths |
| `set-column-width <+N\|-N>` | Widen or narrow the focused column by N cells |
| `set-window-height <+N%\|-N%>` | Change the focused window's share of its column |
| `focus-column-left/right` | Focus the neighbor column within the workspace (within the band in cascade), then follow the [navigation edge policy](#navigation-edge-policy): neighbor screen by default, workspace hops only with `navigation.edge = workspace`. |
| `focus-window-up/down` | Focus the neighbor window in the column. Cascade continues to the band above/below and stops at its outer edge. Scroll/fixed follows the [navigation edge policy](#navigation-edge-policy), with a screen above/below as the default edge destination or fallback after an occupied workspace under `workspace`. |
| `move-column-left/right` | Move the focused column, then to the neighbor monitor |
| `move-window-up/down` | Move within the column; at its edge in scroll/fixed, send the window to the screen above/below if present, keeping fullscreen and following focus. It lands after the destination’s focused column. Cascade moves between bands. Independent of `navigation.edge`. |
| `consume-or-expel-window-left/right` | Join the neighbor column, or leave the current one |
| `focus-workspace <N>` / `-prev/-next` | Show a workspace |
| `workspace <name>` | Show or hide a named workspace |
| `move-column-to-workspace <N>` / `-prev/-next` | Move the focused column to a workspace |
| `move-window-to-workspace <N>` / `-prev/-next` | Move the focused window to a workspace |
| `move-workspace-prev/next` | Swap the workspace with its neighbor |
| `focus-monitor-left/right/up/down` | Focus the neighbor monitor |
| `move-workspace-to-monitor-left/right/up/down` | Move the workspace to the neighbor monitor |
| `scale-up` / `scale-down` | Zoom the display; the scale is saved to the config |
| `mode <name>` | Switch to a [bind mode](#modes); `mode default` leaves it |
| `mark <name>` | [Mark](#marks) the focused window |
| `toggle-mark <name>` | Add the mark to the focused window, or remove it if the window holds it |
| `unmark [<name>]` | Remove the mark from its window; bare, clear every mark of the focused window |
| `focus-mark <name> [<command>]` | Focus the marked window on any workspace or output. With a command and no marked window, run it and mark its first window |
| `swap-mark <name>` | Swap the focused window and the marked window (tile with tile, float with float); the focus stays in place |
| `move-to-mark <name>` | Move the focused tile into the marked tile's column, right below it; the focus follows |
| `quit` | Exit NeferWL |

Note on `toggle-fullscreen`: a parentless window whose first committed size is exactly the logical size of the output it is on, without asking for fullscreen (a game in borderless-windowed mode), is put fullscreen as if by `toggle-fullscreen`, without being resized, when it is the focused window of the shown workspace. Later resizes do not.

### Default binds

| Keys | Action |
|---|---|
| `cmd+return` | `spawn-terminal` |
| `ctrl+cmd+space` | `spawn fuzzel` |
| `cmd+q` | `close-window` |
| `cmd+left/right`, `cmd+h/l` | `focus-column-left/right` |
| `cmd+up/down`, `cmd+k/j` | `focus-window-up/down` |
| `cmd+shift+left/right`, `cmd+shift+h/l` | `move-column-left/right` |
| `cmd+shift+up/down`, `cmd+shift+k/j` | `move-window-up/down` |
| `cmd+bracketleft/bracketright` | `consume-or-expel-window-left/right` |
| `cmd+alt+left/right`, `cmd+alt+h/l` | `set-column-width -1/+1` |
| `cmd+alt+up/down`, `cmd+alt+k/j` | `set-window-height -10%/+10%` |
| `cmd+r` | `cycle-column-width` |
| `cmd+f` | `maximize-column` |
| `cmd+t` | `toggle-column-tabbed` |
| `cmd+shift+bracketleft/bracketright` | `tab-window-left/right` |
| `cmd+shift+f` | `toggle-fullscreen` |
| `cmd+shift+space` | `toggle-floating` |
| `cmd+s` | `toggle-stash-visible` |
| `cmd+shift+s` | `toggle-window-stash` |
| `cmd+o` | `toggle-overview` |
| `cmd+tab` / `cmd+shift+tab` | `switch-column-next/prev` |
| `cmd+1`…`9` (`code:2`…`10`) | `focus-workspace 1`…`9` |
| `cmd+shift+1`…`9` | `move-column-to-workspace 1`…`9` |
| `cmd+pageup/pagedown` | `focus-workspace-prev/next` |
| `cmd+shift+pageup/pagedown` | `move-column-to-workspace-prev/next` |
| `cmd+ctrl+arrows`, `cmd+ctrl+h/j/k/l` | `focus-monitor-*` |
| `cmd+ctrl+shift+left/right`, `cmd+ctrl+shift+h/l` | `move-workspace-to-monitor-left/right` |
| `cmd+ctrl+shift+up/down`, `cmd+ctrl+shift+k/j` | `move-workspace-prev/next` |
| `cmd+code:12` / `cmd+code:13` (`-` / `=` on US) | `scale-down` / `scale-up` |
| `cmd+shift+question` (`cmd+shift+/` on US) | `toggle-help` |
| `ctrl+alt+backspace` | `quit` |

With `keyboard.cmd = alt` or `ctrl`, the defaults that would combine `cmd` with that same modifier are dropped. Bind those actions to other keys.

## Modes

A mode is a named set of binds that replaces the normal ones while it is active. Declare it with `mode.<name>.bind.<keys> = <action>` and enter it with the `mode <name>` action:

```ini
bind.cmd+shift+r = mode resize
mode.resize.bind.h = set-column-width -1
mode.resize.bind.l = set-column-width +1
mode.resize.bind.k = set-window-height -10%
mode.resize.bind.j = set-window-height +10%
mode.resize.bind.return = mode default
```

- Only the mode's binds run; the normal binds do nothing.
- Unbound keys are swallowed: windows do not receive them.
- An unbound `escape` returns to default. Bind `escape` in the mode to give it another action.
- NeferWL returns to default when the session locks, and on a reload that removes the active mode.
- The state's `mode` key holds the active mode, empty in default (see [State for scripts](desktop.md#state-for-scripts)).

Show the mode with a notification, and in waybar with a `custom` module (the state file is written at most once per second, so it can lag by up to a second):

```ini
bind.cmd+shift+r = mode resize; spawn notify-send resize
mode.resize.bind.h = set-column-width -1
mode.resize.bind.return = mode default
```

```json
"custom/mode": {"exec": "neferwl state | jq -r .mode", "interval": 1}
```

## Marks

A mark is a name on a window, used to find that window again from a bind or a script. Names use letters, digits, `-` and `_`, up to 64 bytes.

- A mark is on at most one window; marking another window moves it. A window can hold several marks.
- Marks last until the window closes, and survive config reloads.
- Mark actions use the focused window of the focused screen (`unmark <name>`, `focus-mark`, `swap-mark` and `move-to-mark` find the holder anywhere). Without a focused window or a holder they do nothing and do not stop a chain; the same holds while the overview is open.
- `swap-mark` does nothing with a stashed, fullscreen or dialog window, a window with a dialog, a window held over a fullscreen, or the window of a [column slot](#keys) (`workspace.<name>.column.<N>`). `move-to-mark` needs two plain tiles, none of them held or a slot window.
- `--mark` comes right after `spawn` or `stash`. The mark waits 60s for the first window of that program. It does not work for X11 (Xwayland) apps, as for `stash`.
- `focus-mark <name> <command>` (run-or-raise) runs the command only once while its window is pending.
- The state lists each window's `marks` (see [State for scripts](desktop.md#state-for-scripts)); scripts act on a marked window with [`neferwl do --target`](control.md#act-on-a-marked-window).

Vim-style marks: `cmd+m` then a letter marks the focused window, `cmd+apostrophe` then a letter jumps to it:

```ini
bind.cmd+m = mode mark
mode.mark.bind.a = toggle-mark a; mode default
mode.mark.bind.b = toggle-mark b; mode default
bind.cmd+apostrophe = mode goto
mode.goto.bind.a = focus-mark a; mode default
mode.goto.bind.b = focus-mark b; mode default
```

Run-or-raise, and a program marked at launch so later binds can reach it:

```ini
bind.cmd+e = focus-mark mail thunderbird
bind.cmd+shift+e = spawn --mark music spotify
bind.cmd+alt+e = swap-mark music
```

## Layout

### Cascade

The default layout. Columns sit side by side in bands of up to `max-columns`, stacked one below the other. Each band fills the screen height and keeps its columns until you move them.

- Left/right focus moves within a band, then to the neighbor monitor, or stays put. With `navigation.edge = workspace` and no monitor on that side, it goes to an occupied neighbor workspace, then to the trailing empty workspace. Use workspace binds or swipes to change workspaces explicitly. From a fullscreen float it crosses that edge without revealing the tiles underneath; only up/down reaches another band.
- `move-column-left/right` stays in the band; at its edge the column goes to the neighbor monitor, if any.
- Up/down moves through the windows of a column, then to the band above or below.
- `move-window-up/down` past the column's top or bottom sends the whole column to the band above or below. It joins that band at its right end when it has room, else it gets a new band between the two.
- A new window joins the focused band when it has room, else it gets a new band right below.
- `cycle-column-width` in a full band makes room: the rightmost column goes to the band below (from the last column, the leftmost goes to the band above). The end of the cycle brings it back.
- `maximize-column` gives the column a band of its own: the columns on its left go to the band above, the ones on its right to the band below. Maximizing again forms the band back. A moved or new column joining its band clears maximization; a moved maximized column also unmaximizes when it joins another band.
- A fullscreen window gets a band of its own right below the band it was in (expelled into its own column first when it shares one), so the other columns stay put and focus changes among them leave the fullscreen output alone. Moving the focus to another band keeps the window fullscreen at output size, off screen; focusing it again shows it fullscreen. Leaving fullscreen keeps the column in that band. A parentless, non-stashed floating window becomes a tiled column in its own band below the selected column's band on fullscreen entry, including `toggle-fullscreen`; dialogs with a parent and stash entries stay floating.
- A window requesting fullscreen before its first map opens fullscreen and focused, using the same band placement as `toggle-fullscreen`. The last pre-map set/unset request wins; child dialogs are excluded and window rules retain their workspace/output. Requests arriving after map are honoured immediately, subject to the usual fullscreen focus rules; `toggle-fullscreen` is unaffected.
- A new window from another app never disturbs a covering fullscreen window; a window of the same app comes forward (equal non-zero PID or equal non-empty app ID). In cascade it opens focused in a new band; in scroll it opens focused to the right; in fixed it opens as a focused float above fullscreen. The original window keeps its fullscreen state. In scroll, a floating fullscreen cover is promoted to a tile when the same-app window arrives; ordinary fullscreen requests keep their existing floating semantics.
- A tiled window that a fullscreen window's program launches as a different program (a game started from Steam Big Picture, found by [process lineage](#process-lineage-shell-exclusions)) opens fullscreen too, in a column of its own to the right in scroll or a band of its own below in cascade, and fills the screen; the launcher stays fullscreen next to it. Moving the focus between them changes which one fills the screen, with no fullscreen toggle, and closing the program returns to the fullscreen launcher. Windows of the launcher's own app, floating and parented windows keep the behaviour above; fixed opens the program as a float above the launcher.
- `move-column-left/right` on a fullscreen window (tiled or floating) sends it to the neighbor monitor, where it stays fullscreen and focused; with no neighbor monitor nothing moves.
- A band left empty goes away. A smaller `max-columns` moves the extra columns of a band to a new band below it.

### Tabbed columns

A tabbed column shows one of its windows at a time, under a title bar with one tab per window.

- `toggle-column-tabbed` (`cmd+t`) turns the focused column into tabs, or back into a stack with equal row heights. It does nothing on a float, a stash window or a column with one window.
- `tab-window-left/right` (`cmd+shift+[` / `cmd+shift+]`) moves the focused window into the neighbour column as its visible, focused tab; that column becomes tabbed. It does nothing without a neighbour, on a float, a stash window, in fullscreen or in the overview.
- `focus-window-up/down` switches tabs. At the first or last tab it leaves the column like in a stack. `move-window-up/down` reorders the tabs.
- `focus-tab-next/prev` shows the next or previous tab, and `move-tab-next/prev` moves the visible tab one place. Both wrap at the ends and never leave the column. They do nothing on a column that is not tabbed or has one window, on a float, a stash window, in fullscreen or in the overview. They have no default bind, e.g. `bind.cmd+shift+j = move-tab-next`.
- The bar shows each window's title in `font`, cut with `…` when too long, in an ink that contrasts with the bar. The visible tab is filled with `border.active`, the rest of the bar with `border.inactive`; when that is the background colour (the default), with `border.active` blended over the background at 25 %. Its height follows the [hint](#hint-mode) font size.
- With `layout.gaps`, the bar is the visible window's attached title bar: it sits right on the window, with no gap, its top corners are rounded with `border.radius` and its bottom corners are square, and the window below loses its top rounding. The window border surrounds the bar and the visible tab as one, with four rounded corners. The active tab is rounded only where it meets the bar's top corners. Without gaps, the bar and the window are square and flush.
- A click on a tab shows it; the window under it gets no click. `cmd` + drag on a tab drags that window, even a hidden one.
- Dropping a window on another window's center (`drop.window.center = tab`, the default) adds it to that window's column as a new tab and makes the whole column tabbed.
- A tabbed column has no row borders and ignores `set-window-height`.
- A column left with one window is a normal column again. A tab sent to the stash or floated and then brought back makes its column tabbed again.
- In `cascade`, a fullscreen tab leaves its column and does not return; a column left with one window becomes a normal column.
- The overview shows only the visible tab. A fullscreen tab covers the bar.

### Column widths

A cell is `1/max-columns` of the screen width. A column is 1 to 16 cells wide. Columns without a set width share the space equally.

### Stash

A stash is a strip of windows set aside with `toggle-window-stash`. Each workspace has its own, unless `stash.scope` shares it (below). The selected one shows centered over your columns, with its neighbors dimmed on the sides. `focus-column-left/right` or a three-finger swipe browse it. `toggle-stash-visible` or a four-finger swipe hides it.

`stash <command>` runs a program and opens its window straight in the stash of the workspace you were on, selected and focused, even if you switch workspace before it appears. With `stash.spawn-terminal`, `toggle-stash-visible` or the four-finger swipe down on an empty stash does the same with `terminal`.

```ini
bind.cmd+shift+f = stash firefox
```

The window must appear within 5 seconds, otherwise it opens normally. Apps that hand a launch to an already running instance (single-instance browsers, `footclient`) open their window normally.

A window that opens in the shown stash asking for fullscreen (a Wine launcher, a game) stays in the stash at the stash size: the app's own fullscreen requests are refused. `toggle-fullscreen` on it, or `toggle-window-stash`, lets it go fullscreen.

`stash.scope` sets who owns a stash:

| Value | Stash |
|-------|-------|
| `workspace` | One per workspace |
| `output` | One per output, shared by its workspaces: a shown stash stays on screen, focused, when you switch workspace |
| `global` | One for the session, on one output at a time |

- With `global`, the stash changes output only when you act on it from another output: `toggle-stash-visible` or the four-finger swipe, `toggle-window-stash`, a drop on the stash edge, or `stash <command>`. A stash shown elsewhere comes over shown; press again to hide it. A window sent to a stash by any other path, such as a rule, joins the stash where it is.
- A window taken out of the stash on another workspace than the one it was stashed from becomes a new column right of the focused one.
- Changing the scope on reload merges the stashes, output by output then workspace by workspace; the stash of the focused output keeps its selection.
- With `output`, an unplugged output's stash joins the focused output's stash, and returns, hidden, when the output is plugged in again. Windows taken out of it meanwhile stay where they are.

### Free floating windows

`toggle-floating` turns the focused window into a floating window that stays where you put it. On a floating window, move binds move it by 50 pixels and resize binds resize it.

### Moving windows with the pointer

- `cmd` + left drag moves a window. A float follows the pointer. A tile stays in its slot until the release and lands on the anchor under the pointer.
- `cmd` + right drag resizes a floating window.
- `cmd` + right drag on the line between two columns or two stacked windows resizes them.
- `cmd` + double right-click on that line resets the lane's column widths or the column's row heights. Column widths reset when a column enters or leaves the lane.
- `Escape` cancels the drag and restores the previous sizes.

While a tile is dragged, the anchor under the pointer is filled in `border.active` with an outline and the name of its action. On an output or workspace that does not show the dragged window, a thumbnail of it follows the pointer. With animations on, the zone slides between anchors.

**Anchors.** Each window has five zones: a band along each side and the center. The gap between two columns and the 32 px band along each output edge are anchors too. An anchor set to `none` is removed, and its neighbors take its place. A drop that would change nothing is not offered: over such a side band, the pointer targets the center, which keeps its size.

| Key | Default | Allowed values |
|---|---|---|
| `drop.window.center` | `tab` | `tab`, `swap`, `none` |
| `drop.window.left`, `.right` | `column` | `column`, `swap`, `none` |
| `drop.window.top`, `.bottom` | `stack` | `stack`, `swap`, `none` |
| `drop.gap` | `column` | `column`, `none` |
| `drop.edge.left`, `.right`, `.top`, `.bottom` | `auto` | `auto`, `scroll`, `workspace`, `column`, `stash`, `float`, `none` |

- `tab` adds the dragged window to the target's column, right after the target, and makes the whole column [tabbed](#tabbed-columns), with the dragged window shown. On a tabbed column, the `top` and `bottom` zones are removed.
- `swap` trades the dragged window and the target. `column` makes the dragged window a new column on that side. `stack` puts it above or below the target in its column.
- A window that shares its column (stacked or tabbed) can be dropped on its own left or right band to become a new column on that side.
- On an edge, `column` adds a first or last column, `stash` [stashes](#stash) the window, and `float` makes it a float centered on the pointer. These act on release.
- `scroll` and `workspace` act while the pointer rests on the edge: after 400 ms, then every 250 ms while it stays there. The drag survives a workspace switch, and a release drops the window on the workspace now shown.

**Edges per layout.** `auto` switches workspaces on the edges of the workspace axis and scrolls on the other edges when the layout scrolls:

| Layout | Workspace edges | Other edges with `auto` |
|---|---|---|
| `scroll` | top, bottom | left, right scroll the columns |
| `cascade` | left, right | top, bottom step the bands |
| `fixed` | top, bottom | none |

A workspace edge with no workspace past it has no zone: before the first workspace, after the last, and on a named workspace. An explicit `workspace` off the workspace axis, or `scroll` on a workspace edge or on a layout that does not scroll, does nothing and is reported as a config warning.

**Scope.** `drop.<key>` is global. `drop.<output>.<key>` overrides it on one output, and `workspace.<name>.drop.<key>` overrides both on one workspace. The target workspace's policy decides each drop. Keys that are not set inherit. An invalid value warns and keeps the inherited one.

```
drop.window.center = none
drop.DP-1.edge.right = stash
workspace.web.drop.edge.left = float
bind.cmd+w = workspace web
```

### Overview

`toggle-overview` (or a four-finger swipe up) shows previews of your workspaces. Arrows, `h/j/k/l` or three-finger swipes move the selection; `Return` or a click opens it; `Escape` goes back. `close-window` and the move-to-workspace binds work on the selected preview.

With animations enabled, switching workspace in the overview slides the new workspace's cards in along the overview axis. Cards pushed out of the preview slide away and fade.

A workspace's stash shows as a pile of cards. Selecting the pile unfolds it into a carousel of every stashed window: a row under the workspace with `layout.overflow = cascade`, a column on its left otherwise. The selected card stays in the middle, the earlier cards before it and the later ones after it, wrapping round; a wider gap separates the newest card from the oldest. Moves along the carousel pick a card. With fewer than three cards, or on a workspace holding only stashed windows, it does not wrap round. Leaving it folds it again. Moving to another workspace selects its windows rather than a carousel that wraps round, even when its stash has the focus, so browsing workspaces never stops on one.

With `layout.overflow = cascade`, workspaces sit side by side, each band of columns is a lane, and the stash sits under the lanes. Down (or fingers down on the touchpad, with natural scroll off) moves to the lane below; past the last lane it unfolds the stash. Left/right walk the cards; where the carousel does not wrap round, they go to the neighbor workspace past either end. Up leaves the stash for the last lane, at the column you came from.

Otherwise, left from the first column unfolds the stash. Up/down walk the cards, the focus-workspace binds change workspace, and right goes back to the columns.

## Window info overlay

Holding `cmd` (`keyboard.cmd`) for about 0.4 s with a focused window shows an overlay with the window's app id, buffer size and format, scanout, VRR, tearing and explicit sync state, and the client and shown FPS with 1 % and 0.1 % lows and a frame-time graph. Releasing `cmd` hides it. Double-tapping `cmd` pins the overlay so it stays shown, and double-tapping again unpins it. The `osd-pin` action toggles the pin too, for example `bind.cmd+shift+i = osd-pin`.

The panel sits at the top centre of the window it was called on and follows its moves and resizes, clipped and faded with that window. Other windows cover it just like the app. A pinned panel stays on that app when focus changes, until it is unpinned or the window closes. Showing or pinning without a focused window does nothing.

The overlay shows `scanout on` for zero-copy presentation, `scanout on (OSD hidden)` when compositor overlays are the only failed direct-scanout scene check, and `scanout off <reason>` otherwise. The OSD-hidden state describes scene eligibility, not a guarantee that the hardware accepts the buffer. Tearing reads `on` when the last flip showing the window was torn, `asked` when the app asks for tearing (`wp_tearing_control_v1`, usually vsync off in the game) but the flip was synced, and `off` when the app does not ask. The last line also shows window colour: `colour-managed` for a client with a colour description (transfer function and primaries are not available here), or `SDR / SDR>HDR on (x2.97)` with the peak multiplier relative to SDR white, or `SDR / SDR>HDR off (<reason>)`. `out HDR10` / `out SDR` describes the watched window's output mode. The overlay is never captured. Nothing happens while the focused window inhibits shortcuts. `osd.enable = off` turns all of this off.

## Shortcut sheet

`cmd+shift+question` (`toggle-help`) shows the binds active right now, defaults and your own, grouped by what they do. Binds the sheet does not know, such as chains, marks and modes, are listed under CUSTOM; `spawn` binds are under LAUNCH. In a [mode](#modes), it shows that mode's binds. `⌘` is `keyboard.cmd`, `⇧` Shift, `⌃` Ctrl and `⌥` Alt.

The sheet sits 24 px from the edges of the focused output, at `help.anchor`, and adapts to its size: it adds columns, continues long sections in the next column, then uses a smaller font. Rows that still do not fit are counted as `+N more` in the footer. Press the bind again or Escape to close it; Escape does not reach the focused window. Hint mode and the window switcher hide it while they run. It is drawn when shown or when its binds, output or font change, and reused otherwise; while closed it is not drawn. Screenshots and screencasts taken by apps never show it. While it is shown, the output cannot use direct scanout. A bind of yours on the key that makes `?` (`cmd+shift+slash` on US, `cmd+shift+comma` on AZERTY), even `none`, wins over the default. `help.enable = off` removes the default bind, so `cmd+shift+question` reaches apps again.

## Hint mode

With AT-SPI compatible apps such as Firefox, hint mode covers every clickable element. OCR is a best-effort fallback that detects URL-like text and underlined links, and still produces false positives.

Hint mode is off by default: set `hint.enable = on` and restart NeferWL.
Labels use the `font` key.
While it is off, nothing of hint mode runs or uses memory, and the `hint` bind
logs a notice once and does nothing. A reload does not change it.

`hint` labels the clickable elements (buttons, links, icons, fields) on the
focused output. Type a label to click its target; BackSpace erases a letter,
Escape cancels. No bind is set by default; for example `bind.cmd+g = hint`.

Labels use the `border.active` colour with a contrasting text colour, and
their size follows the screen's pixel density when `hint.size = auto`.
`hint.size` also accepts a text size from 6 to 72 logical pixels. Changing it
on reload cancels the shown labels; the next `hint` scan uses the new size.
Each label sits just outside
the top-left corner of its target. OCR targets whose text is an http, https or mailto URL open in the default
handler with `xdg-open` instead of being clicked; `www.` and bare domains become
`https://…`, and emails become `mailto:…`. Other OCR targets, including `file:`
and `ftp:` text, are clicked with `hint.text-click`; other sources use plain left clicks.
An OCR misread opens the misread URL, and an underlined link opens its visible
text, not its real href. This needs `xdg-open` in `PATH`; failures are logged
under `component=launcher`.

Labels are not part of screenshots and screencasts by default. With
`hint.capture = on` they appear in the captures that Wayland clients request
(including Exclude captures); the detector never sees them.
The capture indicator and the position hint stay out of every capture.
A reload applies `hint.capture` to the next frame.

### Where targets come from

`hint.sources` is an ordered chain of distinct sources, defaulting to `atspi, ocr`.
Each window is a unit together with its mapped popups. AT-SPI covers a unit when its accessible frame is matched and readable, even
when it has no actionable targets. Unmatched or failed units pass to the next
source. OCR and detector cover a unit only when they return at least one target.
On partial errors, only explicitly reported covered units are skipped. Only listed sources start, lazily on their first scan.
The chain is startup-only: restart after changing it.

| Source | Apps | Accuracy | Speed |
|---|---|---|---|
| `atspi` | Accessible browsers, GTK, Qt, Electron | Exact app-reported links and controls | Usually milliseconds |
| `ocr` | Terminals and other text-heavy apps | Best-effort URL-like text and underlined links only; small text can be misread | Usually hundreds of milliseconds |
| `detector` | Any app | Pixel-based clickable boxes; may miss or invent targets | Model/device dependent; one request per window |

OCR and detector read a crop bounding the window and its popups, not the whole
output. Targets outside that unit are discarded. Detector requests are sequential;
a dropped detector process skips the remaining windows until the next scan.

### Source settings and requirements

- **AT-SPI:** `hint.targets = clickable` includes links and controls;
  `links` filters accessibility targets only. Accessibility connects lazily;
  apps already running may need restarting. Chromium needs
  `--force-renderer-accessibility`, Electron `ACCESSIBILITY_ENABLED=1`, and Qt
  `QT_LINUX_ACCESSIBILITY_ALWAYS_ON=1`. A session D-Bus is required.
- **OCR:** targets URL-like text (schemes, `www.`, domains and email addresses)
  and underlined text, not generic words, menus, buttons or icons. Bare IPv4
  addresses, version numbers and common source-file names are not targets; an
  explicit URL scheme still makes an address clickable. Thin lines must match
  the text baseline and width; separators and box borders are rejected. Install `tesseract` and English language data (`tesseract-data-eng`).
  Missing tesseract disables OCR for the process lifetime. `hint.text-click`
  supplies modifiers for OCR clicks on targets without an openable URL (default
  `Ctrl+Shift`); OCR URLs open with `xdg-open`, and accessibility and
  detector targets receive plain clicks. Both this setting and `hint.targets`
  apply on reload.
- **Detector:** install `nefer-hints` in `PATH` or set `hint.detector` to its
  binary path, and point `hint.model` at its model directory. A Vulkan GPU is
  recommended; CPU fallback is slower. `hint.threshold` overrides the model's
  confidence threshold. These three settings are startup-only.

### Debugging hint mode

Set `log.debug = hints` for source-stage timings and detector messages.
With `NEFERWL_HINT_DEBUG=1` in NeferWL's startup environment, successful scans
write a raw PNG, annotated PNG and JSON under
`$XDG_STATE_HOME/neferwl/hints/` (default `~/.local/state/neferwl/hints/`).
JSON records each target's source, kind, window, rectangle and score, plus stages
(input windows, duration, errors and coverage) and per-window crops with popups.
Annotations use magenta for AT-SPI, cyan for OCR, green for detector, and
grey crop outlines with thin popup outlines. The most recent 50 scan groups are
kept. Dumps contain screen content in clear; delete sensitive captures after use.

### SDR expansion settings

Output `sdr-expand` accepts `off`, `auto` (default), or `always`. Intensity
is 0–1 (default 0.5); zero preserves SDR. Peak is 0 for automatic resolution
(config override, then EDID, then assumed 400 nits), or 200–10000 nits.
Decode defaults to `gamma22`; `srgb` selects piecewise sRGB for expanded content.
`auto` expands fullscreen windows classified as games, and only plain-SDR
surfaces on active HDR outputs with at least 1.5× headroom. `always` and rule
`on` relax the fullscreen/game requirements, but still require an active,
HDR-capable output with peak luminance above SDR reference white. Output `off`
and rule `off` disable expansion. Color-described surfaces and popups are never
expanded.

Rules merge per field in file order, last setting wins. A built-in rule for
`steam_app_\d+` runs before user rules and sets `sdr-expand = game`: Steam
X11 games are classified as games for auto mode, not forced past output gates.
Other X11 games need an app-ID rule because X11 carries no Wayland game content
type. `on` requests expansion eligibility; it does not bypass HDR/headroom gates.
Placement fields still apply only at first map.

### Process-lineage shell exclusions

`lineage.shells = wrapper, custom-launcher` adds process **comm** names to the
common-ancestor exclusion list. It reloads live and affects future first-map
lineage decisions; existing launcher edges are retained. Names are limited to
16 bytes. Defaults are `sh`, `bash`, `zsh`, `fish`, `dash`, `ksh`, `tcsh`, `csh`,
`nu`, `elvish`, `xonsh`, `env`, `sudo`, `doas`, `setsid`, `nohup`, `timeout`,
`systemd-run`, and `flatpak-spawn`. Generic launch wrappers (including
`flatpak-spawn`) do not establish application identity. Direct ancestor matches
are unaffected; common meeting points that are session leaders are excluded too.
