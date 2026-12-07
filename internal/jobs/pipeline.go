package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/burhanverse/tgdl/internal/archive"
	"github.com/burhanverse/tgdl/internal/dl"
	"github.com/burhanverse/tgdl/internal/fsutil"
	"github.com/burhanverse/tgdl/internal/media"
	"github.com/burhanverse/tgdl/internal/pacing"
	"github.com/burhanverse/tgdl/internal/rename"
	"github.com/burhanverse/tgdl/internal/status"
	"github.com/burhanverse/tgdl/internal/store"
	"github.com/burhanverse/tgdl/internal/tg"
	"github.com/burhanverse/tgdl/internal/upload"
)

const (
	promptTimeout   = 15 * time.Second
	passwordTimeout = 5 * time.Minute
)

func isWaitAllJob(job *store.Job, args dl.Args) bool {
	if job == nil {
		return false
	}
	first := dl.FirstURL(job.URL)
	return hasTorrentOrMetalink(job.URL) || args.ArchiveFormat != "" || args.Unzip || args.Engine == "aria2" ||
		strings.HasPrefix(first, "unzip:")
}

func (m *Manager) uploadStage(st *State) {
	defer st.finishUpload()
	job := st.Job()
	args := st.Args()

	if done, err := m.d.Store.UploadedFilenames(context.Background(), job.ID); err == nil {
		for f := range done {
			st.markUploaded(f)
		}
	}

	waitAll := isWaitAllJob(job, args)
	if waitAll {
		select {
		case <-st.downloaderDone:
		case <-st.ctx.Done():
			return
		}
	}

	if m.gov != nil {
		m.gov.SetUploaderRunning(job.ID, true)
		defer m.gov.SetUploaderRunning(job.ID, false)
	}

	stable := m.stableDur
	if stable == 0 && m.gov == nil {
		stable = stableFor
	}
	minPoll := m.uploadPollMin
	if minPoll <= 0 {
		minPoll = 1500 * time.Millisecond
	}

	track := map[string]seen{}
	pollInterval := minPoll
	for {
		if st.ctx.Err() != nil {
			return
		}
		done := st.downloadFinished()
		files := readyFilesWithStable(st, track, done, stable)
		if len(files) == 0 {
			if done {
				break
			}
			if err := pacing.Sleep(st.ctx, pollInterval); err != nil {
				return
			}
			if m.gov != nil && m.gov.IsPaused() {
				pollInterval = minPoll
			} else if pollInterval < 10*time.Second {
				pollInterval = min(10*time.Second, pollInterval+1*time.Second)
			}
			continue
		}
		pollInterval = minPoll
		for _, unit := range planUploadUnits(st, files) {
			if st.ctx.Err() != nil {
				return
			}
			if unit.IsGroup {
				m.uploadSplitGroup(st, unit.Files)
				continue
			}
			if m.processFile(st, st.Dest, unit.Files[0], false) {
				break
			}
		}
	}
	m.retryTransientSkips(st)
}

func (m *Manager) uploadSplitGroup(st *State, files []string) {
	chat := st.Job().ChatID
	if err := m.ulSem.Acquire(st.ctx, 1); err != nil {
		return
	}
	defer m.ulSem.Release(1)
	for _, f := range files {
		rel, _ := filepath.Rel(st.Dest, f)
		st.beginUpload(rel, st.FileName(f).Display)
	}
	onUp := func(f string) {
		rel, _ := filepath.Rel(st.Dest, f)
		m.afterUpload(st, f, rel)
	}
	asDoc, err := m.up.UploadGroupWithNames(st.ctx, chat, files, st.FileNames(), st.asDocFlag(), st.UploadProgress, onUp)
	st.setAsDoc(asDoc)
	for _, f := range files {
		rel, _ := filepath.Rel(st.Dest, f)
		st.endUpload(rel)
		if err != nil {
			if !st.isUploaded(rel) {
				fn := st.FileName(f)
				reason, se, attempts := classifyUploadError(err)
				st.addSkipWithKey(rel, fn.Display, reason)
				st.markFailed(rel)
				if se != nil {
					st.addTransientSkip(transientSkip{
						Path:     f,
						Root:     st.Dest,
						Key:      rel,
						Name:     fn.Display,
						FileName: fn,
						Attempts: attempts,
						Message:  se.Message,
					})
				}
			}
			continue
		}
		if !st.isUploaded(rel) {
			m.afterUpload(st, f, rel)
		}
	}
	m.pace(st)
}

