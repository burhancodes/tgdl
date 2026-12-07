# Disk Governor Design Note (`internal/diskgov`)

The Disk Governor is an always-on, auto-calibrated controller that prevents fast downloads from exhausting disk space before the Telegram uploader can drain completed files. It operates globally across all active jobs sharing `DownloadsDir()`.

---

## 1. Auto-Calibration (`Calibrate`)

At startup (`NewManager` / `Start`), on each new job start, and every 5 minutes when idle (never while paused), the governor probes `DownloadsDir()` via `statfs` (`fsutil.DiskSpace`) and sums any existing files in `DownloadsDir()` (counting orphaned files from prior runs until `cleanupOrphans` removes them).

`Calibrate(probe, floor, cap)` derives a `Policy` purely from:
- `usable = max(0, total - floor)` where `floor = MIN_FREE_DISK_BYTES` (default `2 GiB`)
- `cap = MAX_TOTAL_DOWNLOADS_BYTES` (`0` when unset)

### Named Constants

| Constant | Value | Purpose |
|---|---|---|
| `PauseUsableFrac` | `0.08` (8%) | Pause margin as a fraction of usable space |
| `PauseMarginMin` / `Max` | `512 MiB` / `10 GiB` | Clamp bounds for normal pause margin |
| `HysteresisUsableFrac` | `0.06` (6%) | Extra headroom above pause margin required to resume |
| `HysteresisMin` / `Max` | `256 MiB` / `8 GiB` | Clamp bounds for hysteresis gap |
| `TinyDiskUsableLimit` | `2 GiB` | Threshold below which degraded tiny-disk scaling applies |
| `TinyPauseFrac` / `TinyResumeFrac` | `0.25` / `0.40` | Degraded pause (25%) and resume (40%) fractions of usable space |
| `TinyThrottleBandFrac` | `0.25` | Degraded soft-throttle band width (25% of usable) |
| `FallbackPauseMargin` / `Resume` / `Band` | `1 GiB` / `1.5 GiB` / `1 GiB` | Conservative fallback when `statfs` fails |
| `SmallDiskLimit` / `LargeDiskLimit` | `20 GiB` / `200 GiB` | Tier boundaries for poll intervals and max pause ceilings |
| `Small` / `Medium` / `LargeDiskPollInterval` | `1s` / `2s` / `3s` | Base directory-walk interval (scaled up to `10s` for `>= 5000` files) |
| `Small` / `Medium` / `LargeDiskFastPoll` | `500ms` / `1s` / `2s` | Fast `statfs` check interval (`500ms` whenever download rate >= `20 MiB/s`) |
| `MinPauseEpisode` / `DefaultPauseEpisode` | `30s` / `2m` | Minimum and fallback per-episode pause duration |
| `Small` / `Medium` / `LargeDiskMaxPause` | `3m` / `4m` / `5m` | Ceiling on adaptive pause duration per episode |
| `SubprocMaxPauseCeiling` | `2m` | Stricter ceiling for `SIGSTOP`-paused subprocesses to avoid upstream timeouts |
| `SafetyWindow` | `30s` | Early-pause threshold when `headroom / (dlRate - ulRate) < 30s` |
| `MinThrottleBps` | `256 KiB/s` | Minimum download speed floor while in soft-throttle mode |

### Example Derived Policies (with `MIN_FREE_DISK_BYTES = 2 GiB`)

| Disk Total | Usable | Pause Margin | Resume Margin | Throttle Band | Walk Poll | Max Pause |
|---|---|---|---|---|---|---|
| `3 GiB` (tiny) | `1 GiB` | `256 MiB` | `409.6 MiB` | `256 MiB` | `1s` | `3m` (`2m` subproc) |
| `20 GiB` | `18 GiB` | `1.44 GiB` | `2.52 GiB` | `1.44 GiB` | `1s` | `4m` (`2m` subproc) |
| `500 GiB` | `498 GiB` | `10 GiB` | `18 GiB` | `10 GiB` | `3s` | `5m` (`2m` subproc) |
| `2 TiB` | `2046 GiB` | `10 GiB` | `18 GiB` | `10 GiB` | `3s` | `5m` (`2m` subproc) |
| Probe error | — | `1 GiB` | `1.5 GiB` | `1 GiB` | `2s` | `4m` (`2m` subproc) |

