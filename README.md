# NeferWL

NeferWL is a tiling Wayland compositor for Linux, written in Go without cgo.
It uses Vulkan for composition and DRM/KMS for display output.

## Features

- **Hidden windows idle at 1 fps.** NeferWL sends one frame callback per second to windows on inactive workspaces, in a closed stash or behind a fullscreen window. A [live capture](docs/performance.md#window-visibility) keeps an off-screen window at its output’s cadence.
- Column-based tiling, tabbed groups, floating windows and per-output layouts.
- Live workspace overview and a stash for windows set aside from the layout.
- Direct scanout, variable refresh rate (VRR), explicit sync and HDR.
- [X11 applications via Xwayland and desktop integration](docs/desktop.md).
- [Screen, workspace and window capture](docs/capture.md) with an executable allowlist.
- [Virtual outputs and headless sessions](docs/server.md).
- [Command-line control](docs/control.md) for querying state, sending input and taking screenshots.

## How it works

Input events, client commits and display refreshes arrive at different rates.
NeferWL runs separate goroutines for each subsystem and passes messages over
[typed channels](internal/app/wiring.go). Only the core goroutine changes window
state, so rendering and input handling don't need to lock it.

- **Input** reads keyboard, pointer and touchpad events from libinput.
- **The Wayland server** manages client connections and forwards surface commits.
- **Core** processes input and client events, updates focus and layout, and builds a scene for each output.
- **Each output** runs its own render loop. It composites the scene with Vulkan or sends an eligible client buffer directly to the display. It submits the frame to DRM/KMS and reports the presentation time.

Core tracks whether each window is displayed, needed only for capture or suspended.
The Wayland server uses that state to pace frame callbacks.
Client buffers stay in shared or GPU memory, outside the Go heap.
See [Architecture](docs/dev/architecture.md) for content routing and memory reuse.

## Installation

- **Arch Linux (AUR):** `paru -S neferwl-bin` for a release or `paru -S neferwl-git` for `main`.
- **Ubuntu 24.04+:** install the `.deb` from [Releases](https://git.bnema.dev/neferwl/releases). The same page lists Linux archives for amd64 and arm64.
- **Source (Go 1.27):** `CGO_ENABLED=0 go build ./cmd/neferwl`.

The Arch and Ubuntu packages add a **NeferWL** session to the display manager.
Hardware testing is primarily on AMD GPUs with RADV.

## Configuration

NeferWL reads `$XDG_CONFIG_HOME/neferwl/config` (usually `~/.config/neferwl/config`).
Use one `key = value` per line. For example, to open a two-column workspace with `Super+D`:

```text
workspace.dev.column.1 = 1, code --new-window
workspace.dev.column.2 = 1, foot
bind.cmd+d = workspace dev
```

| Key | Default | Purpose |
| --- | --- | --- |
| `keyboard.layout` | system | XKB layout |
| `keyboard.cmd` | `super` | Modifier for `cmd` bindings |
| `terminal` | `$TERMINAL` or `foot` | Terminal command |
| `terminal.auto-open` | `first` | Open a terminal on the first workspace, on all empty workspaces or never |
| `startup` | none | Commands to run at session start |
| `layout.max-columns` | `2` | Number of columns that share the screen |
| `layout.overflow` | `cascade` | Layout beyond the column limit: `cascade`, `scroll` or `fixed` |
| `layout.gaps` | `0` | Space between windows |
| `output.<name>` | `preferred` | Display mode: `WxH[@Hz]`, `preferred`, `off` or `virtual WxH[@Hz]` |
| `stash.scope` | `workspace` | Separate stash per workspace, per output or global |

By default, `cmd+return` opens a terminal, `cmd+1` through `cmd+9` switch
workspaces, `cmd+o` toggles the overview and `cmd+s` toggles the stash.

Run `neferwl validate-config [path]` to check a file. Changes apply on save
except for `startup`, `xwayland` and `xwayland.xsettings`, which apply at the next start.

[Configuration reference](docs/config.md) · [Commented defaults](examples/config) · [All guides](docs/index.md) · [Developer documentation](docs/dev/index.md)

## License

[GNU Affero General Public License v3.0](LICENSE)