func (s *State) asDocFlag() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.asDoc }
func (s *State) setAsDoc(v bool) {
	s.mu.Lock()
	s.asDoc = s.asDoc || v
	s.mu.Unlock()
}

func (m *Manager) afterUpload(st *State, f, rel string) {
	job := st.Job()
	var deletedSize int64
	if info, err := os.Stat(f); err == nil {
		deletedSize = info.Size()
		st.addDeleted(deletedSize)
		_ = os.Remove(f)
	}
	if m.gov != nil {
		m.gov.RecordUploadDrained(job.ID, deletedSize)
	}
	_ = m.d.Store.MarkUploaded(context.Background(), job.ID, rel)
	st.markUploaded(rel)
	sent := st.incSent()
	skipped := len(st.skips())
	_ = m.d.Store.UpdateProgress(context.Background(), job.ID, store2(sent, skipped))
	m.logUpload(job.ID, filepath.Base(f))
	st.Poke()
}

func (m *Manager) logUpload(jobID, name string) {
	if m.d.Cfg == nil || m.d.Cfg.LogDir == "" {
		return
	}
	p := filepath.Join(m.d.Cfg.LogDir, "uploads.log")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s - Job #%s - Uploaded: %s\n", time.Now().Format("2006-01-02 15:04:05"), jobID, name)
}

func (m *Manager) pace(st *State) {
	st.mu.Lock()
	st.sessionCount++
	n := st.sessionCount
	st.mu.Unlock()
	mult := m.up.mult()
	c := m.d.Cfg
	if m.gov != nil && m.gov.IsPaused() {
		_ = pacing.Sleep(st.ctx, c.TGUploadDelayMin)
		return
	}
	if c.TGBatchSize > 0 && n%c.TGBatchSize == 0 {
		_ = pacing.Sleep(st.ctx, time.Duration(float64(c.TGBatchCooldown)*mult))
		return
	}
	_ = pacing.RandomDelay(st.ctx, c.TGUploadDelayMin, c.TGUploadDelayMax, mult)
}