If `MAX_TOTAL_DOWNLOADS_BYTES` is set, the same `deriveMargins` rule is applied to `cap` against `capHeadroom = cap - onDiskBacklog`. Note that `MAX_TOTAL_DOWNLOADS_BYTES` is evaluated against **on-disk backlog**, not cumulative bytes downloaded.

---

## 2. Decision Policy (`Decide` & `AssignJobModes`)

1. **Hard floor**: If `free < floor`, immediately trigger `HardFail` (`ModeRun` is never replaced with a pause when already below the floor).
2. **Hysteresis**: Enter `ModePause` when `headroom < PauseMargin` (or projected time-to-fill `< SafetyWindow`). Stay paused until `headroom > ResumeMargin`.
3. **Soft throttle band**: When `PauseMargin <= headroom < PauseMargin + ThrottleBand`, if `uploadDrainRate >= downloadRate`, stay in `ModeRun` (uploads are already outrunning downloads). Otherwise scale download speed proportionally between `max(MinThrottleBps, uploadDrainRate)` and `GLOBAL_DOWNLOAD_SPEED_LIMIT`.
4. **Deadlock prevention**:
   - Never pause when `drainableBacklog == 0` or no uploader is active on pending files (either continue if headroom > 0, or fail clearly with `"not enough disk for the next file"`).
   - If a known incoming file size exceeds `headroom + drainableBacklog` (or `cap`), skip that file early instead of failing the job.
   - Never hold `heavySem` or `ulSem` while waiting; when paused, `uploadStage` skips batch cooldowns and keeps poll intervals short.
5. **Multi-job fairness**: When multiple streaming jobs run concurrently and headroom is non-severely low, the job(s) with the largest on-disk backlog are paused first (deterministic tie-break by job ID) while smaller jobs are throttled.

---

## 3. Enforcement Matrix (What Can and Cannot Be Paused)

| Source / Job Type | Throttled | Paused | Pre-flight Only | Mechanism |
|---|---|---|---|---|
| Direct HTTP, HLS, GoFile bypass, Google Drive, MEGA | Yes | Yes | No | `Gate.Wait(ctx)` + `pacing.Throttler.SetRate` in chunk copy loops |
| `aria2` HTTP / FTP (non-`waitAll`) | Yes | Yes | No | `aria2.changeGlobalOption` + `aria2.pause`/`unpause` (guaranteed unpause on exit/cancel) |
| `gallery-dl`, `cyberdrop-dl`, `umd-dl` | No | Yes (capped) | No | `SIGSTOP` / `SIGCONT` on process group (guaranteed `SIGCONT` on cancel/exit; capped at `2m`) |
| `rename` (batch Telegram files) | No | Yes | No | `Gate.CheckIncoming` + `Gate.Wait(ctx)` |
| Torrents / magnets / metalinks (`waitAll`) | No | No | **Yes** | `TorrentTotalSize` / `TotalLength` checked via `Gate.CheckPreflight`; suggests `--select` |
| `unzip` / archive-creation jobs (`waitAll`) | No | No | **Yes** | Cannot stream uploads until complete; checked via `Gate.CheckPreflight` |

Jobs that set `waitAll` (torrents, `unzip`, and archive-creation jobs) cannot free disk incrementally while downloading, so the governor does **not** pretend to pause them; instead, it fails fast before downloading if the known size exceeds available headroom.

---

## 4. Observability

- **Job Status Card**: displays `Paused: waiting for uploads to free disk (backlog ...)`, `Throttled (.../s, backlog ...)`, or `Resumed`.
- **`/status`**: displays a read-only `Disk Governor` block showing current `Mode`, `Headroom`, and `Backlog`.
- **Logs**: `slog.Info` logs the calibrated policy on startup and recalibration; `slog.Debug` logs every global mode transition with the derived policy parameters.
