# Screen capture

NeferWL supports `zwlr_screencopy_manager_v1` (used by `grim`) and `ext_image_copy_capture_manager_v1` (used by recorders).

- A red indicator shows on screen while something is captured.
- Sandboxed apps (Flatpak) must go through the [portal](#portals).

## Sources

With ext-image-copy-capture, a client can capture an output, a window, a workspace (even off screen, without bars) or a region of an output. The workspace and region sources use the NeferWL protocol in `internal/adapters/wayland/imagecapture/`.

For window capture, the ext-foreign-toplevel identifier has the stable format
`neferwl-<window id>-<mapping>`. The window ID matches `state.windows[].id`
in [control state](control.md#observe-state). The mapping number changes when
the window remaps, so the full identifier identifies one mapping.

- Screenshots and recordings over these protocols are 8-bit sRGB. HDR content is tone-mapped. Screen sharing through the [portal](#portals) keeps HDR.
- `zwlr_screencopy_manager_v1` offers shared-memory buffers and, when the GPU can write them, linux-dmabuf buffers (XRGB8888 or ARGB8888), so a recorder can keep frames on the GPU.
- Screencopy includes the cursor when the client requests it (opt-in).
- Without Vulkan sync-file export (such as on lavapipe), DMA-BUF capture and screencast are unavailable; headless capture uses CPU readback.
- `neferwl_capture_exclusion_manager_v1` lets a recorder keep its own HUD out of its frames.

## Virtual outputs

A [config-declared virtual output](config.md#virtual-outputs) is an ordinary capture
source, even when isolated from the pointer layout. For example:

```sh
grim -o tv tv.png
```

Select `tv` in an OBS output-capture source or use `wayvnc -o tv`. The same
permission, portal and lock-security restrictions apply. A virtual output with
`output.tv.hdr = on` is shared over the portal in HDR, like a physical one.

## The indicator

A 2-pixel red border surrounds the captured output, region or workspace. A captured window adds a small red square in the top-right corner of its output. No client can turn it off, and it never appears in the captured image.

A screenshot flashes the indicator for one second; a recording keeps it on.

## Permissions

D-Bus screencast always requires the `capture` cap. Wayland capture requires
it on the DRM desktop and in persistent headless sessions; it is also blocked
while those sessions are locked. See [Permissions](permissions.md) for grants,
defaults and troubleshooting. Where Wayland capture is gated, each wlr-screencopy
frame request is checked; ext-image-copy-capture frames can reuse the verdict
until a policy change or grant expiry.

## Portals

NeferWL serves the GNOME ScreenCast, DisplayConfig, Introspect and Screenshot D-Bus interfaces, so `xdg-desktop-portal-gnome` provides screen sharing and screenshots.

- **Screen sharing** in browsers and apps: install `xdg-desktop-portal-gnome` and run PipeWire. The portal dialog lists monitors and windows with their titles; the stream is a PipeWire video node. Without PipeWire, the ScreenCast interface is not offered.
- **GPU buffers only**: the stream's buffers are DMA-BUFs the GPU allocates (DRM format modifiers), and every frame is copied into them on the GPU, synchronised through the buffers' implicit fences. No frame goes through CPU memory and no shared-memory (memfd) buffer is offered: a program that cannot take DMA-BUF frames (or a GPU that cannot export them) gets no stream, and the cast ends with a `dmabuf` reason in the log. OBS, browsers, Sunshine and GStreamer's `pipewiresrc` take DMA-BUF. `wlr-screencopy` clients such as grim still get shared-memory frames.
- **Screenshots** through the portal, interactive or not: install [nefercap](https://github.com/bnema/nefercap), which writes the PNG.
- A cast keeps the indicator on until it ends. It ends when the caller loses `capture`, the session locks, the output or window goes away, the client stops it or disconnects, or NeferWL loses the D-Bus connection. When the receiving program stops reading, the stream pauses (no frames are rendered) and the cast stays open for the next reader, as in GNOME.
- **HDR**: sharing an output that shows HDR offers 10-bit PQ first (`xBGR_210LE`, BT.2020 primaries, SMPTE 2084, full-range RGB), with no tone mapping, and 8-bit sRGB (`BGRx`, `BGRA`) as the fallback for programs that do not take it. When the output turns HDR on or off, the stream renegotiates on the same PipeWire node: the receiving program keeps its stream. Window casts are 8-bit sRGB.
- Unsupported: area casts and casts of a monitor the cast itself creates (`RecordVirtual`; config-declared virtual outputs are shared like any output), and the "Select area" and "Window" choices of the screenshot dialog.

The packaged `neferwl-portals.conf` routes `ScreenCast` and `Screenshot` to the gnome portal.

The D-Bus interfaces are served on the session bus when NeferWL runs on a hardware session. The persistent [headless profile](server.md#profiles) serves them too; the ephemeral profile only with `--dbus`. Names already owned (by a GNOME session) are skipped.

Direct calls to the GNOME Screenshot interface can take a screenshot without a dialog if the caller has `capture`. The indicator still flashes. D-Bus capture callers without `capture` get `AccessDenied`.

### Sunshine

[Sunshine](https://github.com/LizardByte/Sunshine) streams an HDR output through the portal. Set its capture method in `sunshine.conf`:

```ini
capture = portal
```

Pick the output in the portal dialog, for example a virtual `tv` with `output.tv.hdr = on`.

To stream from a machine with no display, see [Game streaming with Sunshine](server.md#game-streaming-with-sunshine).