func (m *Manager) processFile(st *State, root, f string, nested bool) bool {
	job := st.Job()
	args := st.Args()
	name := filepath.Base(f)
	rel, _ := filepath.Rel(root, f)
	key := rel
	if root != st.Dest {
		key = "extract/" + rel
	}
	if !st.isPending(key) {
		return false
	}
	if _, err := os.Stat(f); err != nil {
		return false
	}
	f = fsutil.EnsureExtension(f)
	name = filepath.Base(f)

	if !nested {
		isSplitPart := st.isSplitPart(rel, name)
		isArchive := (archive.IsArchiveExt(f) && !isSplitPart) || archive.IsFirstSplitPartOfArchive(name)
		if isArchive {
			skipUpload := m.handleArchive(st, f, rel, key, args.Unzip)
			if st.ctx.Err() != nil {
				return false
			}
			if skipUpload {
				return false
			}
		} else if args.Unzip {
			if si := archive.SplitArchiveInfo(name); si != nil && si.Part > 1 {
				return false
			}
		}
	}

	if media.ConversionExt[media.Ext(f)] && !st.sess.convertedBefore(key) {
		st.sess.markConverted(key)
		f, key = m.convertVideo(st, f, root, key)
		name = filepath.Base(f)
	}

	if media.AudioConversionExt[media.Ext(f)] && !args.IsMirror {
		f, key = m.maybeConvertAudio(st, f, root, key)
		name = filepath.Base(f)
	}

	limit := m.d.Cfg.UploadLimit()
	if !args.IsMirror || args.UploadTG {
		parts := func() []string {
			if m.heavySem != nil {
				if err := m.heavySem.Acquire(st.ctx, 1); err != nil {
					return nil
				}
				defer m.heavySem.Release(1)
			}
			return media.HandleLarge(st.ctx, f, job.SplitLargeFile, limit)
		}()
		switch {
		case len(parts) == 0:
			st.addSkip(name, "exceeds upload limit")
			st.markFailed(key)
			return false
		case len(parts) > 1 || parts[0] != f:
			for _, p := range parts {
				pr, _ := filepath.Rel(root, p)
				if root != st.Dest {
					pr = "extract/" + pr
				}
				st.addSplitParts(pr, filepath.Base(p))
			}
			_ = m.d.Store.MarkUploaded(context.Background(), job.ID, key)
			st.markUploaded(key)
			if nested {
				for _, p := range parts {
					if st.ctx.Err() != nil {
						return false
					}
					m.processFile(st, root, p, true)
				}
				return false
			}
			return true
		}
	}

	if args.IsMirror {
		st.beginUpload(key, name)
		rec := m.mirrorFile(st, f)
		st.endUpload(key)
		st.addMirror(rec)

		hasSuccess := false
		for _, u := range rec.Links {
			if u != "" {
				hasSuccess = true
				break
			}
		}
		if !hasSuccess {
			var errMsgs []string
			for _, h := range m.selectedHosts(args) {
				if e := rec.Errors[string(h)]; e != "" {
					errMsgs = append(errMsgs, fmt.Sprintf("%s: %s", h.Name(), e))
				}
			}
			st.addSkip(name, strings.Join(errMsgs, "; "))
			st.markFailed(key)
			if !args.UploadTG {
				sent, skipped := st.counts()
				_ = m.d.Store.UpdateProgress(context.Background(), job.ID, store2(sent, skipped))
				return false
			}
		}

		if !args.UploadTG {
			m.afterUpload(st, f, key)
			return false
		}
	}

	if err := m.ulSem.Acquire(st.ctx, 1); err != nil {
		return false
	}
	fn := st.FileName(f)
	st.beginUpload(key, fn.Display)
	m.setStatus(st, "uploading")
	asDoc, err := m.up.Upload(st.ctx, job.ChatID, f, st.asDocFlag(), st.UploadProgress, fn)
	m.ulSem.Release(1)
	st.endUpload(key)
	st.setAsDoc(asDoc)
	if err != nil {
		if st.ctx.Err() != nil {
			return false
		}
		slog.Error("upload failed", "job", job.ID, "file", name, "err", err)
		reason, se, attempts := classifyUploadError(err)
		st.addSkipWithKey(key, fn.Display, reason)
		st.markFailed(key)
		if se != nil {
			st.addTransientSkip(transientSkip{
				Path:     f,
				Root:     root,
				Key:      key,
				Name:     fn.Display,
				FileName: fn,
				Attempts: attempts,
				Message:  se.Message,
			})
		}
		sent, skipped := st.counts()
		_ = m.d.Store.UpdateProgress(context.Background(), job.ID, store2(sent, skipped))
		m.pace(st)
		return false
	}
	m.afterUpload(st, f, key)
	m.pace(st)
	return false
}

