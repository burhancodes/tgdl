# Unified Smart Downloader Reference

This guide covers the unified `/dl` command (aliases `/d`, `/get`), backend auto-detection, mixed-URL batches, engine overrides, mirroring, and legacy command presets.

---

## Smart Downloader (`/dl`, `/d`, `/get`)

The `/dl` command accepts any mix of:
- Direct HTTP/HTTPS file links and VOD HLS (`.m3u8`) playlists
- Google Drive files and folders
- MEGA files and folders (`mega.nz`, `mega.co.nz`, `mega.io`)
- GoFile share and bypass links
- Magnet links, `.torrent` URLs, `.metalink`/`.meta4` URLs, and `ftp://` links
- Gallery/site links (handled by `gallery-dl`, `cyberdrop-dl`, or `umd-dl` depending on host)
- A replied `.txt` file containing URLs (up to 2 MiB)
- A replied `.torrent`, `.metalink`, or `.meta4` file
- Replied Telegram media (with `-uz` to extract or `-m` / `-to` to mirror)

> Note on `/get`: when `/get` is given a URL, download flag, or reply (media, `.txt`, `.torrent`, or message with URLs), it runs a download; otherwise `/get <KEY>` inspects a runtime setting for the bot owner.

### Syntax
```text
/dl [flags] <url...>
/d [flags] <url...>
/get [flags] <url...>
```

### Engine Override (`-e` / `--engine`)
Force a specific backend instead of auto-detection:
```text
/dl -e direct <url>
/dl --engine=aria2 -c 16 -s 16 <url>
/dl -e gallery-dl <url>
/dl -e cyberdrop-dl <url>
/dl -e umd -l 20 <url>
```
Supported engines: `direct`, `aria2`, `gallery-dl`, `cyberdrop-dl`, `umd`.

---

## Universal Media Downloader (`umd-dl`)

When `UMD_ENABLED=true` (default), `/dl` automatically routes supported UMD sites:
- **UMD-specialty sites (UMD tried first, then `gallery-dl` → `cyberdrop-dl`):**
  - Fapello (`fapello.com`)
  - Imaglr (`imaglr.com`)
  - JpgFish (`jpg5.su`, `jpg6.su`, `jpg7.cr`)
  - Saint (`saint.to`, `saint2.su`, `saint2.cr`, `turbo.cr`)
  - SimpCity (`simpcity.cr`, requires `/cookies`)
- **Overlap sites (`gallery-dl` → `cyberdrop-dl` tried first, with `umd-dl` as fallback):**
  - Bunkr (`bunkr.*`), Coomer (`coomer.*`), Cyberdrop (`cyberdrop.*`), Erome (`erome.com`), Kemono (`kemono.*`), Reddit (`reddit.com`), RedGifs (`redgifs.com`).
- **Safe UMD flags via `/dl -e umd`:** `-l` / `--limit` (max files), `-p` / `--parallel` (1–10), `-e` / `--extensions` (comma-separated extensions), `--no-cache`. File-loading flags (`--cookies-file`, `--cf`, `--cookies-auto`, `-d`) are rejected; upload your `cookies.txt` via `/cookies` instead (used for SimpCity and Coomer).

### Mixed-URL Batches
When multiple URLs of different types are passed together (space-separated or via a replied `.txt` file):
- URLs are classified offline in the exact order you provided.
- Consecutive Drive, MEGA, GoFile, or direct URLs are batched together; torrent/aria2 and gallery/web URLs run one per group.
- Each group runs sequentially in its own `g01`, `g02`, ... subdirectory so filenames never collide and upload order matches your input order.
- If one group fails, it is recorded in the skipped list and remaining groups continue.

---

## Legacy Command Presets (Aliases)

All existing per-service commands remain registered as thin presets to the unified handler:

| Command | Aliases | Preset Behaviour |
| :--- | :--- | :--- |
| `/dl` | `/d`, `/get` (with URL/flags/reply) | Auto-detect backend per URL |
| `/direct` | — | Forces `-e direct` |
| `/gdl` | `/gallerydl` | Forces `-e gallery-dl` |
| `/cdl` | `/cyberdropdl` | Forces `-e cyberdrop-dl` |
| `/tor`, `/aria` | — | Forces `-e aria2` (accepts aria2 flags) |
| `/mega` | `/meganz` | Auto-detects MEGA links |
| `/gd2tg` | `/gdrive`, `/gd` | Auto-detects Drive links (reply to `.json` to save credentials) |
| `/gfdl` | `/gf2tg` | Downloads GoFile links (accepts bare content IDs) |
| `/unzip` | — | Enables `-uz` extraction |
| `/m` | `/mirror` | Mirrors to enabled hosts (`-to` selects hosts) |
| `/gofile` | `/gf`, `/gfup` | Downloads if given a GoFile link; otherwise mirrors to GoFile |
| `/fileditch` | `/fd`, `/fdup` | Mirrors to FileDitch (`-to` rejected) |
| `/pixeldrain` | `/pd`, `/pdup` | Mirrors to Pixeldrain (`-to` rejected) |

---

## Supported Command Flags

| Flag | Aliases | Description |
| :--- | :--- | :--- |
| `-e <engine>` | `--engine` | Force engine (`direct`, `aria2`, `gallery-dl`, `cyberdrop-dl`). |
| `-m` | `-mirror`, `--mirror` | Enable mirror mode instead of Telegram upload. |
| `-to <hosts>` | `--to` | Target specific mirror hosts (e.g. `gofile,pd,fd`). Rejected on host-specific presets. |
| `-tg` | `--tg` | Also upload output to Telegram when mirroring. |
| `-uz` | `-unzip`, `--unzip` | Automatically extract downloaded archive files upon completion. |
| `-p <pass>` | `-pass`, `--pass`, `--password` | Specify decryption password for protected archives. |

When routing to `aria2` (magnet/torrent/metalink/`ftp://` targets or `-e aria2`), aria2 flags such as `-c`, `-s`, `--select`, `--cookie`, `--header`, `--out`, `--speed`, `--proxy`, and `--opt k=v` are also supported.
