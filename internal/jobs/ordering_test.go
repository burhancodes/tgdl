package jobs

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/pacing"
	"github.com/burhanverse/tgdl/internal/store"
	"github.com/burhanverse/tgdl/internal/tg"
)

func TestReadyFiles_OrderedRelease(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	t.Run("earlier_growing_withholds_later_settled", func(t *testing.T) {
		dest := t.TempDir()
		f1 := filepath.Join(dest, "01.mp4")
		f2 := filepath.Join(dest, "02.mp4")
		if err := os.WriteFile(f1, []byte("part1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f2, []byte("part2"), 0o644); err != nil {
			t.Fatal(err)
		}
		oldMod := base.Add(-10 * time.Second)
		_ = os.Chtimes(f1, oldMod, oldMod)
		_ = os.Chtimes(f2, oldMod, oldMod)

		st := newState(&store.Job{ID: "j1"}, dest, dest+"_extract", context.Background())
		track := map[string]seen{
			f1: {size: 1, at: base.Add(-5 * time.Second)},
			f2: {size: 5, at: base.Add(-5 * time.Second)},
		}

		got := readyFilesAt(st, track, false, base)
		if len(got) != 0 {
			t.Fatalf("expected 0 files released while f1 is growing, got %v", got)
		}
		if track[f1].size != 5 {
			t.Fatalf("expected track[f1].size updated to 5, got %d", track[f1].size)
		}
	})

	t.Run("earlier_settles_releases_both_in_order", func(t *testing.T) {
		dest := t.TempDir()
		f1 := filepath.Join(dest, "01.mp4")
		f2 := filepath.Join(dest, "02.mp4")
		if err := os.WriteFile(f1, []byte("12345"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f2, []byte("abcde"), 0o644); err != nil {
			t.Fatal(err)
		}
		oldMod := base.Add(-10 * time.Second)
		_ = os.Chtimes(f1, oldMod, oldMod)
		_ = os.Chtimes(f2, oldMod, oldMod)

		st := newState(&store.Job{ID: "j2"}, dest, dest+"_extract", context.Background())
		track := map[string]seen{
			f1: {size: 5, at: base.Add(-4 * time.Second)},
			f2: {size: 5, at: base.Add(-4 * time.Second)},
		}

		got := readyFilesAt(st, track, false, base)
		want := []string{f1, f2}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("downloader_done_releases_all", func(t *testing.T) {
		dest := t.TempDir()
		f1 := filepath.Join(dest, "01.mp4")
		f2 := filepath.Join(dest, "02.mp4")
		if err := os.WriteFile(f1, []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f2, []byte("b"), 0o644); err != nil {
			t.Fatal(err)
		}
		st := newState(&store.Job{ID: "j3"}, dest, dest+"_extract", context.Background())
		track := map[string]seen{}

		got := readyFilesAt(st, track, true, base)
		want := []string{f1, f2}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("rename_state_unchanged", func(t *testing.T) {
		dest := t.TempDir()
		f1 := filepath.Join(dest, "01.mp4")
		if err := os.WriteFile(f1, []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
		st := newState(&store.Job{ID: "j4"}, dest, dest+"_extract", context.Background())
		st.setRenameInfo("S01E01", 1)
		track := map[string]seen{}

		got := readyFilesAt(st, track, false, base)
		want := []string{f1}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("uploaded_earlier_does_not_block_and_stale_track_pruned", func(t *testing.T) {
		dest := t.TempDir()
		f1 := filepath.Join(dest, "01.mp4")
		f2 := filepath.Join(dest, "02.mp4")
		if err := os.WriteFile(f1, []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f2, []byte("b"), 0o644); err != nil {
			t.Fatal(err)
		}
		oldMod := base.Add(-10 * time.Second)
		_ = os.Chtimes(f2, oldMod, oldMod)

		st := newState(&store.Job{ID: "j5"}, dest, dest+"_extract", context.Background())
		st.markUploaded("01.mp4")
		stale := filepath.Join(dest, "gone.mp4")
		track := map[string]seen{
			stale: {size: 10, at: base},
			f2:    {size: 1, at: base.Add(-5 * time.Second)},
		}

		got := readyFilesAt(st, track, false, base)
		want := []string{f2}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		if _, exists := track[stale]; exists {
			t.Fatalf("expected stale track entry %q to be pruned", stale)
		}
	})
}

func TestPlanUploadUnits_SinglePassOrder(t *testing.T) {
	dest := t.TempDir()
	st := newState(&store.Job{ID: "j6"}, dest, dest+"_extract", context.Background())
	st.addSplitParts("big.mp4.001", "big.mp4.002")

	a := filepath.Join(dest, "a.jpg")
	p1 := filepath.Join(dest, "big.mp4.001")
	p2 := filepath.Join(dest, "big.mp4.002")
	z := filepath.Join(dest, "z.jpg")

	units := planUploadUnits(st, []string{a, p1, p2, z})
	want := []uploadUnit{
		{Files: []string{a}, IsGroup: false},
		{Files: []string{p1, p2}, IsGroup: true},
		{Files: []string{z}, IsGroup: false},
	}
	if !reflect.DeepEqual(units, want) {
		t.Fatalf("got %+v, want %+v", units, want)
	}
}

type mockOrderTG struct {
	tg.Client
	mu       sync.Mutex
	uploaded []string
}

func (m *mockOrderTG) Upload(_ context.Context, chatID int64, u tg.Upload) (tg.MessageRef, error) {
	m.mu.Lock()
	m.uploaded = append(m.uploaded, filepath.Base(u.Path))
	m.mu.Unlock()
	return tg.MessageRef{ChatID: chatID, ID: 1}, nil
}

func (m *mockOrderTG) UploadGroup(_ context.Context, chatID int64, items []tg.GroupItem) ([]tg.MessageRef, error) {
	m.mu.Lock()
	refs := make([]tg.MessageRef, len(items))
	for i, it := range items {
		m.uploaded = append(m.uploaded, filepath.Base(it.Path))
		refs[i] = tg.MessageRef{ChatID: chatID, ID: i + 1}
	}
	m.mu.Unlock()
	return refs, nil
}

func TestUploadStage_SplitGroupOrderAndPromptDelete(t *testing.T) {
	tempDir := t.TempDir()
	stStore, err := store.Open(context.Background(), filepath.Join(tempDir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer stStore.Close()

	cfg := &config.Config{
		DataDir:            tempDir,
		AlbumMaxTotalBytes: 64 * 1024 * 1024,
		TGUploadDelayMin:   0,
		TGUploadDelayMax:   0,
	}
	_ = os.MkdirAll(cfg.DownloadsDir(), 0o755)
	mockTG := &mockOrderTG{}
	lim := pacing.NewTelegramLimiter()
	lim.SetGaps(0, 0)
	mgr := NewManager(&Deps{Cfg: cfg, Store: stStore, TG: mockTG}, lim)

	dest := filepath.Join(tempDir, "dest")
	_ = os.MkdirAll(dest, 0o755)
	for _, name := range []string{"a.txt", "big.mp4.001", "big.mp4.002", "z.txt"} {
		if err := os.WriteFile(filepath.Join(dest, name), []byte("payload-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	job, err := stStore.CreateJob(context.Background(), 100, "https://example.com/list", false, "{}")
	if err != nil {
		t.Fatal(err)
	}
	st := newState(job, dest, filepath.Join(tempDir, "extract"), context.Background())
	st.addSplitParts("big.mp4.001", "big.mp4.002")
	st.finishDownload()

	mgr.uploadStage(st)

	want := []string{"a.txt", "big.mp4.001", "big.mp4.002", "z.txt"}
	mockTG.mu.Lock()
	got := append([]string(nil), mockTG.uploaded...)
	mockTG.mu.Unlock()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("upload order = %v, want %v", got, want)
	}
	if left := fsutilListNames(t, dest); len(left) != 0 {
		t.Fatalf("expected all uploaded files deleted from dest, remaining: %v", left)
	}
}

func fsutilListNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