func (m *Manager) handleArchive(st *State, f, rel, key string, unzipJob bool) (skipUpload bool) {
	job := st.Job()
	args := st.Args()
	name := filepath.Base(f)
	chat := job.ChatID
	id := st.sess.archiveID(rel)
	extractDir := filepath.Join(st.Extract, id)

	extractOnly := func() error {
		statusMsg := m.send(st, status.Extracting(job.ID, name), tg.SendOpts{Keyboard: cancelKeyboard(job.ID)})
		defer m.del(statusMsg)
		if err := m.extract(st, f, name, extractDir); err != nil {
			return err
		}
		ok := m.send(st, statusOK(job.ID, name), tg.SendOpts{})
		m.delLater(ok, 5*time.Second)
		return nil
	}

	uploadExtracted := func() error {
		if files := fsutil.ListUploadable(extractDir); len(files) > 0 {
			if len(args.RenameNames) > 0 {
				st.setRenameInfo("", len(files))
				for i, nameStr := range args.RenameNames {
					if i < len(files) && nameStr != "" {
						fn := fsutil.NewFileName(nameStr)
						oldP := files[i]
						newP := filepath.Join(filepath.Dir(oldP), fn.Disk)
						if err := os.Rename(oldP, newP); err == nil {
							files[i] = newP
						}
						st.SetFileName(files[i], fn)
						_ = m.d.Store.SaveFileName(context.Background(), job.ID, fn.Disk, fn.Display)
					}
				}
			} else if args.RenameScheme != "" {
				st.setRenameInfo(args.RenameScheme, len(files))
				for i, f := range files {
					fn, _, _ := rename.Name(args.RenameScheme, filepath.Base(f))
					if fn.Disk != "" && fn.Disk != filepath.Base(f) {
						oldP := f
						newP := filepath.Join(filepath.Dir(oldP), fn.Disk)
						if err := os.Rename(oldP, newP); err == nil {
							files[i] = newP
						}
					}
					if fn.Display != "" {
						st.SetFileName(files[i], fn)
						_ = m.d.Store.SaveFileName(context.Background(), job.ID, fn.Disk, fn.Display)
					}
				}
			}
			total := job.TotalFiles + len(files)
			_ = m.d.Store.UpdateProgress(context.Background(), job.ID, storeTotal(total))
			for _, ef := range files {
				if st.ctx.Err() != nil {
					return st.ctx.Err()
				}
				m.processFile(st, st.Extract, ef, true)
			}
		}
		if st.ctx.Err() == nil && !st.hasTransientSkipsInDir(extractDir) {
			_ = os.RemoveAll(extractDir)
		}
		return nil
	}

	if unzipJob {
		if !st.sess.markExtracted(rel) {
			return true
		}
		if err := extractOnly(); err != nil {
			if st.ctx.Err() == nil {
				fail := m.send(st, status.ExtractionFailed(job.ID, name), tg.SendOpts{})
				m.delLater(fail, 5*time.Second)
				st.setFatal(fmt.Sprintf("Failed to extract archive %s: %v", name, err))
			}
			return true
		}
		m.consumeArchive(st, f, rel)
		_ = uploadExtracted()
		return true
	}

	choice, decided := st.sess.archiveChoice(id)
	if !decided {
		p := st.sess.archivePrompt(id)
		kb := tg.Keyboard{
			{
				tg.Button{Text: "Archive Only", Data: fmt.Sprintf("archive_only:%s:%s", job.ID, id)},
				tg.Button{Text: "Extract Only", Data: fmt.Sprintf("archive_ext_only:%s:%s", job.ID, id)},
			},
			{
				tg.Button{Text: "Extract & Upload Both", Data: fmt.Sprintf("archive_ext:%s:%s", job.ID, id)},
				tg.Button{Text: "Cancel", Data: "cancel_job:" + job.ID},
			},
		}
		msg := m.send(st, status.ArchivePrompt(job.ID, name), tg.SendOpts{Keyboard: kb})
		choice, decided = p.wait(st.ctx, promptTimeout)
		if !decided {
			choice = ChoiceArchiveOnly
			st.sess.setArchiveChoice(id, choice)
		}
		m.del(msg)
		_ = chat
	}
	if choice == ChoiceExtractOnly && st.sess.markExtracted(rel) {
		if err := extractOnly(); err != nil {
			if st.ctx.Err() == nil {
				fail := m.send(st, status.ExtractionFailed(job.ID, name), tg.SendOpts{})
				m.delLater(fail, 5*time.Second)
			}
			return true
		}
		m.consumeArchive(st, f, rel)
		_ = uploadExtracted()
		return true
	}
	if choice == ChoiceExtract && st.sess.markExtracted(rel) {
		if err := extractOnly(); err != nil {
			if st.ctx.Err() == nil {
				slog.Warn("extraction failed; uploading the archive only", "file", name, "err", err)
				fail := m.send(st, status.ExtractionFailed(job.ID, name), tg.SendOpts{})
				m.delLater(fail, 5*time.Second)
			}
		} else {
			_ = uploadExtracted()
		}
	}
	return false
}

func statusOK(jobID, name string) string { return status.ExtractionOK(jobID, name) }

func (m *Manager) consumeArchive(st *State, f, rel string) {
	_ = os.Remove(f)
	st.markUploaded(rel)
	_ = m.d.Store.MarkUploaded(context.Background(), st.Job().ID, rel)
	if si := archive.SplitArchiveInfo(filepath.Base(f)); si != nil && si.Part == 1 {
		entries, _ := os.ReadDir(filepath.Dir(f))
		for _, e := range entries {
			if !e.IsDir() && si.Pattern.MatchString(e.Name()) {
				sib := filepath.Join(filepath.Dir(f), e.Name())
				_ = os.Remove(sib)
				sr, _ := filepath.Rel(st.Dest, sib)
				st.markUploaded(sr)
			}
		}
	}
}

