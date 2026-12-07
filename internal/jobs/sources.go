package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/diskgov"
	"github.com/burhanverse/tgdl/internal/dl"
	"github.com/burhanverse/tgdl/internal/fsutil"
	"github.com/burhanverse/tgdl/internal/gdrive"
	"github.com/burhanverse/tgdl/internal/mega"
	"github.com/burhanverse/tgdl/internal/pacing"
	"github.com/burhanverse/tgdl/internal/rename"
	"github.com/burhanverse/tgdl/internal/store"
	"github.com/burhanverse/tgdl/internal/tg"
	"github.com/burhanverse/tgdl/internal/torrent"
	"github.com/burhanverse/tgdl/internal/upload"
)

type Deps struct {
	Cfg             *config.Config
	Store           *store.Store
	TG              tg.Client
	Keys            *upload.Keys
	Hosts           *upload.Hosts
	Runner          *dl.Runner
	Aria            *torrent.Aria2
	HeavySem        *ResizableSemaphore
	RegisterTempDir func(string) func()
}

type Request struct {
	Job     *store.Job
	Args    dl.Args
	URL     string
	Dest    string
	St      *State
	Gate    diskgov.Gate
	WaitAll bool
}

type Source interface {
	Name() string
	Match(r *Request) bool
	Fetch(ctx context.Context, r *Request) dl.Result
}

type DiskMonitored interface{ DiskMonitored() bool }

func stripURLQuery(u string) string {
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		return u[:i]
	}
	return u
}

func isTorrentURL(u string) bool {
	low := strings.ToLower(strings.TrimSpace(u))
	return strings.HasPrefix(low, "magnet:") || strings.HasPrefix(low, "torrent:") ||
		strings.HasSuffix(stripURLQuery(low), ".torrent") || strings.Contains(low, "magnet:?xt=")
}

func isMetalinkURL(u string) bool {
	low := strings.ToLower(strings.TrimSpace(u))
	clean := stripURLQuery(low)
	return strings.HasPrefix(low, "metalink:") || strings.HasSuffix(clean, ".metalink") || strings.HasSuffix(clean, ".meta4")
}

func isAriaTarget(u string) bool {
	low := strings.ToLower(strings.TrimSpace(u))
	return isTorrentURL(u) || isMetalinkURL(u) || strings.HasPrefix(low, "ftp://")
}

func hasTorrentOrMetalink(raw string) bool {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "[") {
		var list []string
		if json.Unmarshal([]byte(raw), &list) == nil && len(list) > 0 {
			for _, u := range list {
				if isTorrentURL(u) || isMetalinkURL(u) {
					return true
				}
			}
			return false
		}
	}
	u := dl.FirstURL(raw)
	return isTorrentURL(u) || isMetalinkURL(u)
}

func fail(format string, a ...any) dl.Result { return dl.Result{ErrorTail: fmt.Sprintf(format, a...)} }

func resultFromFiles(files []string, err error) dl.Result {
	if err != nil {
		return dl.Result{ErrorTail: err.Error()}
	}
	return dl.Result{OK: true, Files: files}
}

func listAll(dir string) []string {
	f, _ := fsutil.ListFiles(dir)
	fsutil.SortNatural(f)
	return f
}

func DefaultSources(d *Deps) []Source {
	inner := []Source{
		&unzipSource{d}, &renameSource{d}, &driveSource{d}, &megaSource{d}, &gofileSource{d},
		&ariaSource{d}, &mirrorTGSource{d}, &mirrorSource{d},
		&cyberdropSource{d}, &directSource{d}, &umdSource{d}, &galleryDLSource{d},
	}
	return append([]Source{newSmartSource(d, inner)}, inner...)
}

type renameSource struct{ d *Deps }

func (renameSource) Name() string { return "rename" }

func (renameSource) Match(r *Request) bool {
	return strings.HasPrefix(r.URL, "rename:")
}

