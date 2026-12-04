package jobs

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/pacing"
	"github.com/burhanverse/tgdl/internal/store"
	"github.com/burhanverse/tgdl/internal/tg"
)

func createTestZip(t *testing.T, path, innerName, content string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := zip.NewWriter(f)
	zf, err := w.Create(innerName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zf.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPipeline_ArchiveHandling(t *testing.T) {
	tests := []struct {
		name                  string
		unzipJob              bool
		choice                string
		wantArchiveUploaded   bool
		wantExtractedUploaded bool
		wantArchiveRemoved    bool
	}{
		{
			name:                  "unzipJob",
			unzipJob:              true,
			wantArchiveUploaded:   false,
			wantExtractedUploaded: true,
			wantArchiveRemoved:    true,
		},
		{
			name:                  "regular job + Extract & Upload Both",
			unzipJob:              false,
			choice:                ChoiceExtract,
			wantArchiveUploaded:   true,
			wantExtractedUploaded: true,
			wantArchiveRemoved:    true,
		},
		{
			name:                  "regular job + Extract only",
			unzipJob:              false,
			choice:                ChoiceExtractOnly,
			wantArchiveUploaded:   false,
			wantExtractedUploaded: true,
			wantArchiveRemoved:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			dbPath := filepath.Join(tempDir, "store.db")
			st, err := store.Open(context.Background(), dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			cfg := &config.Config{
				DataDir:          tempDir,
				TGUploadDelayMin: 0,
				TGUploadDelayMax: 0,
			}
			downloads := cfg.DownloadsDir()
			_ = os.MkdirAll(downloads, 0o755)

			var mu sync.Mutex
			var uploadedFiles []string
			mock := &mockTGClient{
				uploadFunc: func(ctx context.Context, chatID int64, u tg.Upload) (tg.MessageRef, error) {
					mu.Lock()
					uploadedFiles = append(uploadedFiles, filepath.Base(u.Path))
					mu.Unlock()
					return tg.MessageRef{ChatID: chatID, ID: 1}, nil
				},
			}

			lim := pacing.NewTelegramLimiter()
			lim.SetGaps(0, 0)
			d := &Deps{
				Cfg:   cfg,
				Store: st,
				TG:    mock,
			}
			mgr := NewManager(d, lim)

			dest := filepath.Join(tempDir, "dest")
			extract := filepath.Join(tempDir, "extract")
			_ = os.MkdirAll(dest, 0o755)
			_ = os.MkdirAll(extract, 0o755)

			archivePath := filepath.Join(dest, "sample.zip")
			createTestZip(t, archivePath, "inner.txt", "hello inner file")

			jobArgs := "{}"
			if tc.unzipJob {
				jobArgs = `{"unzip": true}`
			}
			job, err := st.CreateJob(context.Background(), 100, "http://example.com/test.zip", false, jobArgs)
			if err != nil {
				t.Fatal(err)
			}

			state := newState(job, dest, extract, context.Background())
			if tc.choice != "" {
				state.sess.setArchiveChoice("1", tc.choice)
			}

			mgr.processFile(state, state.Dest, archivePath, false)

			mu.Lock()
			uploads := append([]string(nil), uploadedFiles...)
			mu.Unlock()

			archiveUploaded := false
			extractedUploaded := false
			for _, f := range uploads {
				if f == "sample.zip" {
					archiveUploaded = true
				}
				if f == "inner.txt" {
					extractedUploaded = true
				}
			}

			if archiveUploaded != tc.wantArchiveUploaded {
				t.Errorf("archiveUploaded = %v, want %v", archiveUploaded, tc.wantArchiveUploaded)
			}
			if extractedUploaded != tc.wantExtractedUploaded {
				t.Errorf("extractedUploaded = %v, want %v", extractedUploaded, tc.wantExtractedUploaded)
			}

			archiveExists := false
			if _, err := os.Stat(archivePath); err == nil {
				archiveExists = true
			}
			if archiveExists == tc.wantArchiveRemoved {
				t.Errorf("archiveExists = %v, want removed = %v", archiveExists, tc.wantArchiveRemoved)
			}
		})
	}
}

func createTestZipEntries(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := zip.NewWriter(f)
	for name, content := range entries {
		zf, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := zf.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPipeline_TwoArchivesIdenticalMembers(t *testing.T) {
	tests := []struct {
		name     string
		unzipJob bool
		want     []string
	}{
		{
			name:     "unzipJob",
			unzipJob: true,
			want: []string{
				"001.txt:a1-001",
				"002.txt:a1-002",
				"001.txt:a2-001",
				"002.txt:a2-002",
			},
		},
		{
			name:     "extract_and_upload_both",
			unzipJob: false,
			want: []string{
				"001.txt:a1-001",
				"002.txt:a1-002",
				"archive1.zip:ZIP",
				"001.txt:a2-001",
				"002.txt:a2-002",
				"archive2.zip:ZIP",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			stStore, err := store.Open(context.Background(), filepath.Join(tempDir, "store.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer stStore.Close()

			cfg := &config.Config{
				DataDir:          tempDir,
				TGUploadDelayMin: 0,
				TGUploadDelayMax: 0,
			}
			_ = os.MkdirAll(cfg.DownloadsDir(), 0o755)

			var mu sync.Mutex
			var got []string
			mock := &mockTGClient{
				uploadFunc: func(ctx context.Context, chatID int64, u tg.Upload) (tg.MessageRef, error) {
					b, rerr := os.ReadFile(u.Path)
					if rerr != nil {
						return tg.MessageRef{}, rerr
					}
					val := string(b)
					if strings.HasSuffix(u.Path, ".zip") {
						val = "ZIP"
					}
					mu.Lock()
					got = append(got, filepath.Base(u.Path)+":"+val)
					mu.Unlock()
					return tg.MessageRef{ChatID: chatID, ID: 1}, nil
				},
			}

			lim := pacing.NewTelegramLimiter()
			lim.SetGaps(0, 0)
			mgr := NewManager(&Deps{Cfg: cfg, Store: stStore, TG: mock}, lim)

			dest := filepath.Join(tempDir, "dest")
			extract := filepath.Join(tempDir, "extract")
			_ = os.MkdirAll(dest, 0o755)
			_ = os.MkdirAll(extract, 0o755)

			a1 := filepath.Join(dest, "archive1.zip")
			a2 := filepath.Join(dest, "archive2.zip")
			createTestZipEntries(t, a1, map[string]string{"002.txt": "a1-002", "001.txt": "a1-001"})
			createTestZipEntries(t, a2, map[string]string{"002.txt": "a2-002", "001.txt": "a2-001"})

			jobArgs := "{}"
			if tc.unzipJob {
				jobArgs = `{"unzip": true}`
			}
			job, err := stStore.CreateJob(context.Background(), 100, "https://example.com/archives", false, jobArgs)
			if err != nil {
				t.Fatal(err)
			}

			state := newState(job, dest, extract, context.Background())
			if !tc.unzipJob {
				state.sess.setArchiveChoice("1", ChoiceExtract)
				state.sess.setArchiveChoice("2", ChoiceExtract)
			}
			state.finishDownload()

			mgr.uploadStage(state)

			mu.Lock()
			uploaded := append([]string(nil), got...)
			mu.Unlock()
			if !reflect.DeepEqual(uploaded, tc.want) {
				t.Fatalf("uploaded = %v, want %v", uploaded, tc.want)
			}

			entries, err := os.ReadDir(extract)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("expected extract subdirs cleaned up, remaining: %v", entries)
			}
		})
	}
}

func TestPipeline_ArchiveRenameAndLongNames(t *testing.T) {
	tempDir := t.TempDir()
	stStore, err := store.Open(context.Background(), filepath.Join(tempDir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer stStore.Close()

	cfg := &config.Config{
		DataDir:          tempDir,
		TGUploadDelayMin: 0,
		TGUploadDelayMax: 0,
	}
	_ = os.MkdirAll(cfg.DownloadsDir(), 0o755)

	var mu sync.Mutex
	var uploaded []tg.Upload
	mock := &mockTGClient{
		uploadFunc: func(ctx context.Context, chatID int64, u tg.Upload) (tg.MessageRef, error) {
			mu.Lock()
			uploaded = append(uploaded, u)
			mu.Unlock()
			return tg.MessageRef{ChatID: chatID, ID: 1}, nil
		},
	}

	lim := pacing.NewTelegramLimiter()
	lim.SetGaps(0, 0)
	mgr := NewManager(&Deps{Cfg: cfg, Store: stStore, TG: mock}, lim)

	dest := filepath.Join(tempDir, "dest")
	extract := filepath.Join(tempDir, "extract")
	_ = os.MkdirAll(dest, 0o755)
	_ = os.MkdirAll(extract, 0o755)

	longName := strings.Repeat("x", 270) + ".txt"
	a1 := filepath.Join(dest, "long.zip")
	createTestZipEntries(t, a1, map[string]string{longName: "long-content"})

	job, err := stStore.CreateJob(context.Background(), 100, "https://example.com/long.zip", false, `{"unzip": true}`)
	if err != nil {
		t.Fatal(err)
	}
	state := newState(job, dest, extract, context.Background())
	state.finishDownload()
	mgr.uploadStage(state)

	mu.Lock()
	got := append([]tg.Upload(nil), uploaded...)
	mu.Unlock()
	if len(got) != 1 || got[0].FileName != longName {
		t.Fatalf("expected long display name %q preserved, got %+v", longName, got)
	}

	dest2 := filepath.Join(tempDir, "dest2")
	extract2 := filepath.Join(tempDir, "extract2")
	_ = os.MkdirAll(dest2, 0o755)
	_ = os.MkdirAll(extract2, 0o755)
	a2 := filepath.Join(dest2, "ren.zip")
	createTestZipEntries(t, a2, map[string]string{"ep1.txt": "r1"})

	uploaded = nil
	job2, err := stStore.CreateJob(context.Background(), 100, "https://example.com/ren.zip", false, `{"unzip": true, "rename_names": ["CustomName.txt"]}`)
	if err != nil {
		t.Fatal(err)
	}
	state2 := newState(job2, dest2, extract2, context.Background())
	state2.finishDownload()
	mgr.uploadStage(state2)

	mu.Lock()
	got2 := append([]tg.Upload(nil), uploaded...)
	mu.Unlock()
	if len(got2) != 1 || got2[0].FileName != "CustomName.txt" {
		t.Fatalf("expected renamed file CustomName.txt, got %+v", got2)
	}
}
