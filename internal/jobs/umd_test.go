package jobs

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/dl"
	"github.com/burhanverse/tgdl/internal/pacing"
	"github.com/burhanverse/tgdl/internal/store"
	"github.com/burhanverse/tgdl/internal/tg"
)

func TestUMDSourceRouting(t *testing.T) {
	cfg := &config.Config{UMDEnabled: true}
	srcs := DefaultSources(&Deps{Cfg: cfg})

	cases := []struct {
		name      string
		url       string
		engine    string
		wantSrc   string
		monitored bool
	}{
		{"fapello_auto", "https://fapello.com/model/", "", "umd", true},
		{"simpcity_auto", "https://simpcity.cr/threads/abc.1/", "", "umd", true},
		{"bunkr_auto", "https://bunkr.cr/a/abc123", "", "umd", true},
		{"reddit_auto", "https://www.reddit.com/r/pics/", "", "umd", true},
		{"pixiv_gallery", "https://www.pixiv.net/artworks/123", "", "gallery-dl", true},
		{"forced_umd", "https://www.pixiv.net/artworks/123", "umd", "umd", true},
		{"forced_gdl_override", "https://fapello.com/model/", "gallery-dl", "gallery-dl", true},
	}

	for _, tc := range cases {
		req := &Request{
			Job:  &store.Job{URL: tc.url},
			Args: dl.Args{Engine: tc.engine},
			URL:  tc.url,
		}
		got := pickSource(srcs, req)
		if got.Name() != tc.wantSrc {
			t.Errorf("%s: pickSource = %q, want %q", tc.name, got.Name(), tc.wantSrc)
		}
		if diskMonitored(got) != tc.monitored {
			t.Errorf("%s: diskMonitored = %v, want %v", tc.name, diskMonitored(got), tc.monitored)
		}
	}

	cfg.SetUMDEnabled(false)
	req := &Request{Job: &store.Job{URL: "https://fapello.com/model/"}, URL: "https://fapello.com/model/"}
	if got := pickSource(srcs, req); got.Name() != "gallery-dl" {
		t.Errorf("disabled UMD should fall back to gallery-dl, got %q", got.Name())
	}
}

func TestUMD_CacheAndReportNeverUploaded(t *testing.T) {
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

	var mu sync.Mutex
	var uploaded []string
	mock := &mockTGClient{
		uploadFunc: func(ctx context.Context, chatID int64, u tg.Upload) (tg.MessageRef, error) {
			mu.Lock()
			uploaded = append(uploaded, filepath.Base(u.Path))
			mu.Unlock()
			return tg.MessageRef{ChatID: chatID, ID: 1}, nil
		},
	}
	lim := pacing.NewTelegramLimiter()
	lim.SetGaps(0, 0)
	mgr := NewManager(&Deps{Cfg: cfg, Store: stStore, TG: mock}, lim)

	dest := filepath.Join(tempDir, "dest")
	sub := filepath.Join(dest, "Fapello", "model")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "photo.jpg"), []byte("jpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "_cache.gob"), []byte("gob"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "_report.md"), []byte("md"), 0o644); err != nil {
		t.Fatal(err)
	}

	job, err := stStore.CreateJob(context.Background(), 100, "https://fapello.com/model/", false, "{}")
	if err != nil {
		t.Fatal(err)
	}
	st := newState(job, dest, filepath.Join(tempDir, "extract"), context.Background())
	st.finishDownload()

	mgr.uploadStage(st)

	mu.Lock()
	got := append([]string(nil), uploaded...)
	mu.Unlock()
	if !reflect.DeepEqual(got, []string{"photo.jpg"}) {
		t.Fatalf("expected only photo.jpg uploaded, got %v", got)
	}
}
