# Permissions

NeferWL uses one root-owned file, `/etc/neferwl/permissions`. Privileged
Wayland protocols are deny-by-default on the DRM desktop and in persistent
headless sessions: unlisted executables get no capabilities (caps).
Ephemeral headless sessions (`neferwl session new` by default, or
`--backend=headless --profile=ephemeral`) skip Wayland permission checks for
regular clients. Sandboxed clients are still refused and cannot see or bind
gated globals.

The DRM desktop control socket uses the file; headless control sockets give
same-user clients full control in either profile. The screencast D-Bus service
requires `capture` wherever it is enabled.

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
- Without `until=`, the line is permanent. The zero timestamp
  (`0001-01-01T00:00:00Z`) is invalid. The executable receives the union
  of its unexpired lines. `input` is suppressed whenever that union lacks
  `admin`, including when the last active `admin` line expires.
- A non-empty file must end with a newline: an unterminated last line
  invalidates the file.
- The file must be a regular file of at most 1 MiB. It and every parent
  directory must be root-owned and not symlinks. Group or world write access
  is forbidden, except on directories with the sticky bit set.

A missing, invalid, or untrusted file denies every gated feature. One bad line
invalidates the entire file.

## Allow everything

The line `allow-all` turns the checks off: every identified program holds
every cap, on Wayland and on the control socket. Sandboxed apps still hold
nothing, and nothing can capture while the session is locked. NeferWL logs a
warning at every load while it is on.

```sh
sudo neferwl permission allow-all on
sudo neferwl permission allow-all off
```

The line lives in the root-owned file, so a program of your user cannot turn
the checks off. `allow-all` refuses to run through `pkexec`: use `sudo` in a
terminal.

## Capabilities

| Cap | Allows | Example tools or commands |
|---|---|---|
| `read` | Read or subscribe to state on the control socket | `neferwl -s desktop state` |
| `act` | Run compositor actions on the control socket | `neferwl -s desktop do focus-workspace-next` |
| `input` | Inject input on the control socket; requires `admin` | `neferwl -s desktop key Super+Return` |
| `capture` | Capture through Wayland, D-Bus, or the control socket | `grim`, `nefercap`, GNOME portal |
| `admin` | Run administrative control commands, including `do reset-outputs` and actions that spawn programs | `neferwl -s desktop do spawn foot` (also needs `act`) |
| `keyboard` | Use a Wayland virtual keyboard | `wtype`, `wayvnc` |
| `pointer` | Use a Wayland virtual pointer | `neferwl pointer`, `wayvnc` |
| `input-method` | Act as a Wayland input method: read text around the cursor and intercept keyboard input | IBus |
| `clipboard` | Access the clipboard through Wayland data-control | `wl-copy`, `wl-paste`, `cliphist` |
| `windows` | List toplevel windows and workspaces, and use supported management requests | `grim`, `nefercap` |
| `outputs` | Manage output configuration and power | `wayvnc`, `wlr-randr` |

## Live reload and expiry

Change the file only by atomic replacement: use `neferwl permission`. For a
manual fix, write a copy in `/etc/neferwl` and `mv` it over the file (a
rename in the same directory). Editors such as `sudoedit` may rewrite the
file in place. As a precaution, an observed in-place write makes
the policy grant nothing until the file is closed or replaced. If the watched
directory disappears or moves, or the watch fails, the policy grants nothing
until NeferWL watches the configured path again and reloads it. If the watch
cannot be set up, the log asks for a restart to apply edits; timed grants
still expire.

When a client loses a cap, NeferWL handles its live objects as follows:

| Cap | What happens |
|---|---|
| `keyboard` | Virtual keyboards release held keys and become inert. |
| `pointer` | Virtual pointers discard queued input, release forwarded buttons and become inert. |
| `clipboard` | Data-control devices receive `finished`, their clipboard and primary selections are withdrawn, and their offers refuse further `receive` requests. |
| `input-method` | The input method receives `unavailable`, becomes inert and loses its seat slot and keyboard grab. |
| `windows` | Toplevel managers and lists receive `finished` and close their handles. Workspace managers receive `finished` and discard pending changes. |
| `outputs` | Output managers receive `finished` and cancel configurations not yet applied. A configuration already applied runs to completion and reports its real result. Output-power objects receive `failed` and become inert. |
| `capture` | Ext-image-copy capture sessions receive `stopped`, capture exclusions are removed, and D-Bus screencast sessions close. |

