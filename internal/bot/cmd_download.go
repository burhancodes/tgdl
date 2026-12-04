package bot

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/burhanverse/tgdl/internal/dl"
	"github.com/burhanverse/tgdl/internal/pacing"
	"github.com/burhanverse/tgdl/internal/tg"
	"github.com/burhanverse/tgdl/internal/upload"
)

type dlPreset struct {
	engine          string
	mirror          bool
	unzip           bool
	hosts           []upload.HostID
	gofileSmart     bool
	allowBareGofile bool
}

var validEngines = map[string]bool{
	"direct":       true,
	"aria2":        true,
	"gallery-dl":   true,
	"cyberdrop-dl": true,
	"umd":          true,
}

func (a *App) cmdHelp(ctx context.Context, u *Update) {
	text, kb := helpPage("main")
	if _, err := a.tg.Send(ctx, u.Message.Chat.ID, text, tg.SendOpts{Keyboard: kb, ReplyTo: u.Message.ID}); err != nil {
		slog.Warn("send help failed", "err", err)
	}
}

func urlsFromText(text string) []string {
	var out []string
	for _, t := range strings.Fields(text) {
		if isURLToken(t) {
			out = append(out, t)
		}
	}
	return out
}

func (a *App) urlsFromTextFile(ctx context.Context, f *dl.TGFile) ([]string, error) {
	dir, err := os.MkdirTemp(a.cfg.DownloadsDir(), "tmp_txt_")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	p, err := a.tg.Download(ctx, tg.FileRef{FileID: f.FileID, Name: f.Name, Size: f.Size}, dir, nil)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if st.Size() > 2<<20 {
		return nil, errors.New("URL list file exceeds 2 MiB limit")
	}
	file, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var out []string
	sc := bufio.NewScanner(io.LimitReader(file, 2<<20))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if isURLToken(line) {
			out = append(out, line)
		}
	}
	return out, sc.Err()
}

func (a *App) collectURLs(ctx context.Context, m *Message, fromTokens []string) []string {
	urls := append([]string(nil), fromTokens...)
	if len(urls) > 0 || m.ReplyToMessage == nil {
		return urls
	}
	r := m.ReplyToMessage
	if r.Document != nil && strings.HasSuffix(strings.ToLower(r.Document.FileName), ".txt") {
		if list, err := a.urlsFromTextFile(ctx, mediaOf(r)); err == nil {
			return list
		} else {
			slog.Warn("read replied text file failed", "err", err)
		}
	}
	return urlsFromText(textOf(r))
}

func isTorrentOrMetalinkDoc(doc *Document) bool {
	if doc == nil {
		return false
	}
	low := strings.ToLower(doc.FileName)
	return strings.HasSuffix(low, ".torrent") || strings.HasSuffix(low, ".metalink") || strings.HasSuffix(low, ".meta4")
}

func isAriaTargetURL(u string) bool {
	low := strings.ToLower(strings.TrimSpace(u))
	if strings.HasPrefix(low, "magnet:") || strings.HasPrefix(low, "ftp://") ||
		strings.HasPrefix(low, "torrent:") || strings.HasPrefix(low, "metalink:") ||
		strings.Contains(low, "magnet:?xt=") {
		return true
	}
	if i := strings.IndexAny(low, "?#"); i >= 0 {
		low = low[:i]
	}
	return strings.HasSuffix(low, ".torrent") || strings.HasSuffix(low, ".metalink") || strings.HasSuffix(low, ".meta4")
}

func hasAriaTarget(urls []string) bool {
	for _, u := range urls {
		if isAriaTargetURL(u) {
			return true
		}
	}
	return false
}

func isDownloadFlagToken(t string) bool {
	low := strings.ToLower(strings.TrimSpace(t))
	if eq := strings.Index(low, "="); eq > 0 && strings.HasPrefix(low, "-") {
		low = low[:eq]
	}
	switch low {
	case "-m", "-mirror", "--mirror", "-tg", "--tg", "-uz", "-unzip", "--unzip",
		"-p", "-pass", "--pass", "--password", "-to", "--to", "-e", "--engine", "--opt":
		return true
	}
	_, ok := ariaFlags[low]
	return ok
}

func isDownloadGetRequest(m *Message) bool {
	if m == nil {
		return false
	}
	for _, t := range tokens(m) {
		if isURLToken(t) || isDownloadFlagToken(t) {
			return true
		}
	}
	if m.ReplyToMessage != nil {
		if mediaOf(m.ReplyToMessage) != nil {
			return true
		}
		if len(urlsFromText(textOf(m.ReplyToMessage))) > 0 {
			return true
		}
	}
	return false
}

func (a *App) cmdSmartGet(ctx context.Context, u *Update) {
	if isDownloadGetRequest(u.Message) {
		a.cmdDownload(dlPreset{})(ctx, u)
		return
	}
	a.cmdGet(ctx, u)
}

