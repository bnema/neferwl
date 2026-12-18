# Permissions

NeferWL uses one root-owned file, `/etc/neferwl/permissions`. It denies access
by default: an unlisted executable gets no capabilities (caps). The file gates
commands on the DRM desktop control socket, Wayland and D-Bus capture, and the
privileged Wayland protocols below. The headless control socket instead gives
same-user clients full control; its Wayland protocols still use the file.

## Identity and sandboxes

A listed path must point to the file the client actually runs. NeferWL compares
the device and inode of the running executable with those of the listed path
as seen by the compositor. For Wayland, the first successful identity check
pins the executable; if a later check detects a different executable on the
same connection, that connection loses all caps. The desktop control socket
pins identity at accept time.

Clients connected through a Wayland security context (such as Flatpak apps)
never get gated globals. These protocol interfaces are neither advertised nor
bindable. The filter also hides layer-shell, session lock, DRM leasing,
keyboard shortcuts inhibition, and the security-context manager itself.
Sandboxed apps use the desktop portal for capture.

## File format

```text
# <absolute executable path> <cap>[,<cap>...] [until=<RFC3339>]
/usr/bin/grim capture,windows
/usr/bin/wtype keyboard until=2030-01-01T12:00:00Z
```

- Several lines may grant caps to the same executable. Use the real path shown by `/proc/<pid>/exe`,
  not a symlink. A clean path starts at `/` and has no `.` or `..` segments,
  repeated slashes, trailing slash, or control characters. Spaces in the path
  are allowed. Wildcards are not allowed.
- Separate caps with commas and no spaces. Unknown or empty caps are invalid.
  Blank lines and lines starting with `#` are ignored.
- Without `until=`, the line is permanent. The executable receives the union
  of its unexpired lines. `input` is suppressed whenever that union lacks
  `admin`, including when the last active `admin` line expires.
- The file must be a regular file of at most 1 MiB. It and every parent
  directory must be root-owned and not symlinks. Group or world write access
  is forbidden, except on directories with the sticky bit set.

A missing, invalid, or untrusted file denies every gated feature. One bad line
invalidates the entire file.

## Capabilities

| Cap | Allows | Example tools or commands |
|---|---|---|
| `read` | Read or subscribe to state on the control socket | `neferwl -s desktop state` |
| `act` | Run compositor actions on the control socket | `neferwl -s desktop do focus-workspace-next` |
| `input` | Inject input on the control socket; requires `admin` | `neferwl -s desktop key Super+Return` |
| `capture` | Capture through Wayland, D-Bus, or the control socket | `grim`, `nefercap`, GNOME portal |
| `admin` | Run administrative control commands, including actions that spawn programs | `neferwl -s desktop do spawn foot` (also needs `act`) |
| `keyboard` | Use a Wayland virtual keyboard | `wtype`, `wayvnc` |
| `pointer` | Use a Wayland virtual pointer | `neferwl pointer`, `wayvnc` |
| `input-method` | Act as a Wayland input method | IBus |
| `clipboard` | Access the clipboard through Wayland data-control | `wl-copy`, `wl-paste`, `cliphist` |
| `windows` | List toplevel windows and workspaces, and use supported management requests | `grim`, `nefercap` |
| `outputs` | Manage output configuration and power | `wayvnc`, `wlr-randr` |

## Live reload and expiry

Update the file by atomic replacement (as `neferwl permission` does). While
an in-place write is in progress, the policy grants nothing; the completed
file is checked when the writer closes it. If the watched directory disappears
or moves, the policy grants nothing until NeferWL can watch the configured
path and reload it. If the watch cannot be set up, the log asks for a restart
to apply edits; timed grants still expire.

When a grant is removed or expires, NeferWL revokes affected live Wayland
objects, such as virtual keyboards and clipboard devices. Open desktop
control connections also lose access to commands that require the cap.
NeferWL schedules a timer for the next expiry and rechecks the wall clock
every 10 seconds to catch forward clock changes or resume from suspend. Once
NeferWL records a grant as expired, the same executable and expiry cannot be
revived by moving the clock backward or reloading the file during that run.

