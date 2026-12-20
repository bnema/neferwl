# NeferWL

A Vulkan-based tiling Wayland compositor written in Go without cgo.

## Features

- [Secure by default](docs/permissions.md): programs cannot capture the screen,
  read the clipboard, type, or control windows until you allow them. A
  notification asks the first time; grants are tied to the executable file.
- Column-based tiling, tabbed groups, floating windows and per-output layouts.
- Live workspace overview and a stash for windows set aside from the layout.
- Direct scanout, variable refresh rate (VRR), explicit sync and HDR.
- [Hidden windows](docs/performance.md#window-visibility) idle at 1 FPS unless captured.
- [X11 applications via Xwayland and desktop integration](docs/desktop.md).
- [Screen, workspace and window capture](docs/capture.md).
- [Virtual outputs and headless sessions](docs/server.md).
- [Command-line control](docs/control.md) for querying state, sending input and taking screenshots.

## Installation

Use a Vulkan driver for your GPU. The packages install the runtime libraries.

**Arch Linux (AUR)**

```sh
paru -S neferwl-bin
```

Use `neferwl-git` instead of `neferwl-bin` to build from `main`.

**Ubuntu 24.04 or later**

Download the `.deb` for your architecture and `checksums.txt` from
[Releases](https://git.bnema.dev/neferwl/releases). In a directory containing only those two files, run:

```sh
sha256sum -c --ignore-missing checksums.txt && sudo apt install ./*.deb
```

**Optional packages (Arch and Ubuntu)**

Install `foot` for the default terminal and `fuzzel` for the application launcher.
For X11 applications, install `xwayland` on Ubuntu or `xorg-xwayland` on Arch.
For portal integration on Ubuntu, install `xdg-desktop-portal-gtk` and `xdg-desktop-portal-gnome`.

**Other distributions**

Releases include Linux archives for amd64 and arm64. To build from a checkout
with Go 1.27, run `make bin`. The executable is `bin/neferwl`.

## Quick start

No configuration file is required. Select **NeferWL** at login after installing
an Arch or Ubuntu package. Alternatively, log in on a text console (TTY) and
run `neferwl --session` (or `./bin/neferwl --session` from a source build).

By default, `cmd` means **Super**. Press `cmd+Return` to open a terminal.
Use `cmd+Left` and `cmd+Right` to switch between columns.

| Shortcut | Action |
| --- | --- |
| `cmd+Return` | Open a terminal |
| `Ctrl+cmd+Space` | Launch an application with fuzzel |
| `cmd+Q` | Close the focused window |
| `cmd+Arrows` | Focus a column or window |
| `cmd+Shift+Arrows` | Move a column or window |
| `cmd+1` … `cmd+9` | Switch workspace (physical digit keys) |
| `cmd+O` | Toggle the workspace overview |
| `cmd+S` | Show or hide the stash |
| `cmd+Shift+S` | Move a window into or out of the stash |
| `cmd+Shift+F` | Toggle fullscreen |
| `Ctrl+Alt+Backspace` | Quit NeferWL |

On first launch, bars, clipboard managers or screenshot tools may be blocked.
Allow them from the notification, or later with `neferwl permission denied`.

## Configuration

NeferWL reads `$XDG_CONFIG_HOME/neferwl/config` (usually `~/.config/neferwl/config`).
To start with the packaged defaults without overwriting an existing file:

```sh
mkdir -p "${XDG_CONFIG_HOME:-$HOME/.config}/neferwl"
cp -n /usr/share/doc/neferwl/config.example "${XDG_CONFIG_HOME:-$HOME/.config}/neferwl/config"
neferwl validate-config
```

For a source build, use [examples/config](examples/config) instead.
Use one `key = value` per line. For example, to open two terminals in a named workspace with `Super+D`:

```text
workspace.dev.column.1 = 1, foot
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

Run `neferwl validate-config [path]` to check a file. Changes apply on save
except for `startup`, `xwayland` and `xwayland.xsettings`, which apply at the next start.

## Architecture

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

## Hardware support

Development and testing primarily use AMD GPUs with Mesa RADV. Intel and
NVIDIA GPUs are untested by the maintainer. See [GPU selection](docs/config.md#gpus)
for multi-GPU setups.

## Documentation

- [Configuration](docs/config.md): keys, bindings, layouts and output settings.
- [Desktop integration](docs/desktop.md): clipboard, input methods, Xwayland and locking.
- [Screen capture](docs/capture.md): protocols, sources and portals.
- [Permissions](docs/permissions.md): executable grants, capabilities and denial prompts.
- [Performance](docs/performance.md): frame pacing, memory and VRR.
- [Headless sessions](docs/server.md): virtual outputs and streaming.
- [Session control](docs/control.md): actions, state queries and screenshots.
- [Development](docs/dev/index.md): architecture, testing and profiling.

## License

[GNU Affero General Public License v3.0](LICENSE)
