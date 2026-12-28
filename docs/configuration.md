# Cookies & Task Controls

This guide explains per-user `cookies.txt` management, live task monitoring, job cancellation, and runtime configuration limits.

---

## Cookies Manager (`/cookies`)

Configure custom authentication cookies for `gallery-dl`, `cyberdrop-dl`, and `umd-dl` (e.g. SimpCity, Coomer).

### Syntax
```text
/cookies
```

### Uploading Cookies
1. Export cookies from your browser (e.g. using *Get cookies.txt* extension).
2. Upload `cookies.txt` to the Telegram bot chat.
3. Reply to the `cookies.txt` file with `/cookies`.
User cookie files exceeding 2 MiB are rejected.

---

## Live Task & Queue Dashboard (`/status`)

Monitor download/upload speeds, active tasks, queued items, and overall performance.

### Syntax
```text
/status
/status me
```

### Features
- **Live Progress Bars**: Real-time progress percentage, ETA, and transfer speed.
- **Pagination Controls**: `Prev` and `Next` buttons for managing large task queues.
- **Task Overview Mode**: Click `Overview` button to see job state counts (Downloads, Uploads, Archives, Conversions) and overall speed totals.
- **Inline Job Cancel Buttons**: Cancel any individual active task directly from the status display.

---

## Job Cancellation (`/cancel`)

Cancel active or queued jobs instantly.

### Syntax
```text
/cancel [job_id]
```

### Usage
- Cancel specific job ID:
  ```text
  /cancel abc12345
  ```
- Send `/cancel` without arguments to open an interactive selection menu of all your active/queued jobs.

---

## Authorization & Security Controls (`.env`)

Configure access control and security policies in `.env`:
- `AUTHORIZED_USER_IDS`: Comma-separated list of allowed Telegram user IDs (e.g. `12345678,98765432`).
- `MAX_JOBS_PER_CHAT`: Maximum concurrent active + queued jobs allowed per chat (default `3`).
- `MAX_TOTAL_DOWNLOADS_BYTES`: Optional cap on total `downloads_dir` storage usage. Aborts jobs exceeding this size.
- `MIN_FREE_DISK_BYTES`: Minimum free disk space required on `DownloadsDir()` before and during downloads and extractions (default `2147483648` = 2 GiB).
- `ALLOW_SHARED_UPLOAD_KEYS`: Fall back to owner's global API keys for uploaders (default `false`).
- `ALLOW_PRIVATE_NETWORK_URLS`: Allow downloading URLs resolving to private/reserved IP ranges (default `false` for SSRF protection).

---

## Heavy Task Gate & Archive Tool Settings (`.env`)

- `TG_MAX_CONCURRENT_HEAVY`: Global concurrency limit for heavy operations (archive extraction, folder archiving, MKV/MP3 conversion, large file splitting) (default `1`).
- `EXTRACT_THREADS`: Threads allocated to 7z for archive extraction (default `2`).
- `ARCHIVE_THREADS`: Threads allocated to 7z for folder archiving (default `2`).
- `ARCHIVE_ZIP_LEVEL`: Compression level for zip archives (default `1`).
- `MAX_EXTRACT_BYTES`: Maximum extracted directory size allowed before aborting extraction (default `21474836480` = 20 GiB).
- `MAX_EXTRACT_FILES`: Maximum number of files permitted in an extracted archive (default `200000`).

---

## Upload Batching & Album Limits (`.env`)

- `TG_ALBUM_MAX_BYTES`: Maximum combined size of a batch to send as an album (default `67108864` = 64 MiB). Batches exceeding this threshold are split or sent individually.
- `TG_UPLOAD_DELAY_MIN` / `TG_UPLOAD_DELAY_MAX`: Random delay range between individual file uploads.
- `TG_BATCH_SIZE`: Number of files uploaded before triggering `TG_BATCH_COOLDOWN_S`.
- `TG_UPLOAD_THREADS`: Concurrent chunk upload workers per MTProto file transfer (default `4`, clamped `1`–`16`, restart required). Replaces `TG_UPLOAD_POOL_SIZE`.
- `TG_DOWNLOAD_THREADS`: Concurrent chunk download workers per MTProto file transfer (default `4`, clamped `1`–`16`, restart required).
- `TG_MAX_INFLIGHT_UPLOAD_CHUNKS`: Global cap on concurrent MTProto upload chunk requests across all jobs (default `6`, clamped `1`–`32`, restart required).
- `TG_MAX_INFLIGHT_DOWNLOAD_CHUNKS`: Global cap on concurrent MTProto download chunk requests across all jobs (default `6`, clamped `1`–`32`, restart required).
- `PIN_STATUS_MESSAGE`: Automatically pin active job status cards in chat, and unpin upon completion/failure/cancellation (default `true`).

---

