package dl

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/diskgov"
	"github.com/burhanverse/tgdl/internal/fsutil"
	"github.com/burhanverse/tgdl/internal/netguard"
	"github.com/burhanverse/tgdl/internal/pacing"
)

const (
	chunkSize = 1 << 20
	userAgent = "Mozilla/5.0 (X11; Linux x86_64)"
)

var ErrDirect = errors.New("direct download failed")

var directExts = map[string]bool{}

func init() {
	for _, e := range strings.Fields(`.mp4 .mkv .avi .mov .webm .flv .wmv .3gp .m4v .ts .f4v .vob .m3u8
		.mp3 .flac .m4a .aac .opus .ogg .wav .wma .alac .aiff
		.zip .rar .7z .tar .gz .bz2 .xz .iso .tgz .tbz2 .zst .cab .dmg
		.apk .exe .bin .msi .deb .rpm .appimage .app .ipa
		.pdf .epub .mobi .djvu .doc .docx .xls .xlsx .ppt .pptx`) {
		directExts[e] = true
	}
}

func cleanURL(u string) string {
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		return u[:i]
	}
	return u
}

func urlExt(u string) string {
	p, err := url.Parse(cleanURL(u))
	if err != nil {
		return ""
	}
	return strings.ToLower(path.Ext(p.Path))
}

func IsDirectURL(raw string) bool {
	if raw == "" {
		return false
	}
	if strings.HasPrefix(raw, "direct:") {
		return true
	}
	var urls []string
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		var list []string
		if json.Unmarshal([]byte(raw), &list) == nil {
			for _, u := range list {
				if u = strings.TrimSpace(u); u != "" {
					urls = append(urls, u)
				}
			}
		}
	}
	if len(urls) == 0 {
		for _, f := range strings.Fields(raw) {
			if strings.HasPrefix(f, "http://") || strings.HasPrefix(f, "https://") {
				urls = append(urls, f)
			}
		}
	}
	for _, u := range urls {
		if directExts[urlExt(u)] {
			return true
		}
	}
	return false
}

type Direct struct {
	cfg       *config.Config
	client    *http.Client
	Headers   map[string]string
	Progress  ProgressFunc
	FileNames map[string]fsutil.FileName
	Gate      diskgov.Gate
	OnSkip    func(name, reason string)
	Preflight bool

	processed int64
	total     int64
	failed    int
	files     []string
}

type skipItemError struct {
	name string
	err  error
}

func (e *skipItemError) Error() string { return e.err.Error() }
func (e *skipItemError) Unwrap() error { return e.err }

func NewDirect(cfg *config.Config, progress ProgressFunc) *Direct {
	return &Direct{
		cfg:      cfg,
		Progress: progress,
		client: netguard.NewClient(netguard.Options{
			AllowPrivate:  cfg.AllowPrivateURLs,
			ForceIPv6:     cfg.ForceIPv6,
			SourceAddress: cfg.SourceAddress,
		}),
		FileNames: make(map[string]fsutil.FileName),
	}
}

func (d *Direct) Client() *http.Client { return d.client }

func (d *Direct) report(file, u string) {
	if d.Progress != nil {
		d.Progress(Progress{Current: d.processed, Total: d.total, File: file, URL: u})
	}
}

type item struct{ URL, Filename, Subpath string }

func (d *Direct) Download(ctx context.Context, destDir, contents string) ([]string, error) {
	items := parseItems(contents)
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: no direct URLs provided", ErrDirect)
	}
	return d.DownloadItems(ctx, destDir, items)
}

func stripPrefixes(u string) string {
	u = strings.TrimSpace(u)
	u = strings.TrimPrefix(u, "direct:")
	return strings.TrimPrefix(u, "mirror:")
}

