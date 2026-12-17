# Control protocol

Wire reference for the control socket of headless sessions and the desktop. For sessions, targeting and CLI
usage, see [Session control](../control.md).

## Connection

Each session listens on `$XDG_RUNTIME_DIR/neferwl/sessions/<id>/control.sock`
(directory `0700`, socket `0600`). The server reads the peer's credentials with
`SO_PEERCRED` and closes connections from another uid. On a headless session
an accepted connection has every capability: `read`, `act`, `input`, `capture`,
`admin`.

The DRM desktop serves the same protocol as session `desktop`, with capabilities
from the root-owned `/etc/neferwl/control-allow` (see
[Session control](../control.md#the-desktop-session)). The executable behind
the connection is pinned at accept; the grant is asked again for every request,
so a reload applies at once. A peer that has since run another program, or
whose identity cannot be read, holds no capability. The desktop refuses
`output-add`, `output-rm` and continuous `shot` with `bad-request`.

Messages are JSON lines: one object per line, in both directions. A connection
handles one request at a time: the next line is read after the previous reply
is sent. Open several connections for concurrent requests.

`id` is optional and may be any JSON value; the reply echoes it, or carries
`null` when it is missing. A line that does not decode into a request (invalid
JSON, or a field of the wrong type) is answered `bad-request` with `id: null`,
even when it carried an `id`.

## Handshake

```json
{"id":1,"op":"hello"}
{"id":1,"ok":true,"v":1,"caps":["read","act","input","capture","admin"],"commands":[{"name":"output-add","arg":"MODE","kind":"admin","caps":["admin"],"summary":"Add a runtime virtual output, optionally with an EDID identity."},...],"events":["state","locked","end","input"]}
```

`hello` is optional: every op works on a fresh connection. `v` is always `1` and
is not negotiated. The reply has no `done`, `diff` or `state`. `caps` lists the
capabilities the caller holds now (`[]` for none), and `commands` only the
catalog entries whose `caps` the caller holds in full. `commands` is the
catalog: each entry has `name`, `arg`, `kind` (`action`,
`action-arg`, `query`, `inject`, `shot`, `admin`), `caps` and `summary`. Action
names are the bind actions; `do` has no automation-only names. Additive changes
keep `v: 1`; clients ignore unknown fields. `events` lists the stream kinds the
server supports, regardless of the caller’s caps. It is `[]` without
subscriptions and omits `input` without a user-input source.

## Requests

| `op` | Fields | Capability |
|---|---|---|
| `do` | `action` (name and arguments, e.g. `"focus-workspace 2"`), `target`, wait fields | `act` |
| `inject` | `kind` and its fields (below), wait fields | `input` |
| `query` | `what`: non-empty, passed to core, which answers only `"state"` (anything else is `bad-request`) | `read` |
| `subscribe` | none; see [Subscriptions](#subscriptions) | `read` |
| `shot` | `outputs`, `inline`, `raw`, `timeout` | `capture` |
| `shot` (continuous) | `every_frame` or `stop`, `outputs`, `dir`, `raw` | `capture` |
| `output-add` | `mode` (`WxH[@Hz]`), optional `name` and `edid_id` (1–64 of `[0-9a-zA-Z._-]`) | `admin` |
| `output-rm` | `name` | `admin` |

Wait fields, on `do` and `inject`:

| Field | Type | Default | Meaning |
|---|---|---|---|
| `wait` | `"committed"`, `"settled"`, `"presented"` | `"settled"` | Completion level |
| `until` | string | none | State predicate |
| `timeout` | Go duration string | `"10s"` | Bound on the wait, at most `5m` |
| `shot` | `true`, `false` or a list of output names | none | Capture after the wait; implies `presented`. Any other value is `bad-request` |

`target` (`do` only) is `mark:NAME` (1 to 64 characters of `[A-Za-z0-9_-]`)
or `id:N` (a positive decimal window ID from `state.windows`). The action
runs on that window without moving focus. A malformed target, a chain of
several actions or an action that cannot be targeted is `bad-request`. Both
forms only match windows listed in `state.windows`; any other target is
`no-target`. See
[Session control](../control.md#act-on-a-marked-window).

A `shot` request takes `timeout` too: it bounds the wait and the capture
together.

### Inject kinds

| `kind` | Fields | Meaning |
|---|---|---|
| `key` | `combo` | Press and release a combination such as `Super+Return` |
| `type` | `text` | Type text through the session keymap |
| `press`, `release` | `combo` | Press, or release in reverse order |
| `pointer` | `cmd`, `args` | `move` with absolute global logical `x`, `y` strings; `click` (default `left`), `down`, `up` with `left`, `right` or `middle` |
| `swipe` | `fingers` (3 or 4), `dir` | Touchpad swipe `up`, `down`, `left` or `right` |

```json
{"id":1,"op":"inject","kind":"key","combo":"Super+Return","until":"window-mapped app_id=foot"}
{"id":2,"op":"inject","kind":"pointer","cmd":"move","args":["320","240"]}
{"id":3,"op":"inject","kind":"swipe","fingers":4,"dir":"down","wait":"presented"}
```

Injected input goes through the core input path, so compositor binds run as
for a physical device. The first injection on a connection announces an input
device named `control` (for `output.<name>.input = control`).

## Wait semantics

- `committed`: the action or input batch has been applied to core state.
- `settled`: animations are finished and every affected window has committed
  its configured size.
- `presented`: the resulting scene has been presented on its outputs.

`until` is checked on top of the level; the reply comes when both hold.

| Predicate | Holds when |
|---|---|
| `window-mapped app_id=APP` | A window with that app ID mapped after the request |
| `window-mapped mark=NAME` | A window holds the mark now and did not before, a new window included |
| `focused app_id=APP` | A window with that app ID has focus |
| `focused mark=NAME` | The focused window holds the mark |
| `unmapped id=N` | Window `N` is gone |

`timeout` covers the wait and any capture together. A `timeout` above `5m` is
`bad-request` with `detail: "timeout exceeds 5m"`. On timeout the reply has
`error: "timeout"` and still carries `diff`, `state` and `late`: the action may
have run.

At most 64 requests wait at once per session (any request with `wait` above
`committed`, `until`, `shot`, `output-add` or `output-rm`). A further one gets
`busy` before it runs. Committed-only requests and `quit` are never refused for
this.

## Replies

```json
{"id":2,"ok":true,"done":"settled","diff":{"mapped":[2],"focus_from":1,"focus_to":2,"focus_changed":true},"state":{...},"late":null}
```

| Field | Meaning |
|---|---|
| `id` | Echo of the request `id` |
| `ok` | `true` on success |
| `done` | Level reached: `committed`, `settled`, `presented` |
| `diff` | Changes since the request: `mapped`, `unmapped` (window IDs), `focus_from`, `focus_to`, `focus_changed`, `workspaces` (`"OUTPUT:WS"` for each output whose shown workspace changed). Unchanged parts are omitted. |
| `rev` | Revision of the published state that `state` equals; see [Subscriptions](#subscriptions). Omitted on replies without a state |
| `state` | State after the request, in the state file's shape, without window titles |
| `late` | Window IDs still not settled at timeout: `[]` or a list on a `timeout` reply, `null` otherwise |
| `shots` | Captures: `{output, path, seq, png?}` |
| `dir` | Continuous capture: requested directory of the recording started or stopped; on a successful stop, omitted when nothing was still recording or the outputs had different directories; absent from failed stops |
| `error` | Error code, omitted on success |
| `detail` | Human-readable detail for some errors |

A reply to a caller without `read` omits `state`, `rev`, `diff` and `late`. A
request with `until` needs `read`.

A failed reply has `ok: false` and `error`, and keeps every field of the
shape: `diff: {}`, `late: null`, and a `state` that is empty (`null` or empty
arrays) when the request did not run. A request the control adapter rejects
(`bad-request`: invalid fields, undecodable line) has `done: ""`; one core
rejects (`unknown-command`, `forbidden`, `locked`, `busy`, `no-target`,
`bad-request` for an action chain) has `done: "committed"`. A `timeout` reply
is different: `done` is the level reached, `late` is a list (possibly `[]`) and
`state` is the partial state.

```json
{"id":5,"ok":false,"done":"committed","diff":{},"state":{"output":"","mode":"","outputs":[],"window":null,"windows":[],"workspaces":[],"stash_scope":"workspace"},"late":null,"error":"unknown-command"}
{"id":null,"ok":false,"done":"","diff":{},"state":{"output":"","mode":"","outputs":null,"window":null,"windows":null,"workspaces":null,"stash_scope":""},"late":null,"error":"bad-request","detail":"unknown injection kind"}
```

## Subscriptions

`{"id":X,"op":"subscribe"}` needs `read`. It answers `{"id":X,"ok":true}`, and
from then on the connection carries only event lines, one JSON object each.
Lines the client sends afterwards are ignored; the connection ends when the
client closes it or the server closes it. Refusals are ordinary replies and the
connection stays in request mode: `forbidden` without `read`, `busy` when 8
subscriptions are active on the server, `bad-request` when the session has no
event source.

| Line | Meaning |
|---|---|
| `{"event":"state","rev":N,"reset":true,"state":{...}}` | The full state. It is the first state line of a subscription, and the first after a `locked` line. It has no `prev` or `changed` |
| `{"event":"state","rev":N,"prev":P,"changed":[...],"state":{...}}` | A later state. `prev` is the `rev` of the last state line sent to this subscriber; `changed` names what differs from that line's state |
| `{"event":"input"}` | Non-control user input, with no key or pointer data and no revision. The server coalesces pending input per subscriber and never sends it while locked or without `read` |
| `{"event":"locked"}` | The desktop is locked. No state follows until a `reset` line |
| `{"event":"end","error":"forbidden"}` | The peer lost `read`. The server then closes the connection |

`state` has the shape of the state file. `changed` lists, in this order, any of
`focus` (focused output or window), `window` (the window set or a window's own
fields, such as marks), `workspace` (a window's workspace, an output's shown
workspace, the workspace structure), `geometry` (output placement, column,
tile and float rects) and `other` (`mode`, `help`, `stash_scope`, output
`hdr`).

`rev` numbers the published states: two lines or replies with the same `rev`
carry the same state, and a reply's `rev` is the `rev` of the stream line for
its state. One request can publish several states. A subscriber that reads
slowly receives the latest state only, so `prev` may be lower than `rev - 1`;
`changed` is still relative to the last line it received.

On the desktop, a lock suspends every stream: each subscriber gets one `locked`
line, no state bytes are written, and no `rev` is spent while it holds. On
unlock `rev` grows by exactly 1 whatever changed meanwhile, and each subscriber
gets a `reset` line. A client that connects during the lock gets `locked`
first. Headless sessions keep streaming while locked. The state file is not
suspended.

A subscriber is closed when a line cannot be written to it within 2 s: every
write to a connection has a 2 s deadline, and a write error closes the
connection too.

Closing a connection fully cancels the request it has in flight, its pending
waits end without a reply, and a subscription frees its slot. A client that
only closes its write side (`shutdown(SHUT_WR)`, as `printf ... | socat` does)
still gets the reply to its last request, then EOF.

## Captures

```json
{"id":4,"op":"shot","outputs":["HEADLESS-1"],"inline":true}
{"id":4,"ok":true,"done":"presented","shots":[{"output":"HEADLESS-1","path":"/run/user/1000/neferwl/sessions/demo/shots/7-HEADLESS-1.png","seq":7,"png":"iVBOR..."}],...}
```

An empty or missing `outputs` selects every output; an unknown name is
`bad-request`. Shots wait for presentation and write private 8-bit sRGB PNG
files under the session's `shots/` directory. `seq` is the presented scene
sequence. `png` (base64) is present only with `inline: true`; the file is
written anyway. `raw: true` on a single shot is `bad-request` with
`detail: "raw shots need --every-frame"`.

Continuous capture:

```json
{"id":5,"op":"shot","every_frame":true,"dir":"/tmp/frames","outputs":["HEADLESS-1"],"raw":false}
{"id":6,"op":"shot","stop":true}
```

`dir` must be absolute; it defaults to the session's `shots/frames`. With
several outputs, each writes to `<dir>/<output>/`. Each directory gets
`frame-NNNNNN.png`, `latest.png` (hard link to the newest frame) and
`frames.ffconcat`; `raw: true` adds `latest-pq.png` on HDR outputs. Frames are
skipped while the session is locked. `every_frame` with `stop`, or with
`inline`, is `bad-request`.

## Runtime outputs

```json
{"id":7,"op":"output-add","mode":"800x600@60","name":"extra"}
{"id":8,"op":"output-rm","name":"extra"}
```

The reply comes once core state lists or drops the output, within 10 seconds.

## Errors

| Code | Meaning |
|---|---|
| `bad-request` | Invalid JSON, unknown `op`, or invalid fields |
| `unknown-command` | `action` is not in the catalog |
| `no-target` | No mapped window matches the target ID or mark |
| `forbidden` | The connection lacks the capability, or holds none |
| `locked` | The session is locked: actions other than `quit`, input and captures are refused. On the desktop `query` and `quit` too, and pending waits end with it |
| `busy` | 64 requests are already waiting, 8 subscriptions are already active, or the capture backend is busy; retry later |
| `timeout` | The completion condition was not reached in time; partial results are included |
| `capture-failed` | A capture or the frame writer failed; see `detail` |

## Session startup

`neferwl session new` starts a detached child with stdin, stdout and stderr on
`/dev/null`:

```text
<executable> --backend=headless --profile=P --session-id=ID --ready-fd=3
             [--size=WxH,...] [--config=PATH] [--timeout=TTL] [extra flags...]
```

The child writes one JSON line with `id`, `wayland`, `control` and `display`
to fd 3 when ready, then closes it. EOF before that line means startup failed.
The child environment drops `WAYLAND_DISPLAY`, `WAYLAND_SOCKET`, `DISPLAY`,
`NEFERWL_SESSION`, `NEFERWL_CONTROL`, `NEFERWL_STATE` and `NEFERWL_SLOT`, and
`DBUS_SESSION_BUS_ADDRESS` unless `--dbus-session` is given.

Session metadata lives in `$XDG_RUNTIME_DIR/neferwl/sessions/<id>/meta.json`
beside `control.sock`, `state.json`, `shots/` and a lifetime `lock`.
`session ls` reclaims unlocked stale directories. `session rm` sends
`{"op":"do","action":"quit","wait":"committed"}` and waits for the lock to be
released; if the socket is unreachable, it sends SIGTERM only after checking
that the recorded PID runs the same executable.
