package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/diskgov"
	"github.com/burhanverse/tgdl/internal/dl"
	"github.com/burhanverse/tgdl/internal/fsutil"
	"github.com/burhanverse/tgdl/internal/pacing"
	"github.com/burhanverse/tgdl/internal/store"
	"github.com/burhanverse/tgdl/internal/tg"
)

func sumDirBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

type govFakeTG struct {
	tg.Client
	mu       sync.Mutex
	uploaded []string
	delay    time.Duration
	dlCalls  atomic.Int32
}

func (m *govFakeTG) Send(_ context.Context, chatID int64, _ string, _ tg.SendOpts) (tg.MessageRef, error) {
	return tg.MessageRef{ChatID: chatID, ID: 100}, nil
}

func (m *govFakeTG) Edit(_ context.Context, _ tg.MessageRef, _ string, _ tg.SendOpts) error {
	return nil
}

func (m *govFakeTG) Delete(_ context.Context, _ tg.MessageRef) error { return nil }
func (m *govFakeTG) Pin(_ context.Context, _ tg.MessageRef) error    { return nil }
func (m *govFakeTG) Unpin(_ context.Context, _ tg.MessageRef) error  { return nil }

func (m *govFakeTG) Download(_ context.Context, _ tg.FileRef, _ string, _ tg.ProgressFunc) (string, error) {
	m.dlCalls.Add(1)
	return "", fmt.Errorf("unexpected Download call")
}

func (m *govFakeTG) Upload(ctx context.Context, chatID int64, u tg.Upload) (tg.MessageRef, error) {
	if m.delay > 0 {
		if err := pacing.Sleep(ctx, m.delay); err != nil {
			return tg.MessageRef{}, err
		}
	}
	m.mu.Lock()
	m.uploaded = append(m.uploaded, filepath.Base(u.Path))
	m.mu.Unlock()
	return tg.MessageRef{ChatID: chatID, ID: 1}, nil
}

type fakeStreamSource struct {
	files     int
	sizeBytes int64
	chunkSize int
}

func (s *fakeStreamSource) Name() string        { return "fake-stream" }
func (s *fakeStreamSource) Match(*Request) bool { return true }
func (s *fakeStreamSource) Fetch(ctx context.Context, r *Request) dl.Result {
	chunk := make([]byte, s.chunkSize)
	var out []string
	for i := 1; i <= s.files; i++ {
		if ctx.Err() != nil {
			return fail("cancelled")
		}
		name := fmt.Sprintf("file_%02d.bin", i)
		p := filepath.Join(r.Dest, name)
		part := p + ".part"
		f, err := os.Create(part)
		if err != nil {
			return fail("%v", err)
		}
		var written int64
		for written < s.sizeBytes {
			if r.Gate != nil {
				if err := r.Gate.Wait(ctx); err != nil {
					_ = f.Close()
					_ = os.Remove(part)
					return fail("cancelled")
				}
			}
			n := int(min(int64(len(chunk)), s.sizeBytes-written))
			if _, err := f.Write(chunk[:n]); err != nil {
				_ = f.Close()
				_ = os.Remove(part)
				return fail("%v", err)
			}
			if r.Gate != nil {
				r.Gate.RecordDownloaded(int64(n))
			}
			written += int64(n)
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(part)
			return fail("%v", err)
		}
		if err := os.Rename(part, p); err != nil {
			return fail("%v", err)
		}
		out = append(out, p)
	}
	return dl.Result{OK: true, Files: out}
}

func newTestGovManager(t *testing.T, cfg *config.Config, mock tg.Client, totalBytes int64) (*Manager, *store.Store, *diskgov.Governor) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(cfg.DataDir, "state.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	lim := pacing.NewTelegramLimiter()
	lim.SetGaps(0, 0)
	lim.SetWindow(0, 0)
	mgr := NewManager(&Deps{Cfg: cfg, Store: st, TG: mock}, lim)
	mgr.SetTiming(10*time.Millisecond, 15*time.Millisecond)

	gov := diskgov.NewGovernor(diskgov.Options{
		DownloadsDir: cfg.DownloadsDir(),
		FloorFunc:    func() int64 { return cfg.MinFreeDiskBytes },
		CapFunc: func() int64 {
			if cfg.HasMaxTotalDownloads {
				return cfg.MaxTotalDownloadsB
			}
			return 0
		},
		SpeedLimitFunc: func() int64 {
			return pacing.ParseSpeedLimit(cfg.GlobalSpeedLimit)
		},
		ProbeFunc: func(string) (fsutil.DiskStats, error) {
			used := sumDirBytes(cfg.DownloadsDir())
			free := totalBytes - used
			if free < 0 {
				free = 0
			}
			return fsutil.DiskStats{Total: uint64(totalBytes), Free: uint64(free)}, nil
		},
		FastTickOverride: 10 * time.Millisecond,
		WalkTickOverride: 20 * time.Millisecond,
	})
	gov.ProbeAndCalibrate()
	mgr.SetGovernor(gov)
	return mgr, st, gov
}

