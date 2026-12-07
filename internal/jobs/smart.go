package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/dl"
	"github.com/burhanverse/tgdl/internal/fsutil"
	"github.com/burhanverse/tgdl/internal/gdrive"
	"github.com/burhanverse/tgdl/internal/mega"
	"github.com/burhanverse/tgdl/internal/status"
)

type URLClass string

const (
	ClassDrive   URLClass = "drive"
	ClassMega    URLClass = "mega"
	ClassGofile  URLClass = "gofile"
	ClassTorrent URLClass = "torrent"
	ClassDirect  URLClass = "direct"
	ClassWeb     URLClass = "web"
)

func ClassifyURL(cfg *config.Config, raw string) URLClass {
	u := strings.TrimSpace(raw)
	if u == "" {
		return ClassWeb
	}
	if gdrive.IsDriveURL(u) {
		return ClassDrive
	}
	if mega.IsMegaURL(u) {
		return ClassMega
	}
	if dl.IsGofileURL(cfg, u) {
		return ClassGofile
	}
	if isAriaTarget(u) {
		return ClassTorrent
	}
	low := strings.ToLower(u)
	if strings.HasPrefix(low, "cdl:") || strings.HasPrefix(low, "cyberdrop-dl:") {
		return ClassWeb
	}
	if dl.IsDirectURL(u) {
		return ClassDirect
	}
	return ClassWeb
}

func isBatchableClass(c URLClass) bool {
	switch c {
	case ClassDrive, ClassMega, ClassGofile, ClassDirect:
		return true
	default:
		return false
	}
}

type urlGroup struct {
	class URLClass
	urls  []string
}

func groupURLs(cfg *config.Config, urls []string) []urlGroup {
	var groups []urlGroup
	for _, u := range urls {
		c := ClassifyURL(cfg, u)
		if isBatchableClass(c) && len(groups) > 0 && groups[len(groups)-1].class == c {
			groups[len(groups)-1].urls = append(groups[len(groups)-1].urls, u)
			continue
		}
		groups = append(groups, urlGroup{class: c, urls: []string{u}})
	}
	return groups
}

func parseJSONList(raw string) ([]string, bool) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "[") {
		return nil, false
	}
	var list []string
	if json.Unmarshal([]byte(raw), &list) != nil || len(list) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, u := range list {
		if t := strings.TrimSpace(u); t != "" {
			out = append(out, t)
		}
	}
	return out, len(out) > 0
}

func encodeGroupTarget(urls []string) string {
	if len(urls) == 1 {
		return urls[0]
	}
	b, _ := json.Marshal(urls)
	return string(b)
}

type smartSource struct {
	d     *Deps
	inner []Source
}

func newSmartSource(d *Deps, inner []Source) *smartSource {
	return &smartSource{d: d, inner: inner}
}

func (smartSource) Name() string        { return "smart" }
func (smartSource) DiskMonitored() bool { return false }

func (s *smartSource) Match(r *Request) bool {
	if r == nil || r.Job == nil || r.Args.Engine != "" {
		return false
	}
	urls, ok := parseJSONList(r.Job.URL)
	if !ok || len(urls) < 2 {
		return false
	}
	var cfg *config.Config
	if s.d != nil {
		cfg = s.d.Cfg
	}
	first := ClassifyURL(cfg, urls[0])
	for _, u := range urls[1:] {
		if ClassifyURL(cfg, u) != first {
			return true
		}
	}
	return false
}

func (s *smartSource) Fetch(ctx context.Context, r *Request) dl.Result {
	urls, ok := parseJSONList(r.Job.URL)
	if !ok {
		return fail("no URLs to download")
	}
	var cfg *config.Config
	if s.d != nil {
		cfg = s.d.Cfg
	}
	groups := groupURLs(cfg, urls)
	succeeded := 0
	var lastErr string

	for i, g := range groups {
		if ctx.Err() != nil {
			return fail("cancelled")
		}
		if r.Gate != nil {
			if err := r.Gate.Wait(ctx); err != nil {
				return fail("cancelled")
			}
			if err := r.Gate.CheckHardFloor(); err != nil {
				if r.St != nil {
					r.St.setFatal(err.Error())
				}
				return fail("%s", err.Error())
			}
		} else if cfg != nil && cfg.MinFreeDiskBytes > 0 {
			if free, err := fsutil.FreeDiskSpace(cfg.DownloadsDir()); err == nil && int64(free) < cfg.MinFreeDiskBytes {
				errMsg := fmt.Sprintf("free disk space below minimum limit (%s < %s)",
					status.Size(float64(free)), status.Size(float64(cfg.MinFreeDiskBytes)))
				if r.St != nil {
					r.St.setFatal(errMsg)
				}
				return fail("%s", errMsg)
			}
		}

		subDest := filepath.Join(r.Dest, fmt.Sprintf("g%02d", i+1))
		if err := os.MkdirAll(subDest, 0o755); err != nil {
			if r.St != nil {
				r.St.addSkip(g.urls[0], err.Error())
			}
			lastErr = err.Error()
			continue
		}

		target := encodeGroupTarget(g.urls)
		jobCopy := *r.Job
		jobCopy.URL = target
		subReq := &Request{
			Job:     &jobCopy,
			Args:    r.Args,
			URL:     dl.FirstURL(target),
			Dest:    subDest,
			St:      r.St,
			Gate:    r.Gate,
			WaitAll: r.WaitAll,
		}
		subSrc := pickSource(s.inner, subReq)

		if r.St != nil {
			r.St.setDiskMonitored(diskMonitored(subSrc))
		}
		res := subSrc.Fetch(ctx, subReq)
		if r.St != nil {
			r.St.setDiskMonitored(false)
		}

		if ctx.Err() != nil {
			return fail("cancelled")
		}
		if !res.OK {
			reason := res.ErrorTail
			if reason == "" {
				reason = "download failed"
			}
			lastErr = reason
			label := g.urls[0]
			if len(g.urls) > 1 {
				label = fmt.Sprintf("%s (+%d more)", g.urls[0], len(g.urls)-1)
			}
			if r.St != nil {
				r.St.addSkip(label, reason)
			}
			continue
		}
		succeeded++
	}

	if succeeded == 0 {
		if lastErr != "" {
			return fail("%s", lastErr)
		}
		return fail("all downloads failed")
	}
	return dl.Result{OK: true, Files: listAll(r.Dest)}
}