## Torrent & aria2 Settings (`.env`)

- `MAGNETIO_RPC_URL`: JSON-RPC 2.0 URL for the Magnetio scraper sidecar (default `http://magnetio-scraper:8080/rpc`).
- `MAGNETIO_RPC_SECRET`: Shared secret authentication token matching the scraper sidecar (`RPC_SHARED_SECRET`).
- `SCRAPER_PROXY_URL`: Outbound HTTP or SOCKS proxy URL for scraper sidecar requests (e.g. `socks5h://proxy:9050`).
- `SCRAPER_PROXY_PROVIDERS`: Comma-separated provider IDs that must use the proxy (default empty, applies to all providers).
- `SCRAPER_DISABLED_PROVIDERS`: Comma-separated provider IDs to disable in the scraper sidecar.
- `TORRENT_TIMEOUT`: Timeout in seconds for torrent downloads and search RPC requests (default `120`).
- `SEARCH_LIMIT`: Maximum search results to fetch for Telegraph pagination (default `300`).
- `ARIA_MAX_CONCURRENT_DOWNLOADS`: Maximum concurrent downloads in aria2 daemon (default `1`).

---

## Universal Media Downloader (`umd-dl`) Settings (`.env`)

- `UMD_ENABLED`: Enable `umd-dl` auto-detection and fallback (default `true`, live-configurable via `/set`).
- `UMD_BINARY`: Optional path override for the `umd-dl` binary (default empty = look up `umd-dl` on `PATH`, read-only).

---

## MTProto Standalone Transport

tgdl connects directly to Telegram DCs using native MTProto (`gotd/td`).
Uploads stream 512 KiB chunks directly from disk across `client.Uploader()`'s shared home-DC media-only connection pool (fixed size `8`, `TG_UPLOAD_THREADS` default `4`, global cap `TG_MAX_INFLIGHT_UPLOAD_CHUNKS` default `6`) with zero whole-file memory accumulation. Downloads stream 512 KiB chunks in parallel (`TG_DOWNLOAD_THREADS` default `4`, global cap `TG_MAX_INFLIGHT_DOWNLOAD_CHUNKS` default `6`) across shared per-DC media-only pools (fixed size `2`, up to `4` requests/conn) with adaptive per-DC scheduling (`Start: 4`, `Max: TG_MAX_INFLIGHT_DOWNLOAD_CHUNKS`) and CDN redirect support directly to disk. Every primary, upload, file-DC, and CDN request passes through one shared `rpcGuard` middleware chain handling coordinated `FLOOD_WAIT`/`FLOOD_PREMIUM_WAIT` cooldowns, burst summary logging, global in-flight caps, and bounded per-part upload retries on timeout/5xx. The optional per-kind rate limiter stays disabled by default (`0`). No external Bot API container is required.

---

## Memory Limits & Profiling (`.env`)

- `TGDL_MEMORY_LIMIT_MB`: Set explicit Go memory limit (in MB) via `debug.SetMemoryLimit` (defaults to 75% of cgroup limit if unset).
- `TGDL_PPROF`: Set to `1` to expose `net/http/pprof` on `127.0.0.1:6060`.

---

## File Renaming Settings (`.env`)

- `RENAME_MAX_BATCH`: Maximum number of files permitted in a single batch rename session (default `30`).
- `RENAME_SESSION_TTL`: Duration before an inactive batch rename session expires and is cleaned up (default `30m`).

---

## Mirroring & Host Uploads (`.env`)

- `MIRROR_HOSTS`: Comma-separated list of globally enabled mirror hosts (default `gofile,fileditch,pixeldrain`).
- `MIRROR_RETRIES`: Number of retry attempts on network error, timeouts, 5xx, or 429 (default `3`).
- `PIXELDRAIN_API_KEY`: Global/owner Pixeldrain API key.
- `GOFILE_API_KEY`: Global/owner GoFile API key.

Commands & Flags:
- `/m [-to hosts] [-tg] [-uz] [-p pass] <url...>`: Mirror to enabled hosts (or specific hosts via `-to gofile,pd,fd`).
- `/gofile [-tg] [-uz] <url...>` (aliases: `/gf`, `/gfup`): Mirror directly to GoFile (or download if a GoFile link is passed).
- `/fileditch [-tg] [-uz] <url...>` (aliases: `/fd`, `/fdup`): Mirror directly to FileDitch (150 GB limit, 250 GB with account).
- `/pixeldrain [-tg] [-uz] <url...>` (aliases: `/pd`, `/pdup`): Mirror directly to Pixeldrain (10 GiB limit).
- Personal keys: `/gofilekey`, `/pdkey`, `/fdkey` to store per-user account keys or tokens.
- Flags: `-to` selects mirror hosts, `-tg` also uploads to Telegram, `-uz` extracts archives before mirroring.