func parseItems(contents string) []item {
	contents = strings.TrimSpace(contents)
	var items []item
	if strings.HasPrefix(contents, "[") {
		var objList []struct {
			URL      string `json:"url"`
			Filename string `json:"filename"`
			Path     string `json:"path"`
		}
		if json.Unmarshal([]byte(contents), &objList) == nil && len(objList) > 0 {
			for _, it := range objList {
				u := stripPrefixes(it.URL)
				if u != "" {
					items = append(items, item{
						URL:      u,
						Filename: it.Filename,
						Subpath:  it.Path,
					})
				}
			}
			if len(items) > 0 {
				return items
			}
		}
		var list []string
		if json.Unmarshal([]byte(contents), &list) == nil {
			for _, u := range list {
				if u = strings.TrimSpace(u); u != "" {
					items = append(items, item{URL: stripPrefixes(u)})
				}
			}
			if len(items) > 0 {
				return items
			}
		}
	}
	var fields []string
	for _, f := range strings.Fields(contents) {
		for _, p := range []string{"http://", "https://", "direct:", "mirror:"} {
			if strings.HasPrefix(f, p) {
				fields = append(fields, f)
				break
			}
		}
	}
	if len(fields) > 1 {
		for _, f := range fields {
			items = append(items, item{URL: stripPrefixes(f)})
		}
		return items
	}
	if contents != "" {
		items = append(items, item{URL: stripPrefixes(contents)})
	}
	return items
}

func (d *Direct) DownloadItems(ctx context.Context, destDir string, items []item) ([]string, error) {
	if destDir == "" {
		return nil, fmt.Errorf("%w: destination directory required", ErrDirect)
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, err
	}
	var baseLimit int64
	if d.cfg != nil {
		baseLimit = pacing.ParseSpeedLimit(d.cfg.GlobalSpeedLimit)
	}
	thr := pacing.NewThrottler(baseLimit)
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return d.files, err
		}
		if d.Gate != nil {
			if err := d.Gate.Wait(ctx); err != nil {
				return d.files, err
			}
			thr.SetRate(diskgov.EffectiveRate(baseLimit, d.Gate.ThrottleRate()))
		}
		d.report("", it.URL)
		p, err := d.fetchItem(ctx, destDir, it, thr, baseLimit)
		if err != nil {
			if ctx.Err() != nil {
				return d.files, ctx.Err()
			}
			var se *skipItemError
			if errors.As(err, &se) {
				if d.OnSkip != nil {
					d.OnSkip(se.name, se.err.Error())
				}
				d.failed++
				continue
			}
			if errors.Is(err, diskgov.ErrPreflightFailed) || errors.Is(err, diskgov.ErrDiskSpaceExhausted) {
				return d.files, err
			}
			d.failed++
			slog.Error("direct item failed", "url", it.URL, "err", err)
			continue
		}
		d.files = append(d.files, p)
	}
	if d.failed == len(items) {
		return nil, fmt.Errorf("%w: all %d downloads failed", ErrDirect, len(items))
	}
	fsutil.SortNatural(d.files)
	return d.files, nil
}

var cdFilenameRE = regexp.MustCompile(`(?i)filename\*?=(?:UTF-8'')?"?([^";]+)"?`)

func FilenameFromResponse(rawURL string, h http.Header) string {
	if h != nil {
		if cd := h.Get("Content-Disposition"); cd != "" {
			if _, params, err := mime.ParseMediaType(cd); err == nil && params["filename"] != "" {
				return fsutil.SanitizeFilename(params["filename"])
			}
			if m := cdFilenameRE.FindStringSubmatch(cd); m != nil {
				if fn, err := url.PathUnescape(m[1]); err == nil && strings.TrimSpace(fn) != "" {
					return fsutil.SanitizeFilename(fn)
				}
			}
		}
	}
	if p, err := url.Parse(rawURL); err == nil {
		if fn, err := url.PathUnescape(path.Base(p.Path)); err == nil {
			fn = strings.TrimSpace(fn)
			if fn != "" && fn != "/" && fn != "." {
				return fsutil.SanitizeFilename(fn)
			}
		}
	}
	return fmt.Sprintf("direct_file_%d.bin", time.Now().Unix())
}

func (d *Direct) newRequest(ctx context.Context, u string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	for k, v := range d.Headers {
		req.Header.Set(k, v)
	}
	return req, nil
}