func (m *Manager) extract(st *State, path, name, destDir string) error {
	job := st.Job()
	limits := archive.ExtractLimits{
		Threads:          m.d.Cfg.ExtractThreads,
		MaxExtractBytes:  m.d.Cfg.MaxExtractBytes,
		MaxExtractFiles:  m.d.Cfg.MaxExtractFiles,
		MinFreeDiskBytes: m.d.Cfg.MinFreeDiskBytes,
	}
	for {
		err := func() error {
			if m.heavySem != nil {
				if aerr := m.heavySem.Acquire(st.ctx, 1); aerr != nil {
					return aerr
				}
				defer m.heavySem.Release(1)
			}
			err := archive.Extract(st.ctx, path, destDir, st.Args().Password, limits)
			if err == nil {
				for disk, fn := range archive.ListArchiveFileNames(path, st.Args().Password) {
					st.SetFileName(disk, fn)
					_ = m.d.Store.SaveFileName(context.Background(), job.ID, disk, fn.Display)
				}
			}
			return err
		}()
		if err == nil || !errors.Is(err, archive.ErrPasswordRequired) {
			return err
		}
		ref := m.send(st, fmt.Sprintf("<b>Password Required</b>: %s is password-protected or the password was incorrect.\n\nReply to this message with the password.", status.Code(name)),
			tg.SendOpts{ForceReply: true, Placeholder: "Enter archive password"})
		if !ref.Valid() {
			return err
		}
		pp := st.sess.newPasswordWait(ref.ID, name)
		var pw string
		select {
		case pw = <-pp.ch:
		case <-time.After(passwordTimeout):
			st.sess.dropPasswordWait(ref.ID)
			m.del(ref)
			m.send(st, fmt.Sprintf("<b>Job #%s aborted</b>: timed out waiting for the password for %s.", status.Esc(job.ID), status.Code(name)), tg.SendOpts{})
			return errNoPassword
		case <-st.ctx.Done():
			st.sess.dropPasswordWait(ref.ID)
			m.del(ref)
			return st.ctx.Err()
		}
		st.sess.dropPasswordWait(ref.ID)
		m.del(ref)

		a := st.Args()
		a.Password = pw
		if b, merr := json.Marshal(a); merr == nil {
			_ = m.d.Store.SetArgs(context.Background(), job.ID, string(b))
		}
		st.mu.Lock()
		st.args = a
		st.mu.Unlock()
	}
}

func (m *Manager) convertVideo(st *State, f, root, key string) (string, string) {
	job := st.Job()
	name := filepath.Base(f)
	if info, err := os.Stat(f); err == nil {
		if free, ferr := fsutil.FreeDiskSpace(root); ferr == nil && int64(free) < 2*info.Size() {
			slog.Warn("skipping remux due to low disk space", "file", name, "free", free, "needed", 2*info.Size())
			return f, key
		}
	}
	out := strings.TrimSuffix(f, filepath.Ext(f)) + ".mkv"
	if _, err := os.Stat(out); err == nil {
		out = strings.TrimSuffix(f, filepath.Ext(f)) + "_converted.mkv"
	}
	msg := m.send(st, status.Converting(job.ID, name, "MKV"), tg.SendOpts{Keyboard: cancelKeyboard(job.ID)})
	st.setConverting(true, name)
	ok := func() bool {
		if m.heavySem != nil {
			if err := m.heavySem.Acquire(st.ctx, 1); err != nil {
				return false
			}
			defer m.heavySem.Release(1)
		}
		return media.ConvertVideoToMKV(st.ctx, f, out)
	}()
	st.setConverting(false, "")
	m.del(msg)
	if !ok {
		slog.Error("video conversion failed; keeping original", "file", name)
		return f, key
	}
	_ = os.Remove(f)
	rel, _ := filepath.Rel(root, out)
	if root != st.Dest {
		rel = "extract/" + rel
	}
	return out, rel
}