type renamePlanEntry struct {
	FileID  string          `json:"file_id"`
	OldName string          `json:"old_name"`
	NewName fsutil.FileName `json:"new_name"`
}

func (s renameSource) Fetch(ctx context.Context, r *Request) dl.Result {
	files := r.Args.RenameFiles
	if len(files) == 0 && r.Args.TGFile != nil {
		files = []dl.TGFile{*r.Args.TGFile}
	}
	if len(files) == 0 {
		return fail("no files to rename")
	}

	planMap := make(map[string]fsutil.FileName)
	if stored, err := s.d.Store.GetRenamePlan(ctx, r.Job.ID); err == nil && stored != "" {
		var names []fsutil.FileName
		if json.Unmarshal([]byte(stored), &names) == nil && len(names) > 0 {
			for i, name := range names {
				if i < len(files) {
					planMap[files[i].FileID] = name
				}
			}
		} else {
			var strNames []string
			if json.Unmarshal([]byte(stored), &strNames) == nil && len(strNames) > 0 {
				for i, name := range strNames {
					if i < len(files) {
						planMap[files[i].FileID] = fsutil.NewFileName(name)
					}
				}
			}
		}
	}

	if len(planMap) == 0 {
		var names []fsutil.FileName
		if len(r.Args.RenameNames) > 0 {
			for _, n := range r.Args.RenameNames {
				names = append(names, fsutil.NewFileName(n))
			}
		} else if r.Args.RenameScheme != "" {
			for _, f := range files {
				finalName, _, _ := rename.Name(r.Args.RenameScheme, f.Name)
				if finalName.Display == "" {
					finalName = fsutil.NewFileName(f.Name)
				}
				names = append(names, finalName)
			}
		} else {
			for _, f := range files {
				names = append(names, fsutil.NewFileName(f.Name))
			}
		}

		for i, name := range names {
			if i < len(files) {
				planMap[files[i].FileID] = name
			}
		}
		if b, err := json.Marshal(names); err == nil {
			_ = s.d.Store.SaveRenamePlan(ctx, r.Job.ID, string(b))
		}
	}

	r.St.setRenameInfo(r.Args.RenameScheme, len(files))

	uploaded, _ := s.d.Store.UploadedFilenames(ctx, r.Job.ID)
	for i, f := range files {
		if ctx.Err() != nil {
			return fail("cancelled")
		}
		targetName := planMap[f.FileID]
		if targetName.Display == "" {
			targetName = fsutil.NewFileName(f.Name)
		}
		if _, ok := uploaded[targetName.Disk]; ok {
			r.St.setRenameProgress(f.Name, targetName.Display, i+1)
			continue
		}
		if _, ok := uploaded[targetName.Display]; ok {
			r.St.setRenameProgress(f.Name, targetName.Display, i+1)
			continue
		}
		if _, ok := uploaded[f.Name]; ok {
			r.St.setRenameProgress(f.Name, targetName.Display, i+1)
			continue
		}

		if r.Gate != nil {
			if err := r.Gate.CheckIncoming(f.Size); err != nil {
				r.St.addSkip(f.Name, err.Error())
				continue
			}
		} else if free, err := fsutil.FreeDiskSpace(s.d.Cfg.DownloadsDir()); err == nil {
			if int64(free) < f.Size+s.d.Cfg.MinFreeDiskBytes {
				r.St.addSkip(f.Name, "insufficient disk space")
				continue
			}
		}

		for {
			if ctx.Err() != nil {
				return fail("cancelled")
			}
			if r.Gate != nil {
				if err := r.Gate.Wait(ctx); err != nil {
					return fail("cancelled")
				}
			}
			existing := fsutil.ListUploadableWithInfo(r.Dest)
			var pendingCount int
			var totalExisting int64
			for _, fi := range existing {
				rel, _ := filepath.Rel(r.Dest, fi.Path)
				if r.St.isPending(rel) {
					pendingCount++
					totalExisting += fi.Size
				}
			}
			if r.Gate == nil && s.d.Cfg.HasMaxTotalDownloads && totalExisting+f.Size > s.d.Cfg.MaxTotalDownloadsB {
				if err := pacing.Sleep(ctx, 500*time.Millisecond); err != nil {
					return fail("cancelled")
				}
				continue
			}
			if pendingCount >= 1 {
				if err := pacing.Sleep(ctx, 500*time.Millisecond); err != nil {
					return fail("cancelled")
				}
				continue
			}
			break
		}

		r.St.setRenameProgress(f.Name, targetName.Display, i+1)
		dlPath, err := downloadTG(ctx, s.d, r.St, &f, r.Dest)
		if err != nil {
			slog.Warn("rename download failed", "file", f.Name, "err", err)
			r.St.addSkip(f.Name, err.Error())
			continue
		}
		destPath := filepath.Join(r.Dest, targetName.Disk)
		if dlPath != destPath {
			if err := os.Rename(dlPath, destPath); err != nil {
				slog.Warn("rename os.Rename failed", "from", dlPath, "to", destPath, "err", err)
			}
		}
		r.St.SetFileName(destPath, targetName)
		_ = s.d.Store.SaveFileName(ctx, r.Job.ID, targetName.Disk, targetName.Display)
	}

	return dl.Result{OK: true, Files: listAll(r.Dest)}
}

