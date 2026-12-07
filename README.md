# tgdl (Go)

A Telegram bot that downloads from direct links, HLS, torrents/magnets, Google Drive, MEGA, GoFile,
gallery-dl / cyberdrop-dl / UMD (`umd-dl`) sites, and uploads to Telegram or mirrors to GoFile,
FileDitch and Pixeldrain. Go rewrite of the Python `tgdl` project.

## Architecture

```
cmd/tgdl            entrypoint, dependency wiring, graceful shutdown
internal/
  config            env → typed Config (validated once)
  settings          typed registry, runtime overrides, persistence, encryption
  store             SQLite job repository (pure-Go driver, WAL)
  tg                Telegram interface + Bot API adapter (swap MTProto in here only)
  bot               command/callback handlers (thin: parse → enqueue)
  jobs              Manager (queue, per-job State, status card), pipeline, pluggable Sources
  dl                engines: direct HTTP, HLS, GoFile, gallery-dl/cyberdrop-dl runner
  torrent           aria2 RPC daemon supervisor, tracker list, Magnetio search client
  gdrive, mega      cloud downloaders (MEGA public-link protocol implemented natively)
  upload            GoFile / FileDitch / Pixeldrain uploads, per-user API keys
  rename            literal file renaming (pure Go, zero-copy, streaming)
  archive, media    extraction/creation, split-archive detection, ffmpeg wrappers
  netguard          SSRF-safe HTTP transport (checks the connected IP, not a pre-resolve)
  pacing, status, fsutil, auth, logging
```

Key design changes from the Python version:

* **Sources are plugins.** `jobs.Source{Name, Match, Fetch}` replaces the 900-line `if/elif` download
  function; `smartSource` splits mixed-URL batches into sequential per-backend groups, and all legacy
  commands remain as thin aliases to the unified `/dl` handler. See [docs/design-notes.md](docs/design-notes.md).
* **No global mutable registries.** Interactive prompts (archive choice, audio conversion,
  passwords) live in the job's own `State`, and disappear with it.
* **One cancellation model.** Every job has a `context.Context`; cancel kills subprocesses,
  aria2 GIDs and HTTP streams through it.
* **No engine recursion.** The gallery-dl ⇄ cyberdrop-dl fallback is an ordered chain per URL.
* **Auto-calibrated Disk Governor.** Streaming downloads automatically throttle or pause when disk headroom drops and resume as uploads drain, with live read-only status in `/status`. See [docs/disk-governor.md](docs/disk-governor.md).
* **SSRF protection at dial time**, covering redirects, DNS rebinding, HLS segments.
* **Zip-slip / tar traversal protection** in extraction; passwords never echoed to chat.
* Status card rendering is a pure function of a `Snapshot` (`internal/status`), unit-tested.

## Renaming files

Send a name, that's it.
* Single file: reply with `/rename The Cold Sato-san S01E01` → `The Cold Sato-san S01E01.mkv`
* Several files: `/rename batch`, send the files, then send one name per line.

The extension (`.mkv`, `.mp4` …) is kept automatically. See [docs/rename.md](docs/rename.md).

## Torrents & aria2

* `/dl <magnet | .torrent URL>` (or `/tor`, `/aria`) — download torrents, magnets, or metalinks headlessly (or reply to `.torrent`/`.metalink`)
* `/dl -e aria2 <url | magnet> [flags]` — multi-connection downloading (`-c 16 -s 16`, `--select`, `--cookie`, `--header`, `--out`, `--speed`)
* `/ts [-p provider] [-t type] <query>` — search across 24 torrent indexers. See [docs/torrents.md](docs/torrents.md).

## Mirroring to Web Hosts

Mirror files and links to GoFile, FileDitch, and Pixeldrain:
* `/m [-to hosts] [-tg] [-uz] <url…>` — mirror to enabled hosts (or specific hosts with `-to gofile,pd`)
* `/gofile <url…>` or `/gf` — mirror directly to GoFile (or download if a GoFile URL is passed)
* `/fileditch <url…>` or `/fd` — mirror directly to FileDitch (up to 150 GB, or 250 GB with account)
* `/pixeldrain <url…>` or `/pd` — mirror directly to Pixeldrain (up to 10 GiB)
* Pass `-tg` to also upload to Telegram, and `-uz` to extract archives before mirroring. Reply to any media or URL list.
* Store personal API keys or login tokens with `/gofilekey`, `/pdkey`, and `/fdkey`.

## Configuration & Runtime Settings

All bot configurations, environment variables, and runtime limits can be viewed and dynamically modified directly inside Telegram by the bot owner via `/settings`.

For detailed information on configuration keys, precedence layers, live updates, encrypted secrets, and text commands, see [docs/settings.md](docs/settings.md).

## Telegram transport (MTProto standalone)

tgdl communicates directly with Telegram servers over MTProto using `gotd/td`, bypassing the Bot API HTTP restrictions entirely.
Files up to 2,000 MiB (2 GiB) are streamed directly from/to disk in bounded 512 KiB chunks without requiring a local `telegram-bot-api` sidecar container.

## Build & run

```
go mod tidy          # resolves dependencies and writes go.sum
go vet ./... && go test ./...
go build -o tgdl ./cmd/tgdl
```

or `docker compose up -d --build`. Required keys are `TG_API_ID`, `TG_API_HASH`, and `TG_BOT_TOKEN` (see `.env.example`).

External tools used at runtime: `ffmpeg`, `aria2c`, `7z`/`unrar`/`unzip`, `gallery-dl`,
`cyberdrop-dl`, `umd-dl`, `node` (torrent-search sidecar in `scraper/`).

## Behaviour notes / known differences

* The "split large file?" prompt was dropped; oversized files split automatically (video-aware,
  binary fallback), as the previous default did.
* Interactive multi-part archive upload sessions (`/unzip` with manually uploaded parts) are not
  ported; use a URL, or a single archive.