func (m *Manager) maybeConvertAudio(st *State, f, root, key string) (string, string) {
	job := st.Job()
	name := filepath.Base(f)
	if st.sess.convertedBefore(key) {
		return f, key
	}
	id := st.sess.convID2(name)
	choice := st.sess.audioSticky()
	if choice == "" {
		p := st.sess.convPrompt(id)
		kb := tg.Keyboard{
			{tg.Button{Text: "Convert to MP3", Data: fmt.Sprintf("convert_mp3:%s:%s", job.ID, id)},
				tg.Button{Text: "Original File", Data: fmt.Sprintf("convert_orig:%s:%s", job.ID, id)}},
			{tg.Button{Text: "Cancel", Data: "cancel_job:" + job.ID}},
		}
		msg := m.send(st, status.AudioPrompt(job.ID, name), tg.SendOpts{Keyboard: kb})
		c, ok := p.wait(st.ctx, promptTimeout)
		m.del(msg)
		if !ok {
			c = ChoiceOriginal
			st.sess.setAudioChoice(id, c)
		}
		choice = c
	}
	if choice != ChoiceMP3 {
		return f, key
	}
	st.sess.markConverted(key)
	out := strings.TrimSuffix(f, filepath.Ext(f)) + "_converted.mp3"
	msg := m.send(st, status.Converting(job.ID, name, "MP3"), tg.SendOpts{Keyboard: cancelKeyboard(job.ID)})
	st.setConverting(true, name)
	ok := func() bool {
		if m.heavySem != nil {
			if err := m.heavySem.Acquire(st.ctx, 1); err != nil {
				return false
			}
			defer m.heavySem.Release(1)
		}
		return media.ConvertAudioToMP3(st.ctx, f, out)
	}()
	st.setConverting(false, "")
	m.del(msg)
	if !ok {
		fail := m.send(st, status.ConversionFailed(job.ID, name), tg.SendOpts{})
		m.delLater(fail, 5*time.Second)
		return f, key
	}
	_ = os.Remove(f)
	rel, _ := filepath.Rel(root, out)
	if root != st.Dest {
		rel = "extract/" + rel
	}
	return out, rel
}

