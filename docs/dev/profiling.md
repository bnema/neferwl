# Profiling

Run these from another TTY or over SSH:

```sh
# CPU, Go and C frames
pgrep -ax neferwl
# Set PID to the compositor process ID from the list above.
perf record -g -p "$PID" -- sleep 8
perf report --children --percent-limit 1

# Allocations
neferwl --backend=drm --pprof=localhost:6060
go tool pprof -sample_index=alloc_objects -top http://localhost:6060/debug/pprof/heap

# One line per GC cycle
GODEBUG=gctrace=1 neferwl --backend=drm
```

`make tty` serves pprof on `localhost:6060` by default (`make tty PPROF=` turns it off).

Logs are in `~/.local/state/neferwl/runs/<backend>/`, with `latest.log` pointing at the newest run. `--debug=all` enables every category except the noisy `drm-flip`, `input-motion`, `input-keys`, `wayland-damage` (one `client damage` entry per client commit) and `render-damage` (one `frame damage` entry per rendered frame); name them to turn them on.

## Frame stats

Every 10 s, each output logs a `stats` entry:

| Field | Meaning |
|---|---|
| `missed_vblanks` | Frames that flipped more than 1.5 refresh periods late (not counted under VRR) |
| `max_flip_interval_ms` | Longest gap between two flips |
| `max_commit_delay_ms` | Longest wait from "frame due" to commit |
| `late_fences` | Missed vblanks where the GPU finished too late (needs `--debug=drm-flip`) |
| `redrawn_pixels` | Pixels drawn |

If outputs report flips faster than the display loop reads them, wayland merges them and logs a warning with `merged` at most every 10 s.

Missed vblanks with `late_fences` mean the GPU was late. Without `late_fences` but with a large `max_commit_delay_ms`, the CPU was late.

## Benchmark scripts

All scripts run a private, non-setcap compositor; never profile or restart the live session.

- `tools/bench/idle-budget.sh <seconds>` starts a headless compositor with no client, waits 70 s for stats and trim warmup, then reports frames, voluntary context switches/s, CPU % and `stats` lines over the window. It exits non-zero if any frame was rendered while idle.
- `tools/bench/bench.sh <page> <seconds>` measures frame cost with a client page such as `spin60.html` or `gif.html`. `BENCH_KEEP=1` keeps the run directory and processes for inspection.
- `tools/bench/gpumem.sh <pid>` prints VRAM, GTT and engine-time accounting from the process's DRM fdinfo, counting each DRM client once even when several fds refer to it.

Compare repeated-run medians, and note the revision and any concurrent host or GPU load, before and after a perf-sensitive change.
