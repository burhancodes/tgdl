package dl

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/diskgov"
	"github.com/burhanverse/tgdl/internal/fsutil"
)

var (
	gofileHosts    = []string{"gofile.io", "www.gofile.io", "gofile.co", "www.gofile.co"}
	gofileIgnore   = []string{"/api/", "/public/", "/static/", "/cdn/", "/download"}
	gofileIDRE     = regexp.MustCompile(`^[A-Za-z0-9_-]{4,40}$`)
	gofilePrefixes = []string{"gofile:", "gf:", "gf2tg:", "gfdl:"}
	gofileShare    = []*regexp.Regexp{
		regexp.MustCompile(`(?i)/d/([A-Za-z0-9_-]{4,40})(/.*)?$`),
		regexp.MustCompile(`(?i)/f/([A-Za-z0-9_-]{4,40})(/.*)?$`),
		regexp.MustCompile(`(?i)/file/d/([A-Za-z0-9_-]{4,40})(/.*)?$`),
		regexp.MustCompile(`(?i)[?&]file=([A-Za-z0-9_-]{4,40})`),
		regexp.MustCompile(`(?i)/([A-Za-z0-9_-]{4,40})(?:/.*)?$`),
	}
	bypassPathRE = regexp.MustCompile(`^/([A-Za-z0-9_-]{4,40})(/.*)?$`)
	fileQueryRE  = regexp.MustCompile(`(?i)[?&]file=`)
)

func StripGofilePrefix(s string) string {
	s = strings.TrimSpace(s)
	for _, p := range gofilePrefixes {
		s = strings.TrimPrefix(s, p)
	}
	return s
}

func hostAllowed(host string) bool {
	if host == "" {
		return true
	}
	for _, h := range gofileHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return strings.Contains(host, ".gofile.")
}

func isBypassHost(host, bypass string) bool {
	if bypass == "" {
		return false
	}
	bypass = strings.ToLower(bypass)
	return host == bypass || strings.HasSuffix(host, "."+bypass)
}

func IsGofileURL(cfg *config.Config, raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	for _, p := range gofilePrefixes {
		if strings.HasPrefix(raw, p) {
			return true
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return gofileIDRE.MatchString(raw)
	}
	bypass := ""
	if cfg != nil {
		bypass = cfg.GofileBypassHost
	}
	return isBypassHost(host, bypass) || (host != "" && hostAllowed(host))
}

func ExtractGofileInfo(cfg *config.Config, raw string) (string, string, bool) {
	clean := StripGofilePrefix(raw)
	if clean == "" {
		return "", "", false
	}
	if gofileIDRE.MatchString(clean) {
		return clean, "", true
	}
	u, err := url.Parse(clean)
	if err != nil {
		return "", "", false
	}
	host := strings.ToLower(u.Hostname())
	path := u.Path
	if path == "" {
		path = "/"
	}
	lower := strings.ToLower(path)
	if (lower == "/" || lower == "/index.html") && !fileQueryRE.MatchString(clean) {
		return "", "", false
	}
	if strings.Contains(strings.ToLower(u.RawQuery), "noredirect") {
		return "", "", false
	}
	for _, p := range gofileIgnore {
		if strings.HasPrefix(lower, p) {
			return "", "", false
		}
	}
	trim := func(t string) string {
		if t == "/" {
			return ""
		}
		return t
	}
	bypass := ""
	if cfg != nil {
		bypass = cfg.GofileBypassHost
	}
	if isBypassHost(host, bypass) {
		if m := bypassPathRE.FindStringSubmatch(path); m != nil {
			return m[1], trim(m[2]), true
		}
	}
	if !hostAllowed(host) {
		return "", "", false
	}
	for _, re := range gofileShare {
		m := re.FindStringSubmatch(path)
		if m == nil {
			m = re.FindStringSubmatch(clean)
		}
		if m != nil && gofileIDRE.MatchString(m[1]) {
			t := ""
			if len(m) > 2 {
				t = trim(m[2])
			}
			return m[1], t, true
		}
	}
	return "", "", false
}

func GofileBypassURL(cfg *config.Config, raw string) string {
	cid, trailing, ok := ExtractGofileInfo(cfg, raw)
	if !ok {
		return raw
	}
	if trailing != "" && !strings.HasPrefix(trailing, "/") {
		trailing = "/" + trailing
	}
	clean := StripGofilePrefix(raw)
	scheme := "https"
	host := cfg.GofileBypassHost
	if strings.HasPrefix(host, "http://") {
		scheme = "http"
		host = strings.TrimPrefix(host, "http://")
	} else if strings.HasPrefix(host, "https://") {
		scheme = "https"
		host = strings.TrimPrefix(host, "https://")
	}
	out := url.URL{Scheme: scheme, Host: host, Path: "/" + cid + trailing}
	if u, err := url.Parse(clean); err == nil {
		q := u.Query()
		q.Del("noredirect")
		out.RawQuery = q.Encode()
		out.Fragment = u.Fragment
	}
	return out.String()
}

type rawGofileItem struct {
	URL      string `json:"url"`
	Filename string `json:"filename"`
	Path     string `json:"path"`
}

func parseGofileItems(cfg *config.Config, contents string) []item {
	contents = strings.TrimSpace(contents)
	var items []item
	if strings.HasPrefix(contents, "[") {
		var objList []rawGofileItem
		if json.Unmarshal([]byte(contents), &objList) == nil && len(objList) > 0 {
			for _, it := range objList {
				u := strings.TrimSpace(it.URL)
				if u != "" {
					items = append(items, item{
						URL:      GofileBypassURL(cfg, u),
						Filename: it.Filename,
						Subpath:  it.Path,
					})
				}
			}
			if len(items) > 0 {
				return items
			}
		}
		var strList []string
		if json.Unmarshal([]byte(contents), &strList) == nil && len(strList) > 0 {
			for _, u := range strList {
				u = strings.TrimSpace(u)
				if u != "" {
					items = append(items, item{URL: GofileBypassURL(cfg, u)})
				}
			}
			if len(items) > 0 {
				return items
			}
		}
	}
	for _, f := range strings.Fields(contents) {
		f = strings.TrimSpace(f)
		if f != "" {
			items = append(items, item{URL: GofileBypassURL(cfg, f)})
		}
	}
	return items
}

func DownloadGofile(ctx context.Context, cfg *config.Config, dest, contents string, progress ProgressFunc) ([]string, error) {
	return DownloadGofileWithGate(ctx, cfg, dest, contents, progress, nil, nil, false)
}

func DownloadGofileWithGate(ctx context.Context, cfg *config.Config, dest, contents string, progress ProgressFunc, gate diskgov.Gate, onSkip func(string, string), preflight bool) ([]string, error) {
	items := parseGofileItems(cfg, contents)
	if len(items) == 0 {
		return nil, errors.New("no valid GoFile URLs provided for download")
	}
	d := NewDirect(cfg, progress)
	d.Gate = gate
	d.OnSkip = onSkip
	d.Preflight = preflight
	files, err := d.DownloadItems(ctx, dest, items)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(files, func(i, j int) bool { return fsutil.NaturalPathLess(files[i], files[j]) })
	return files, nil
}

var _ = filepath.Join