func (a *App) cmdDownload(preset dlPreset) HandlerFunc {
	return func(ctx context.Context, u *Update) {
		m := u.Message
		toks := tokens(m)
		f := parseFlags(toks)

		if len(preset.hosts) > 0 && f.ToHosts != "" {
			a.reply(ctx, m, "-to cannot be used with host-specific commands")
			return
		}

		engine := preset.engine
		if f.Engine != "" {
			eng := strings.ToLower(strings.TrimSpace(f.Engine))
			if !validEngines[eng] {
				a.reply(ctx, m, "Invalid engine. Choose one of: <code>direct</code>, <code>aria2</code>, <code>gallery-dl</code>, <code>cyberdrop-dl</code>, <code>umd</code>.")
				return
			}
			engine = eng
		}

		urls := a.collectURLs(ctx, m, f.URLs)
		if len(urls) == 0 && preset.allowBareGofile {
			for _, t := range toks {
				if !strings.HasPrefix(t, "-") && dl.IsGofileURL(a.cfg, t) {
					urls = append(urls, t)
				}
			}
		}

		repliedTorrent := false
		if len(urls) == 0 && m.ReplyToMessage != nil && isTorrentOrMetalinkDoc(m.ReplyToMessage.Document) {
			t, err := a.torrentFileTarget(ctx, mediaOf(m.ReplyToMessage))
			if err != nil {
				a.reply(ctx, m, "Could not fetch the torrent/metalink file: "+code(err.Error()))
				return
			}
			urls = []string{t}
			repliedTorrent = true
		}

		gofileOverride := false
		if preset.gofileSmart {
			for _, x := range urls {
				if dl.IsGofileURL(a.cfg, x) {
					gofileOverride = true
					break
				}
			}
			if !gofileOverride {
				for _, t := range toks {
					if !strings.HasPrefix(t, "-") && dl.IsGofileURL(a.cfg, t) {
						gofileOverride = true
						urls = append(urls, t)
						break
					}
				}
			}
		}

		var ariaOpts map[string]any
		extraArgs := f.Extra
		if engine == "aria2" || repliedTorrent || hasAriaTarget(urls) {
			var rest []string
			ariaOpts, rest = parseAriaFlags(toks, a.cfg.GlobalSpeedLimit)
			if len(urls) == 0 {
				for _, t := range rest {
					if isURLToken(t) {
						urls = append(urls, t)
					}
				}
			}
			extraArgs = nil
		}

		var mirrorHosts []string
		if f.ToHosts != "" {
			parsed, err := upload.ParseHosts(f.ToHosts)
			if err != nil {
				a.reply(ctx, m, err.Error())
				return
			}
			for _, h := range parsed {
				mirrorHosts = append(mirrorHosts, string(h))
			}
		} else if len(preset.hosts) > 0 && !gofileOverride {
			for _, h := range preset.hosts {
				mirrorHosts = append(mirrorHosts, string(h))
			}
		}

		isMirror := f.Mirror || (preset.mirror && !gofileOverride) || f.ToHosts != ""
		unzip := f.Unzip || preset.unzip
		uploadTG := f.TG || !isMirror

		args := dl.Args{
			Engine:      engine,
			Password:    f.Password,
			ExtraArgs:   extraArgs,
			IsMirror:    isMirror,
			UploadTG:    uploadTG,
			Unzip:       unzip,
			AriaOptions: ariaOpts,
			MirrorHosts: mirrorHosts,
		}

		if len(urls) > 0 {
			a.enqueue(ctx, m, jobTarget(urls), args)
			return
		}

		if _, file := mediaSource(m); file != nil {
			if unzip {
				args.TGFile = file
				a.enqueue(ctx, m, "unzip:"+file.Name, args)
				return
			}
			if isMirror {
				args.TGFile = file
				a.enqueue(ctx, m, "mirror_tg:"+file.Name, args)
				return
			}
		}

		cmdName := commandOf(textOf(m))
		switch {
		case preset.unzip:
			a.reply(ctx, m, "Usage: reply to an archive with <code>/unzip [-p password]</code>, or <code>/unzip &lt;url&gt;</code>.")
		case preset.mirror && len(preset.hosts) == 0:
			a.reply(ctx, m, "Usage: <code>/m [-to hosts] [-tg] [-uz] &lt;url…&gt;</code> (or reply to a media file or URL list).")
		case preset.mirror && len(preset.hosts) > 0:
			a.reply(ctx, m, fmt.Sprintf("Usage: <code>/%s [-tg] [-uz] &lt;url…&gt;</code> (or reply to a media file or URL list).", preset.hosts[0]))
		default:
			a.reply(ctx, m, fmt.Sprintf("Usage: <code>/%s [-e engine] [-m] [-to hosts] [-tg] [-uz] [-p pass] &lt;url…&gt;</code> (or reply to links, a <code>.txt</code> list, or a <code>.torrent</code>).", esc(cmdName)))
		}
	}
}