func downloadTG(ctx context.Context, d *Deps, st *State, f *dl.TGFile, dest string) (string, error) {
	if f == nil || f.FileID == "" {
		return "", fmt.Errorf("no Telegram file attached to the job")
	}
	st.SetEngine("Telegram")
	dlPath, err := d.TG.Download(ctx, tg.FileRef{FileID: f.FileID, Name: f.Name, Size: f.Size}, dest, func(cur, total int64) {
		st.Bytes(dl.Progress{Current: cur, Total: total, File: f.Name})
	})
	if err == nil {
		fn := fsutil.NewFileName(f.Name)
		st.SetFileName(dlPath, fn)
		_ = d.Store.SaveFileName(ctx, st.Job().ID, filepath.Base(dlPath), fn.Display)
	}
	return dlPath, err
}

type unzipSource struct{ d *Deps }

func (unzipSource) Name() string { return "unzip" }
func (unzipSource) Match(r *Request) bool {
	return strings.HasPrefix(r.URL, "unzip:") || r.Args.Unzip && r.Args.TGFile != nil
}
func (s unzipSource) Fetch(ctx context.Context, r *Request) dl.Result {
	if existing := listAll(r.Dest); len(existing) == 0 && r.Args.TGFile != nil {
		if r.Gate != nil && r.Args.TGFile.Size > 0 {
			if err := r.Gate.CheckPreflight(r.Args.TGFile.Size, false); err != nil {
				return fail("%v", err)
			}
		}
		if _, err := downloadTG(ctx, s.d, r.St, r.Args.TGFile, r.Dest); err != nil {
			slog.Error("unzip: telegram download failed", "job", r.Job.ID, "err", err)
			return fail("download replied Telegram media: %v", err)
		}
	}
	return dl.Result{OK: true, Files: listAll(r.Dest)}
}

type mirrorTGSource struct{ d *Deps }