## Manage grants

```sh
sudo neferwl permission list
sudo neferwl permission add --for 1h -- /usr/bin/wtype keyboard
sudo neferwl permission add -- /usr/bin/grim capture,windows
sudo neferwl permission why /usr/bin/wtype keyboard
sudo neferwl permission why --pid 1234 keyboard  # use the client's PID
sudo neferwl permission rm -- /usr/bin/grim windows
sudo neferwl permission rm -- /usr/bin/wtype
```

`list` shows one row per line, with expiry status and warnings. Omit `--for`
or use `--for 0` to merge caps into a permanent line or create one. A positive
Go duration (for example `--for 1h`) appends a separate timed line without
changing other grants. Successful edits prune expired lines.

`rm` revokes the named caps across every line for the executable and drops
empty lines. Omit the caps to remove all its lines. An edit must not leave
active `input` without active `admin`; remove `input` too if revoking the last
active `admin` grant. `why` exits with status 0 only when the cap is allowed.
Only `add` and `rm` require root.

Edits write the policy with mode `0644` so the compositor and unprivileged
`list` can read it. Executable paths and grants are visible to other local
users after an edit, even if the previous policy had a more restrictive mode.

## Denial notifications

When NeferWL can identify a blocked executable, it can show a desktop
notification. **Allow for 1 hour**, **Allow for 24 hours**, and **Always allow**
run `/usr/bin/neferwl permission add` through `pkexec`. The packaged polkit
policy requires administrator authentication in an active session.

Repeats for the same executable and cap are suppressed for 10 minutes, and
at most three prompts are active at once. `input` and `admin` denials show a
command instead of buttons. If `pkexec` is missing or the grant fails, the
notification can show the `sudo` fallback. If notifications are unavailable,
run the command in a terminal, for example:

```sh
sudo neferwl permission add --for 1h -- /usr/bin/wtype keyboard
```

## Packaged defaults and common tools

| Packaged paths | Caps |
|---|---|
| `/usr/bin/grim`, `/usr/bin/nefercap` | `capture,windows` |
| `/usr/lib/xdg-desktop-portal-gnome`, `/usr/libexec/xdg-desktop-portal-gnome` | `capture` |
| `/usr/lib/ibus/ibus-wayland`, `/usr/lib/ibus/ibus-ui-gtk3` | `input-method,keyboard` |

Caps from a tool probe:

| Tool | Caps |
|---|---|
| `grim` | `capture,windows` |
| `nefercap` | `capture,windows` |
| `wayvnc` | `capture,keyboard,pointer,outputs` |
| `wtype` | `keyboard` |
| `wl-paste --watch` / `cliphist` | `clipboard` |
| `wl-copy` | `clipboard` |

`wl-copy` and `wl-paste` exit with an error when denied. For `wl-paste --watch`
piping to or invoking `cliphist`, grant the cap to `wl-paste`, the Wayland client.

## Limits and recovery

- Wayland and desktop control checks require Linux 6.5 or later for
  `SO_PEERPIDFD`. Without it, those clients cannot be identified and get no caps.
- A grant applies to anything the listed program does, not just the command
  you intended. For example, a listed `wtype` can type for any caller that
  can run it. Avoid granting caps to shells and interpreters.
- The CLI and prompts warn about user-writable executables or paths because a
  program running as that user could change the executable and use the grant.
  Use executables installed in root-controlled paths.

A broken permissions file does not lock you out. Layer-shell and session lock
for regular clients, physical input, and terminals do not depend on it. Run
`sudo neferwl permission list` to see the error, then use
`sudoedit /etc/neferwl/permissions` to fix the entry. If the diagnostic names
unsafe ownership or modes, correct those too.