func (d *Direct) fetchItem(ctx context.Context, destDir string, it item, thr *pacing.Throttler, baseLimit int64) (string, error) {
	if !d.cfg.AllowPrivateURLs {
		if err := netguard.CheckURL(ctx, it.URL); err != nil {
			return "", err
		}
	}
	saveDir := destDir
	if it.Subpath != "" {
		sd, err := fsutil.SafeJoin(destDir, it.Subpath)
		if err != nil {
			return "", err
		}
		saveDir = sd
	}
	if err := os.MkdirAll(saveDir, 0o755); err != nil {
		return "", err
	}

	if urlExt(it.URL) == ".m3u8" {
		name := it.Filename
		if name == "" {
			name = FilenameFromResponse(it.URL, nil)
		}
		name = strings.TrimSuffix(name, filepath.Ext(name)) + ".mp4"
		fn := fsutil.NewFileName(name)
		out, err := d.downloadHLS(ctx, it.URL, filepath.Join(saveDir, fn.Disk))
		if err == nil {
			if d.FileNames == nil {
				d.FileNames = make(map[string]fsutil.FileName)
			}
			d.FileNames[out] = fn
		}
		return out, err
	}

	req, err := d.newRequest(ctx, it.URL)
	if err != nil {
		return "", err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d - %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}

	rawName := it.Filename
	if rawName == "" {
		rawName = FilenameFromResponse(resp.Request.URL.String(), resp.Header)
	}
	fn := fsutil.NewFileName(rawName)
	ext := strings.ToLower(filepath.Ext(fn.Display))
	textExt := map[string]bool{".html": true, ".htm": true, ".txt": true, ".json": true, ".xml": true, ".xhtml": true}
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	if (ct == "text/html" || ct == "text/plain") && !textExt[ext] {
		return "", fmt.Errorf("expected a file but got an HTML/text response (Content-Type: %s): the URL may be restricted, expired, or need authentication", ct)
	}

	br := bufio.NewReaderSize(resp.Body, chunkSize)
	peek, _ := br.Peek(512)
	if len(peek) > 0 && !textExt[ext] {
		head := strings.ToLower(strings.TrimLeft(string(peek), " \t\r\n\ufeff"))
		if strings.HasPrefix(head, "<!doctype html") || strings.HasPrefix(head, "<html") || strings.HasPrefix(head, "<?xml") {
			return "", errors.New("expected a file but got an HTML/text response: the URL may be restricted, expired, or need authentication")
		}
	}

	if resp.ContentLength > 0 {
		if d.Gate != nil {
			if d.Preflight {
				if err := d.Gate.CheckPreflight(resp.ContentLength, false); err != nil {
					return "", err
				}
			} else if err := d.Gate.CheckIncoming(resp.ContentLength); err != nil {
				return "", &skipItemError{name: fn.Display, err: err}
			}
		}
		d.total += resp.ContentLength
	}
	out := filepath.Join(saveDir, fn.Disk)
	partBase := fn.Disk
	if len([]byte(partBase))+5 > 255 {
		ext := filepath.Ext(partBase)
		stem := strings.TrimSuffix(partBase, ext)
		partBase = fsutil.TruncateUTF8(stem, 250-len([]byte(ext))) + ext
	}
	part := filepath.Join(saveDir, partBase+".part")
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", err
	}
	cleanup := func() { _ = f.Close(); _ = os.Remove(part) }

	buf := make([]byte, chunkSize)
	for {
		if d.Gate != nil {
			if err := d.Gate.Wait(ctx); err != nil {
				cleanup()
				return "", err
			}
			thr.SetRate(diskgov.EffectiveRate(baseLimit, d.Gate.ThrottleRate()))
		}
		n, rerr := br.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				cleanup()
				return "", werr
			}
			if d.Gate != nil {
				d.Gate.RecordDownloaded(int64(n))
			}
			if terr := thr.Consume(ctx, n); terr != nil {
				cleanup()
				return "", terr
			}
			d.processed += int64(n)
			d.report(fn.Display, it.URL)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			cleanup()
			return "", rerr
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(part)
		return "", err
	}
	if err := os.Rename(part, out); err != nil {
		_ = os.Remove(part)
		return "", err
	}
	if d.FileNames == nil {
		d.FileNames = make(map[string]fsutil.FileName)
	}
	d.FileNames[out] = fn
	return out, nil
}