func (mirrorTGSource) Name() string { return "mirror-telegram" }
func (mirrorTGSource) Match(r *Request) bool {
	return (strings.HasPrefix(r.URL, "mirror_tg:") || (r.Args.IsMirror && !r.Args.Unzip)) && r.Args.TGFile != nil
}
func (s mirrorTGSource) Fetch(ctx context.Context, r *Request) dl.Result {
	if r.Gate != nil && r.Args.TGFile != nil {
		if r.Args.TGFile.Size > 0 {
			if r.WaitAll {
				if err := r.Gate.CheckPreflight(r.Args.TGFile.Size, false); err != nil {
					return fail("%v", err)
				}
			} else if err := r.Gate.CheckIncoming(r.Args.TGFile.Size); err != nil {
				return fail("%v", err)
			}
		}
		if err := r.Gate.Wait(ctx); err != nil {
			return fail("cancelled")
		}
	}
	p, err := downloadTG(ctx, s.d, r.St, r.Args.TGFile, r.Dest)
	if err != nil {
		return fail("%v", err)
	}
	return dl.Result{OK: true, Files: []string{p}}
}

type driveSource struct{ d *Deps }

func (driveSource) Name() string { return "google-drive" }
func (driveSource) Match(r *Request) bool {
	return gdrive.IsDriveURL(r.URL)
}
func (s driveSource) Fetch(ctx context.Context, r *Request) dl.Result {
	r.St.SetEngine("Google Drive API")
	link := strings.TrimPrefix(strings.TrimPrefix(r.Job.URL, "gdrive:"), "gd2tg:")
	dr := gdrive.NewDownloader(s.d.Cfg, r.Args.UserIDInt(), r.St.SpeedBytes)
	dr.Gate = r.Gate
	dr.OnSkip = r.St.addSkip
	dr.Preflight = r.WaitAll
	if _, err := dr.DownloadLink(ctx, link, r.Dest); err != nil {
		return fail("%v", err)
	}
	return dl.Result{OK: true, Files: listAll(r.Dest)}
}

type megaSource struct{ d *Deps }

func (megaSource) Name() string          { return "mega" }
func (megaSource) Match(r *Request) bool { return mega.IsMegaURL(r.URL) }
func (s megaSource) Fetch(ctx context.Context, r *Request) dl.Result {
	r.St.SetEngine("Mega API")
	dr := mega.NewDownloader(s.d.Cfg, r.St.SpeedBytes)
	dr.Gate = r.Gate
	dr.OnSkip = r.St.addSkip
	dr.Preflight = r.WaitAll
	files, err := dr.DownloadLinks(ctx, r.Job.URL, r.Dest)
	return resultFromFiles(files, err)
}

type gofileSource struct{ d *Deps }

func (gofileSource) Name() string { return "gofile" }
func (s gofileSource) Match(r *Request) bool {
	return dl.IsGofileURL(s.d.Cfg, r.URL)
}
func (s gofileSource) Fetch(ctx context.Context, r *Request) dl.Result {
	r.St.SetEngine("GoFile Bypass")
	files, err := dl.DownloadGofileWithGate(ctx, s.d.Cfg, r.Dest, r.Job.URL, r.St.Bytes, r.Gate, r.St.addSkip, r.WaitAll)
	if err == nil {
		return dl.Result{OK: true, Files: files}
	}
	slog.Warn("gofile bypass failed; falling back to engine chain", "err", err)
	raw := stripGofile(r.Job.URL)
	res, cerr := s.d.Runner.RunWithBackoff(ctx, raw, r.Dest, dl.RunOpts{
		UserID: r.Args.UserIDInt(), ExtraArgs: r.Args.CLIExtra(), OnProgress: r.St.Count, Procs: r.St,
		Chain: []dl.Engine{dl.EngineGalleryDL, dl.EngineCyberdrop},
		Gate:  r.Gate, OnSkip: r.St.addSkip, Preflight: r.WaitAll,
	})
	if cerr != nil {
		return fail("%v", cerr)
	}
	return res
}

func stripGofile(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "[") {
		var list []string
		if json.Unmarshal([]byte(raw), &list) == nil {
			for i, s := range list {
				list[i] = dl.StripGofilePrefix(s)
			}
			if len(list) == 1 {
				return list[0]
			}
			b, _ := json.Marshal(list)
			return string(b)
		}
	}
	return dl.StripGofilePrefix(raw)
}

type ariaSource struct{ d *Deps }