func (a *App) cmdDrive(ctx context.Context, u *Update) {
	m := u.Message
	uid := userID(m)

	if m.ReplyToMessage != nil && m.ReplyToMessage.Document != nil && strings.HasSuffix(strings.ToLower(m.ReplyToMessage.Document.FileName), ".json") {
		if uid <= 0 {
			a.reply(ctx, m, "Could not determine your user ID. Credential upload must be performed by an identified user.")
			return
		}
		userAuthDir := filepath.Join(a.cfg.AuthDir, strconv.FormatInt(uid, 10))
		tmpDir, err := os.MkdirTemp(a.cfg.DownloadsDir(), "tmp_gd_cred_")
		if err != nil {
			a.reply(ctx, m, "Storage error: "+code(err.Error()))
			return
		}
		defer os.RemoveAll(tmpDir)

		f := mediaOf(m.ReplyToMessage)
		p, err := a.tg.Download(ctx, tg.FileRef{FileID: f.FileID, Name: f.Name, Size: f.Size}, tmpDir, nil)
		if err != nil {
			a.reply(ctx, m, "Download failed: "+code(err.Error()))
			return
		}
		st, err := os.Stat(p)
		if err != nil {
			a.reply(ctx, m, "Read failed: "+code(err.Error()))
			return
		}
		if st.Size() > 2<<20 {
			a.reply(ctx, m, "File too large: credentials file must be under 2 MiB.")
			return
		}
		file, err := os.Open(p)
		if err != nil {
			a.reply(ctx, m, "Read failed: "+code(err.Error()))
			return
		}
		data, err := io.ReadAll(io.LimitReader(file, (2<<20)+1))
		_ = file.Close()
		if err != nil {
			a.reply(ctx, m, "Read failed: "+code(err.Error()))
			return
		}
		if len(data) > 2<<20 {
			a.reply(ctx, m, "File too large: credentials file must be under 2 MiB.")
			return
		}
		var parsed map[string]any
		if err := json.Unmarshal(data, &parsed); err != nil {
			a.reply(ctx, m, "Invalid JSON file: "+code(err.Error()))
			return
		}

		if err := os.MkdirAll(userAuthDir, 0o700); err != nil {
			a.reply(ctx, m, "Failed to create auth directory: "+code(err.Error()))
			return
		}

		if parsed["type"] == "service_account" {
			saDir := filepath.Join(userAuthDir, "accounts")
			_ = os.MkdirAll(saDir, 0o700)
			safeName := filepath.Base(f.Name)
			if safeName == "" || safeName == "." {
				safeName = "service_account.json"
			}
			dest := filepath.Join(saDir, safeName)
			if err := os.WriteFile(dest, data, 0o600); err != nil {
				a.reply(ctx, m, "Failed to save service account: "+code(err.Error()))
				return
			}
			a.reply(ctx, m, fmt.Sprintf("✓ Service Account JSON saved for user <code>%d</code> to <code>%s</code>.\nYou can now use <code>/dl &lt;link&gt;</code> or <code>/gd2tg &lt;link&gt;</code> to download Google Drive links!", uid, esc(safeName)))
			return
		} else if _, hasToken := parsed["token"]; hasToken || parsed["refresh_token"] != nil {
			dest := filepath.Join(userAuthDir, "token.json")
			if err := os.WriteFile(dest, data, 0o600); err != nil {
				a.reply(ctx, m, "Failed to save OAuth token: "+code(err.Error()))
				return
			}
			a.reply(ctx, m, fmt.Sprintf("✓ OAuth token saved for user <code>%d</code> (<code>token.json</code>).\nYou can now use <code>/dl &lt;link&gt;</code> or <code>/gd2tg &lt;link&gt;</code> to download Google Drive links!", uid))
			return
		} else if _, hasInst := parsed["installed"]; hasInst || parsed["web"] != nil || parsed["client_id"] != nil {
			dest := filepath.Join(userAuthDir, "credentials.json")
			if err := os.WriteFile(dest, data, 0o600); err != nil {
				a.reply(ctx, m, "Failed to save OAuth credentials: "+code(err.Error()))
				return
			}
			a.reply(ctx, m, fmt.Sprintf("✓ OAuth client credentials saved for user <code>%d</code> (<code>credentials.json</code>).", uid))
			return
		} else {
			a.reply(ctx, m, "Unrecognized JSON structure. Expected a Google Cloud Service Account JSON key or OAuth token (<code>token.json</code> / <code>credentials.json</code>).")
			return
		}
	}

	a.cmdDownload(dlPreset{})(ctx, u)
}