Capture frames already handed to the renderer can complete, but retries and
further frames must pass the gate. Revocation cannot take back data from a
clipboard pipe already handed to a client. Open desktop control connections
lose access to commands that require the cap.

NeferWL schedules a timer for the next expiry and rechecks the wall clock
every 10 seconds to catch forward clock changes or resume from suspend. Once
NeferWL records a grant as expired, the same executable and expiry cannot be
revived by moving the clock backward or reloading the file during that run.

## Manage grants

```sh
sudo neferwl permission list
neferwl permission denied  # refused programs; offers to allow them
sudo neferwl permission add --for 1h -- /usr/bin/wtype keyboard
sudo neferwl permission add -- /usr/bin/grim capture,windows
sudo neferwl permission add -- /usr/bin/wl-copy clipboard /usr/bin/wl-paste clipboard
sudo neferwl permission why /usr/bin/wtype keyboard
sudo neferwl permission why --pid 1234 keyboard  # use the client's PID
sudo neferwl permission rm -- /usr/bin/grim windows
sudo neferwl permission rm -- /usr/bin/wtype
sudo neferwl permission reset  # back to the packaged permissions
```

`list` shows one row per line, with expiry status and warnings. Omit `--for`
or use `--for 0` to merge caps into a permanent line or create one. A positive
Go duration (for example `--for 1h`) appends a separate timed line without
changing other grants. Successful edits prune expired lines across the file
and validate the resulting policy before replacing it.
With `--expect-id DEV:INO`, `add` checks the executable's device and inode
before editing and again just before replacing the file, and refuses the
grant on a mismatch. An explicit `--for` must be `0`, `0s` or a positive
duration; a value that rounds down to zero is refused.

`rm` revokes the named caps across every line for the executable and drops
empty lines. Omit the caps to remove all its lines. An edit must not leave
the edited executable with active `input` but no active `admin`; remove
`input` too if revoking its last active `admin` grant. Other executables are
not checked, so an expired `admin` elsewhere never blocks an edit. `why`
exits with status 0 only when the cap is allowed.
Only `add`, `rm` and `allow-all` require root.

Edits write the policy with mode `0644` so the compositor and unprivileged
`list` can read it. Executable paths and grants are visible to other local
users after an edit, even if the previous policy had a more restrictive mode.

## Denial notifications

Denial notifications are best-effort, on the DRM desktop only. They require
a trusted `notify-send`; headless sessions log denials instead. Denials for the same
executable (path, device and inode) within a 3-second window are grouped into
one notification. During the first 10 seconds of the session, denials wait
until the end of that window, and programs blocked at startup share one
notification (up to eight per notification), one short line per program.
For one program, the title names the refused permission, or counts them if
there are several; the body says what the program wants to do and where its
file is. For several programs, the title counts them and each line names the
permissions and the path. A long path shows only its start and end:
`neferwl permission denied` shows it whole.
Notifications with buttons are critical and do not expire: they stay until
answered (at most 12 hours). **Always allow all** and
**Allow all for 1 hour** grant, in one `pkexec` call, every listed program
whose file only root can modify. **Choose one by one** then shows each
program on its own. Repeat prompts for an executable are suppressed for
10 minutes. At most six prompts start per minute and three can be active at
once. Wayland also suppresses repeat reports per connection and cap under the
same policy; excess reports can be dropped.

**Allow for 1 hour**, **Allow for 24 hours**, and **Always allow** grant the
listed caps together and require a trusted `pkexec` and a running polkit
authentication agent. The packaged polkit policy requires administrator
authentication in an active session. NeferWL does not start an agent: start
one from your config, for example
`startup = /usr/lib/polkit-gnome/polkit-gnome-authentication-agent-1`
(package `polkit-gnome`). Without an agent, `pkexec` exits 127 and NeferWL
shows the `sudo` command instead. Timed grants are separate:
for example, granting `keyboard` for one hour leaves an existing permanent
`capture` grant unchanged. `input` and `admin` get a command instead of buttons.
A program whose path is not its canonical file also gets a command and a
warning. Every button and suggested command carries `--expect-id`. NeferWL
checks the executable identity before showing a notification and checks
identity and path trust again before running `pkexec`.
If `pkexec` is missing or the grant fails, a fallback notification can show
the `sudo` command with the selected duration. You can also grant from a terminal:

```sh
sudo neferwl permission add --for 1h -- /usr/bin/wtype keyboard
```

To see what the desktop refused, run `neferwl permission denied` as your
user, without `sudo`. It lists the programs refused since the session
started and still refused, with their missing caps, including those whose
notification was missed. In a terminal it then shows exactly what "allow
all" grants and offers it for an hour, a day or always, or to choose one by
one. It grants the accepted ones with `sudo /usr/bin/neferwl permission add
--expect-id …`, one call per duration, after checking each file again.
Programs your user can replace, and paths through a symbolic link, are left
out of "allow all" and offered one by one with a warning. `input` and
`admin` show the command to type instead. The session keeps the list in
`$XDG_RUNTIME_DIR/neferwl/denied` (mode 0600, at most 64 programs and
64 KiB) and removes it when it starts and stops. Any program running as
your user can write that file, so read the list before you allow it.

An object refused at creation waits, silent, instead of failing: virtual
keyboards and pointers, clipboard managers, window and workspace lists,
output management and output power. A grant activates it at once, so a
running program works without a restart. Requests sent while it waited
are dropped, not replayed: the program sends new ones after the grant. A
keyboard keeps the keymap sent while it waited, within 1 MiB per client
connection and 4 MiB for all clients; over either, it ignores keys until
it gets a new keymap. A refused input method, capture session or data-control
source still needs the program to try again. When a timed grant expires, the next denial is eligible to prompt again, subject
to the same limits.

## Packaged defaults and common tools

The packages grant only the GNOME screen-sharing portal, which asks you
before each share. Every other program, screenshot tools and input methods
included, gets a notification the first time it asks.

| Packaged paths | Caps |
|---|---|
| `/usr/lib/xdg-desktop-portal-gnome` (Arch), `/usr/libexec/xdg-desktop-portal-gnome` (Debian) | `capture` |

`sudo neferwl permission reset` puts this file back, dropping every other
grant and allow-all; it keeps the previous file as
`/etc/neferwl/permissions.bak` (mode 0600). It asks first; `--yes` skips the
question. Like allow-all, it refuses to run through `pkexec`.

Verified minimum grants for common use:

| Tool | Caps |
|---|---|
| `grim`, `nefercap` (including window selection) | `capture,windows` |
| `wayvnc` (output streaming with keyboard and pointer, as tested by `make e2e-wayvnc`) | `capture,keyboard,pointer` |
| `wtype` | `keyboard` |
| `wl-copy`, `wl-paste` | `clipboard` |

Optional requests observed: `wayvnc` also requests `outputs`, but does not
need it for the tested mode.

Denial behaviour depends on the wl-clipboard version; denied `wl-paste` may
abort. For `wl-paste --watch` piping to or invoking `cliphist`, grant the cap
to `wl-paste`, the Wayland client.

## Limits and recovery

- Gated Wayland and desktop control checks require Linux 6.5 or later for
  `SO_PEERPIDFD`. Without it, those clients cannot be identified and get no caps.
- A grant applies to anything the listed program does, not just the command
  you intended. For example, a listed `wtype` can type for any caller that
  can run it. Avoid granting caps to shells and interpreters.
- The CLI and prompts warn about user-writable executables or paths because a
  program running as that user could change the executable and use the grant.
  Use executables installed in root-controlled paths.

A broken permissions file does not lock you out. Layer-shell and session lock
for regular clients, physical input, and terminals do not depend on it. Run
`sudo neferwl permission list` to see the error. `add` and `rm` refuse to
edit an invalid file, so fix the entry in a copy and `mv` it over the file,
as described in [Live reload and expiry](#live-reload-and-expiry). If the
diagnostic names unsafe ownership or modes, correct those too.