func (ariaSource) Name() string { return "aria2" }
func (ariaSource) Match(r *Request) bool {
	return isAriaTarget(r.URL) || r.Args.Engine == "aria2"
}
func (s ariaSource) Fetch(ctx context.Context, r *Request) dl.Result {
	st := r.St
	target := strings.TrimPrefix(dl.FirstURL(r.Job.URL), "mirror:")
	target = strings.TrimPrefix(target, "direct:")
	torrentJob := isTorrentURL(target)
	st.SetEngine("aria2c")
	st.SetTorrent(torrentJob)
	h := func(p torrent.Progress) { st.Aria(p.Pct, p.Completed, p.Speed, p.Seeders, p.Connection, p.Name) }
	return s.d.Aria.DownloadWithGate(ctx, target, r.Dest, r.Args.AriaOptions, h, r.Gate, r.WaitAll || torrentJob)
}

type mirrorSource struct{ d *Deps }

func (mirrorSource) Name() string          { return "mirror" }
func (mirrorSource) Match(r *Request) bool { return strings.HasPrefix(r.URL, "mirror:") }
func (mirrorSource) DiskMonitored() bool   { return false }
func (s mirrorSource) Fetch(ctx context.Context, r *Request) dl.Result {
	target := strings.TrimPrefix(r.Job.URL, "mirror:")
	r.St.SetEngine("Direct HTTP")
	d := dl.NewDirect(s.d.Cfg, r.St.Bytes)
	d.Gate = r.Gate
	d.OnSkip = r.St.addSkip
	d.Preflight = r.WaitAll
	if files, err := d.Download(ctx, r.Dest, target); err == nil {
		for p, fn := range d.FileNames {
			r.St.SetFileName(p, fn)
			_ = s.d.Store.SaveFileName(ctx, r.Job.ID, fn.Disk, fn.Display)
		}
		return dl.Result{OK: true, Files: files}
	} else if ctx.Err() != nil {
		return fail("cancelled")
	} else {
		slog.Warn("direct download failed for mirror link; trying engine chain", "url", target, "err", err)
	}
	res, err := s.d.Runner.Run(ctx, target, r.Dest, dl.RunOpts{
		UserID: r.Args.UserIDInt(), OnProgress: r.St.Count, Procs: r.St,
		Chain: []dl.Engine{dl.EngineGalleryDL, dl.EngineCyberdrop},
		Gate:  r.Gate, OnSkip: r.St.addSkip, Preflight: r.WaitAll,
	})
	if err != nil {
		return fail("%v", err)
	}
	return res
}

type cyberdropSource struct{ d *Deps }

func (cyberdropSource) Name() string { return "cyberdrop-dl" }
func (cyberdropSource) Match(r *Request) bool {
	return strings.HasPrefix(r.URL, "cdl:") || strings.HasPrefix(r.URL, "cyberdrop-dl:") || r.Args.Engine == "cyberdrop-dl"
}
func (s cyberdropSource) Fetch(ctx context.Context, r *Request) dl.Result {
	r.St.SetEngine("cyberdrop-dl")
	target := strings.TrimPrefix(strings.TrimPrefix(dl.FirstURL(r.Job.URL), "cdl:"), "cyberdrop-dl:")
	res, err := s.d.Runner.Run(ctx, target, r.Dest, dl.RunOpts{
		UserID: r.Args.UserIDInt(), ExtraArgs: r.Args.CLIExtra(), OnProgress: r.St.Count, Procs: r.St,
		Chain: []dl.Engine{dl.EngineCyberdrop, dl.EngineGalleryDL},
		Gate:  r.Gate, OnSkip: r.St.addSkip, Preflight: r.WaitAll,
	})
	if err != nil {
		return fail("%v", err)
	}
	return res
}

type directSource struct{ d *Deps }