func (a *App) torrentFileTarget(ctx context.Context, f *dl.TGFile) (string, error) {
	dir := filepath.Join(a.cfg.DataDir, "torrents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p, err := a.tg.Download(ctx, tg.FileRef{FileID: f.FileID, Name: f.Name, Size: f.Size}, dir, nil)
	if err != nil {
		return "", err
	}
	low := strings.ToLower(f.Name)
	if strings.HasSuffix(low, ".metalink") || strings.HasSuffix(low, ".meta4") {
		return "metalink:" + p, nil
	}
	return "torrent:" + p, nil
}

var ariaFlags = map[string]string{
	"-c": "max-connection-per-server", "--connections": "max-connection-per-server",
	"-s": "split", "--split": "split", "--min-split-size": "min-split-size",
	"--max-tries": "max-tries", "--retry-wait": "retry-wait", "--header": "header",
	"--ua": "user-agent", "--referer": "referer", "--proxy": "all-proxy",
	"--checksum": "checksum", "--out": "out", "--speed": "max-download-limit",
	"--select": "select-file", "--select-file": "select-file",
	"--cookie":  "load-cookies-header",
	"--timeout": "timeout", "--connect-timeout": "connect-timeout",
	"--lowest-speed-limit": "lowest-speed-limit",
	"--bt-stop-timeout":    "bt-stop-timeout",
	"--http-user":          "http-user", "--http-passwd": "http-passwd",
	"--ftp-user": "ftp-user", "--ftp-passwd": "ftp-passwd",
	"--all-proxy": "all-proxy", "--all-proxy-user": "all-proxy-user", "--all-proxy-passwd": "all-proxy-passwd",
	"--stream-piece-selector": "stream-piece-selector",
	"--bt-prioritize-piece":   "bt-prioritize-piece",
	"--check-certificate":     "check-certificate",
}

func isAriaOptBlocked(key string) bool {
	low := strings.ToLower(strings.TrimSpace(key))
	if low == "" {
		return true
	}
	blockedExact := map[string]bool{
		"dir": true, "input-file": true, "save-session": true,
		"save-session-interval": true, "log": true, "log-level": true,
		"console-log-level": true, "daemon": true, "enable-rpc": true,
		"rpc-listen-all": true, "rpc-listen-port": true, "rpc-secret": true,
		"certificate": true, "private-key": true, "ca-certificate": true,
		"load-cookies": true, "save-cookies": true, "torrent-file": true,
		"metalink-file": true, "dht-file-path": true, "dht-file-path6": true,
	}
	if blockedExact[low] {
		return true
	}
	if strings.HasPrefix(low, "on-download-") || strings.HasPrefix(low, "on-bt-") ||
		strings.HasPrefix(low, "rpc-") || strings.HasPrefix(low, "hook-") {
		return true
	}
	return false
}

func parseAriaFlags(toks []string, defaultLimit string) (map[string]any, []string) {
	opts := map[string]any{}
	set := func(k, v string) {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if isAriaOptBlocked(k) {
			return
		}
		if k == "load-cookies-header" {
			k = "header"
			v = "Cookie: " + v
		} else if k == "out" {
			v = filepath.Base(v)
			if v == "." || v == "/" || v == "" {
				return
			}
		}
		switch cur := opts[k].(type) {
		case nil:
			if k == "header" {
				opts[k] = []string{v}
			} else {
				opts[k] = v
			}
		case []string:
			opts[k] = append(cur, v)
		case string:
			opts[k] = []string{cur, v}
		}
	}
	var rest []string
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		low := strings.ToLower(t)
		if eq := strings.Index(t, "="); eq > 0 && strings.HasPrefix(t, "-") {
			flag := strings.ToLower(t[:eq])
			if k, ok := ariaFlags[flag]; ok {
				set(k, t[eq+1:])
				continue
			}
			if flag == "--opt" {
				if kv := strings.SplitN(t[eq+1:], "=", 2); len(kv) == 2 {
					set(kv[0], kv[1])
				}
				continue
			}
		}
		if k, ok := ariaFlags[low]; ok {
			if i+1 < len(toks) && !strings.HasPrefix(toks[i+1], "-") {
				i++
				set(k, toks[i])
			}
			continue
		}
		if low == "--opt" {
			if i+1 < len(toks) {
				i++
				if kv := strings.SplitN(toks[i], "=", 2); len(kv) == 2 {
					set(kv[0], kv[1])
				}
			}
			continue
		}
		rest = append(rest, t)
	}
	if _, ok := opts["max-download-limit"]; !ok && pacing.ParseSpeedLimit(defaultLimit) > 0 {
		opts["max-download-limit"] = defaultLimit
	}
	return opts, rest
}