func TestDiskGovernor_SimulatedPipelineCompletesWithoutBreachingFloor(t *testing.T) {
	tmp := t.TempDir()
	floor := 20 * diskgov.MiB
	totalDisk := 100 * diskgov.MiB

	cfg := &config.Config{
		DataDir:            tmp,
		MinFreeDiskBytes:   floor,
		AlbumMaxTotalBytes: 64 * 1024 * 1024,
	}
	_ = os.MkdirAll(cfg.DownloadsDir(), 0o755)

	mock := &govFakeTG{delay: 25 * time.Millisecond}
	mgr, st, gov := newTestGovManager(t, cfg, mock, totalDisk)
	mgr.sources = []Source{&fakeStreamSource{files: 20, sizeBytes: 4 * diskgov.MiB, chunkSize: 512 * 1024}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	job, err := st.CreateJob(ctx, 100, "https://example.com/stream", false, "{}")
	if err != nil {
		t.Fatal(err)
	}
	mgr.run(job.ID)

	gotJob, err := st.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotJob.Status != store.StatusDone {
		t.Fatalf("expected StatusDone, got %s (err: %s)", gotJob.Status, gotJob.Error)
	}
	if gotJob.SentFiles != 20 {
		t.Fatalf("expected 20 sent files, got %d", gotJob.SentFiles)
	}

	mock.mu.Lock()
	uploaded := append([]string(nil), mock.uploaded...)
	mock.mu.Unlock()
	if len(uploaded) != 20 {
		t.Fatalf("expected 20 uploaded filenames, got %d", len(uploaded))
	}
	for i := 1; i <= 20; i++ {
		want := fmt.Sprintf("file_%02d.bin", i)
		if uploaded[i-1] != want {
			t.Fatalf("order mismatch at %d: got %s, want %s", i-1, uploaded[i-1], want)
		}
	}

	stats := gov.Stats()
	if stats.MinFreeBytes < floor {
		t.Errorf("free space breached floor: minFree=%d < floor=%d", stats.MinFreeBytes, floor)
	}
	if stats.PauseEpisodes < 1 {
		t.Errorf("expected at least 1 pause episode, got %d", stats.PauseEpisodes)
	}
}

func TestDiskGovernor_MaxTotalDownloadsCapOnDiskNotCumulative(t *testing.T) {
	payload := bytes.Repeat([]byte("A"), 2*int(diskgov.MiB))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	var urls []string
	for i := 1; i <= 12; i++ {
		urls = append(urls, fmt.Sprintf("%s/part_%02d.bin", srv.URL, i))
	}
	rawURLs, _ := json.Marshal(urls)

	tmp := t.TempDir()
	cfg := &config.Config{
		DataDir:              tmp,
		AllowPrivateURLs:     true,
		MinFreeDiskBytes:     10 * diskgov.MiB,
		MaxTotalDownloadsB:   8 * diskgov.MiB,
		HasMaxTotalDownloads: true,
		AlbumMaxTotalBytes:   64 * 1024 * 1024,
	}
	_ = os.MkdirAll(cfg.DownloadsDir(), 0o755)

	mock := &govFakeTG{delay: 10 * time.Millisecond}
	mgr, st, _ := newTestGovManager(t, cfg, mock, 200*diskgov.MiB)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	job, err := st.CreateJob(ctx, 101, string(rawURLs), false, "{}")
	if err != nil {
		t.Fatal(err)
	}
	mgr.run(job.ID)

	gotJob, err := st.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotJob.Status != store.StatusDone {
		t.Fatalf("expected StatusDone despite 24MiB > 8MiB cap, got %s (err: %s)", gotJob.Status, gotJob.Error)
	}
	if gotJob.SentFiles != 12 {
		t.Fatalf("expected 12 sent files, got %d", gotJob.SentFiles)
	}
}

func TestDiskGovernor_TwoConcurrentJobsFairness(t *testing.T) {
	tmp := t.TempDir()
	floor := 20 * diskgov.MiB
	totalDisk := 100 * diskgov.MiB

	cfg := &config.Config{
		DataDir:            tmp,
		MinFreeDiskBytes:   floor,
		MaxConcurrentDL:    2,
		MaxConcurrentUL:    2,
		AlbumMaxTotalBytes: 64 * 1024 * 1024,
	}
	_ = os.MkdirAll(cfg.DownloadsDir(), 0o755)

	mock := &govFakeTG{delay: 20 * time.Millisecond}
	mgr, st, gov := newTestGovManager(t, cfg, mock, totalDisk)
	mgr.sources = []Source{&fakeStreamSource{files: 10, sizeBytes: 4 * diskgov.MiB, chunkSize: 512 * 1024}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	j1, err := st.CreateJob(ctx, 201, "https://example.com/a", false, "{}")
	if err != nil {
		t.Fatal(err)
	}
	j2, err := st.CreateJob(ctx, 202, "https://example.com/b", false, "{}")
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); mgr.run(j1.ID) }()
	go func() { defer wg.Done(); mgr.run(j2.ID) }()
	wg.Wait()

	for _, id := range []string{j1.ID, j2.ID} {
		got, err := st.GetJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != store.StatusDone {
			t.Fatalf("job %s failed: %s (%s)", id, got.Status, got.Error)
		}
	}
	if stats := gov.Stats(); stats.MinFreeBytes < floor {
		t.Errorf("concurrent jobs breached floor: minFree=%d < floor=%d", stats.MinFreeBytes, floor)
	}
}