func (directSource) Name() string { return "direct" }
func (s directSource) Match(r *Request) bool {
	if strings.HasPrefix(r.URL, "direct:") || dl.IsDirectURL(r.URL) {
		return true
	}
	if !strings.HasPrefix(r.URL, "http") {
		return false
	}
	return dl.NewDirect(s.d.Cfg, nil).IsM3U8URL(context.Background(), r.URL)
}
func (s directSource) Fetch(ctx context.Context, r *Request) dl.Result {
	r.St.SetEngine("Direct HTTP")
	raw := r.Job.URL
	if !strings.HasPrefix(raw, "[") {
		raw = strings.TrimPrefix(raw, "direct:")
	}
	d := dl.NewDirect(s.d.Cfg, r.St.Bytes)
	d.Gate = r.Gate
	d.OnSkip = r.St.addSkip
	d.Preflight = r.WaitAll
	files, err := d.Download(ctx, r.Dest, raw)
	for p, fn := range d.FileNames {
		r.St.SetFileName(p, fn)
		_ = s.d.Store.SaveFileName(ctx, r.Job.ID, fn.Disk, fn.Display)
	}
	return resultFromFiles(files, err)
}

type umdSource struct{ d *Deps }

func (umdSource) Name() string { return "umd" }
func (s umdSource) Match(r *Request) bool {
	if s.d != nil && s.d.Cfg != nil && !s.d.Cfg.GetUMDEnabled() {
		return false
	}
	return strings.HasPrefix(r.URL, "umd:") || r.Args.Engine == "umd" || dl.IsUMDURL(r.URL)
}
func (s umdSource) Fetch(ctx context.Context, r *Request) dl.Result {
	target := strings.TrimPrefix(r.Job.URL, "umd:")
	var chain []dl.Engine
	if r.Args.Engine == "umd" || strings.HasPrefix(r.URL, "umd:") || dl.IsUMDPrimaryHost(r.URL) {
		r.St.SetEngine("umd")
		chain = []dl.Engine{dl.EngineUMD, dl.EngineGalleryDL, dl.EngineCyberdrop}
	} else {
		r.St.SetEngine("gallery-dl")
		chain = []dl.Engine{dl.EngineGalleryDL, dl.EngineCyberdrop, dl.EngineUMD}
	}
	res, err := s.d.Runner.RunWithBackoff(ctx, target, r.Dest, dl.RunOpts{
		UserID: r.Args.UserIDInt(), ExtraArgs: r.Args.CLIExtra(), OnProgress: r.St.Count, Procs: r.St,
		Chain: chain, RegisterTempDir: s.d.RegisterTempDir,
		Gate: r.Gate, OnSkip: r.St.addSkip, Preflight: r.WaitAll,
	})
	if err != nil {
		return fail("%v", err)
	}
	return res
}

type galleryDLSource struct{ d *Deps }

func (galleryDLSource) Name() string        { return "gallery-dl" }
func (galleryDLSource) Match(*Request) bool { return true }
func (s galleryDLSource) Fetch(ctx context.Context, r *Request) dl.Result {
	r.St.SetEngine("gallery-dl")
	res, err := s.d.Runner.RunWithBackoff(ctx, r.Job.URL, r.Dest, dl.RunOpts{
		UserID: r.Args.UserIDInt(), ExtraArgs: r.Args.CLIExtra(), OnProgress: r.St.Count, Procs: r.St,
		Chain: []dl.Engine{dl.EngineGalleryDL, dl.EngineCyberdrop},
		Gate:  r.Gate, OnSkip: r.St.addSkip, Preflight: r.WaitAll,
	})
	if err != nil {
		return fail("%v", err)
	}
	return res
}

func diskMonitored(s Source) bool {
	switch s.(type) {
	case *galleryDLSource, *cyberdropSource, *umdSource:
		return true
	}
	if m, ok := s.(DiskMonitored); ok {
		return m.DiskMonitored()
	}
	return false
}