func (m *Manager) selectedHosts(args dl.Args) []upload.HostID {
	if len(args.MirrorHosts) > 0 {
		var out []upload.HostID
		for _, raw := range args.MirrorHosts {
			parsed, err := upload.ParseHosts(raw)
			if err == nil {
				out = append(out, parsed...)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	cfgHosts := ""
	if m.d.Cfg != nil {
		cfgHosts = m.d.Cfg.MirrorHosts
	}
	return upload.EnabledHosts(cfgHosts)
}

func (m *Manager) mirrorFile(st *State, path string) MirrorRecord {
	uid := st.Args().UserIDInt()
	info, _ := os.Stat(path)
	fileSize := int64(0)
	if info != nil {
		fileSize = info.Size()
	}

	selected := m.selectedHosts(st.Args())
	hosts := make(map[string]status.HostState, len(selected))
	var hostOrder []string
	labels := make(map[string]string, len(selected))

	fn := st.FileName(path)
	displayName := fn.Display
	if displayName == "" {
		displayName = filepath.Base(path)
	}

	rec := MirrorRecord{
		File:   displayName,
		Links:  map[string]string{},
		Errors: map[string]string{},
	}

	retries := 3
	if m.d.Cfg != nil && m.d.Cfg.MirrorRetries >= 0 {
		retries = m.d.Cfg.MirrorRetries
	}

	skipped := make(map[string]bool, len(selected))
	for _, h := range selected {
		k := string(h)
		hostOrder = append(hostOrder, k)
		labels[k] = h.Name()
		if limit := h.MaxBytes(); limit > 0 && fileSize > limit {
			reason := fmt.Sprintf("too large for %s (10 GiB limit)", h.Name())
			hosts[k] = status.HostState{Status: "skipped", Error: reason}
			skipped[k] = true
			rec.Errors[k] = reason
		} else {
			hosts[k] = status.HostState{Status: "uploading"}
		}
	}

	st.setHostsWithOrder(hosts, hostOrder, labels)

	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, h := range selected {
		k := string(h)
		if skipped[k] {
			continue
		}
		if st.ctx.Err() != nil {
			break
		}

		wg.Add(1)
		go func(host upload.HostID) {
			defer wg.Done()
			key := string(host)
			var lastAt time.Time
			var lastB int64
			var speed float64
			cb := func(cur, total int64) {
				now := time.Now()
				if lastAt.IsZero() {
					lastAt, lastB = now, cur
				} else if dt := now.Sub(lastAt).Seconds(); dt >= 1 {
					speed = max(0, float64(cur-lastB)/dt)
					lastAt, lastB = now, cur
				}
				pct := 0.0
				if total > 0 {
					pct = float64(cur) / float64(total) * 100
				}
				mu.Lock()
				hosts[key] = status.HostState{Status: "uploading", Pct: pct, Speed: speed}
				st.setHostsWithOrder(hosts, hostOrder, labels)
				mu.Unlock()
			}

			link, err := m.d.Hosts.UploadWithRetry(st.ctx, host, path, displayName, uid, retries, cb)

			mu.Lock()
			if err != nil {
				slog.Warn("mirror upload failed", "host", key, "file", displayName, "err", err)
				hosts[key] = status.HostState{Status: "failed", Error: err.Error()}
				rec.Errors[key] = err.Error()
			} else {
				hosts[key] = status.HostState{Status: "done", URL: link}
				rec.Links[key] = link
			}
			st.setHostsWithOrder(hosts, hostOrder, labels)
			mu.Unlock()
		}(h)
	}
	wg.Wait()

	return rec
}

func classifyUploadError(err error) (string, *tg.ServerError, int) {
	if errors.Is(err, ErrTooLarge) {
		return "too large", nil, 0
	}
	var sre *serverRetryError
	if errors.As(err, &sre) {
		return formatServerSkipReason(sre.err.Message, sre.attempts), sre.err, sre.attempts
	}
	if se, ok := tg.IsServerError(err); ok {
		return formatServerSkipReason(se.Message, 1), se, 1
	}
	return "error: " + err.Error(), nil, 0
}

func formatRetryFailure(err error, prevAttempts int) string {
	var sre *serverRetryError
	if errors.As(err, &sre) {
		return formatServerSkipReason(sre.err.Message, prevAttempts+sre.attempts)
	}
	if se, ok := tg.IsServerError(err); ok {
		return formatServerSkipReason(se.Message, prevAttempts+1)
	}
	if errors.Is(err, ErrTooLarge) {
		return "too large"
	}
	return "error: " + err.Error()
}

func (m *Manager) diskGuardOK() bool {
	if m.d == nil || m.d.Cfg == nil || m.d.Cfg.MinFreeDiskBytes <= 0 {
		return true
	}
	free, err := fsutil.FreeDiskSpace(m.d.Cfg.DownloadsDir())
	if err != nil {
		return true
	}
	return int64(free) >= m.d.Cfg.MinFreeDiskBytes
}

func (m *Manager) retryTransientSkips(st *State) {
	cands := st.takeTransientSkips()
	if len(cands) == 0 || st.ctx.Err() != nil {
		return
	}
	if !m.diskGuardOK() {
		slog.Warn("skipping transient retry pass due to low disk space", "job", st.Job().ID)
		return
	}
	if m.retryCooldown > 0 {
		if err := pacing.Sleep(st.ctx, m.retryCooldown); err != nil {
			return
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		return fsutil.NaturalPathLess(cands[i].Path, cands[j].Path)
	})
	job := st.Job()
	for _, cand := range cands {
		if st.ctx.Err() != nil {
			return
		}
		if !m.diskGuardOK() {
			slog.Warn("stopping transient retry pass due to low disk space", "job", job.ID)
			return
		}
		if _, err := os.Stat(cand.Path); err != nil {
			continue
		}
		if err := m.ulSem.Acquire(st.ctx, 1); err != nil {
			return
		}
		st.beginUpload(cand.Key, cand.Name)
		asDoc, err := m.up.UploadSingleAttempt(st.ctx, job.ChatID, cand.Path, st.asDocFlag(), st.UploadProgress, cand.FileName)
		m.ulSem.Release(1)
		st.endUpload(cand.Key)
		st.setAsDoc(asDoc)
		if err != nil {
			if st.ctx.Err() != nil {
				return
			}
			slog.Warn("transient retry failed", "job", job.ID, "file", cand.Name, "err", err)
			st.updateSkipByKey(cand.Key, formatRetryFailure(err, cand.Attempts))
			sent, skipped := st.counts()
			_ = m.d.Store.UpdateProgress(context.Background(), job.ID, store2(sent, skipped))
			m.pace(st)
			continue
		}
		st.removeSkipByKey(cand.Key)
		st.clearFailed(cand.Key)
		st.addLateRetry(cand.Name)
		m.afterUpload(st, cand.Path, cand.Key)
		m.pace(st)
	}
}

func store2(sent, skipped int) store.Update {
	return store.Update{SentFiles: &sent, SkippedFiles: &skipped}
}

func storeTotal(total int) store.Update { return store.Update{TotalFiles: &total} }