func TestDiskGovernor_FreeBelowFloorAtStartupFailsFast(t *testing.T) {
	tmp := t.TempDir()
	floor := 20 * diskgov.MiB
	totalDisk := 10 * diskgov.MiB

	cfg := &config.Config{
		DataDir:          tmp,
		MinFreeDiskBytes: floor,
	}
	_ = os.MkdirAll(cfg.DownloadsDir(), 0o755)

	mock := &govFakeTG{}
	mgr, st, gov := newTestGovManager(t, cfg, mock, totalDisk)
	mgr.sources = []Source{&fakeStreamSource{files: 1, sizeBytes: 1 * diskgov.MiB, chunkSize: 512 * 1024}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	job, err := st.CreateJob(ctx, 300, "https://example.com/fail", false, "{}")
	if err != nil {
		t.Fatal(err)
	}
	mgr.run(job.ID)

	got, err := st.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.StatusFailed {
		t.Fatalf("expected StatusFailed, got %s", got.Status)
	}
	if !strings.Contains(got.Error, "insufficient free disk space before download") {
		t.Errorf("unexpected error message: %q", got.Error)
	}
	if gov.Stats().PauseEpisodes != 0 {
		t.Errorf("expected 0 pause episodes when starting below floor, got %d", gov.Stats().PauseEpisodes)
	}
}

func TestDiskGovernor_UnzipPreflightFailsEarly(t *testing.T) {
	tmp := t.TempDir()
	cfg := &config.Config{
		DataDir:          tmp,
		MinFreeDiskBytes: 20 * diskgov.MiB,
	}
	_ = os.MkdirAll(cfg.DownloadsDir(), 0o755)

	mock := &govFakeTG{}
	mgr, st, _ := newTestGovManager(t, cfg, mock, 100*diskgov.MiB)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	argsJSON, _ := json.Marshal(dl.Args{
		Unzip:  true,
		TGFile: &dl.TGFile{FileID: "f1", Name: "huge.zip", Size: 90 * diskgov.MiB},
	})
	job, err := st.CreateJob(ctx, 400, "unzip:f1", false, string(argsJSON))
	if err != nil {
		t.Fatal(err)
	}
	mgr.run(job.ID)

	got, err := st.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.StatusFailed {
		t.Fatalf("expected StatusFailed, got %s", got.Status)
	}
	if mock.dlCalls.Load() != 0 {
		t.Errorf("expected 0 TG.Download calls on preflight failure, got %d", mock.dlCalls.Load())
	}
}
