package jobs

import (
	"path/filepath"
	"time"

	"github.com/burhanverse/tgdl/internal/fsutil"
)

const stableFor = 3 * time.Second

type seen struct {
	size int64
	at   time.Time
}

type uploadUnit struct {
	Files   []string
	IsGroup bool
}

func readyFiles(st *State, track map[string]seen, done bool) []string {
	return readyFilesAt(st, track, done, time.Now())
}

func readyFilesAt(st *State, track map[string]seen, done bool, now time.Time) []string {
	var out []string
	live := map[string]struct{}{}
	blocked := false
	renameState := st.isRenameState()

	for _, fi := range fsutil.ListUploadableWithInfo(st.Dest) {
		f := fi.Path
		rel, _ := filepath.Rel(st.Dest, f)
		if !st.isPending(rel) {
			continue
		}
		live[f] = struct{}{}
		if !done && !renameState {
			prev, ok := track[f]
			if !ok || prev.size != fi.Size {
				track[f] = seen{size: fi.Size, at: now}
				blocked = true
				continue
			}
			if now.Sub(prev.at) < stableFor || now.Sub(fi.ModTime) < stableFor {
				blocked = true
				continue
			}
		}
		if !blocked {
			out = append(out, f)
		}
	}

	for k := range track {
		if _, ok := live[k]; !ok {
			delete(track, k)
		}
	}
	return out
}

func planUploadUnits(st *State, files []string) []uploadUnit {
	byKey := map[string][]string{}
	fileKey := make(map[string]string, len(files))
	for _, f := range files {
		rel, _ := filepath.Rel(st.Dest, f)
		base := filepath.Base(f)
		if !st.isSplitPart(rel, base) {
			continue
		}
		key, ok := SplitGroupKey(base)
		if !ok {
			continue
		}
		byKey[key] = append(byKey[key], f)
		fileKey[f] = key
	}

	consumed := make(map[string]bool, len(files))
	var units []uploadUnit
	for _, f := range files {
		if consumed[f] {
			continue
		}
		if k, ok := fileKey[f]; ok && len(byKey[k]) > 1 {
			grp := byKey[k]
			for _, gf := range grp {
				consumed[gf] = true
			}
			units = append(units, uploadUnit{Files: grp, IsGroup: true})
			continue
		}
		consumed[f] = true
		units = append(units, uploadUnit{Files: []string{f}})
	}
	return units
}
