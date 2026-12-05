package jobs

import (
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

type retryMockTG struct {
	tg.Client
	mu       sync.Mutex
	attempts map[string]int
	uploaded []string
	failFn   func(base string, attempt int) error
}

func (m *retryMockTG) Upload(_ context.Context, chatID int64, u tg.Upload) (tg.MessageRef, error) {
	base := filepath.Base(u.Path)
	m.mu.Lock()
	if m.attempts == nil {
		m.attempts = make(map[string]int)
	}
	m.attempts[base]++
	att := m.attempts[base]
	m.mu.Unlock()

	if m.failFn != nil {
		if err := m.failFn(base, att); err != nil {
			return tg.MessageRef{}, err
		}
	}

	m.mu.Lock()
	m.uploaded = append(m.uploaded, base)
	m.mu.Unlock()
	return tg.MessageRef{ChatID: chatID, ID: att}, nil
}

func (m *retryMockTG) attemptCount(base string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.attempts[base]
}

func newRetryTestManager(t *testing.T, mock tg.Client) (*Manager, *store.Store, string) {
	t.Helper()
	tempDir := t.TempDir()
	stStore, err := store.Open(context.Background(), filepath.Join(tempDir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stStore.Close() })

	cfg := &config.Config{
		DataDir:            tempDir,
		AlbumMaxTotalBytes: 64 * 1024 * 1024,
	}
	_ = os.MkdirAll(cfg.DownloadsDir(), 0o755)
	lim := pacing.NewTelegramLimiter()
	lim.SetGaps(0, 0)
	mgr := NewManager(&Deps{Cfg: cfg, Store: stStore, TG: mock}, lim)
	mgr.retryCooldown = 0
	mgr.up.serverBase = 0
	return mgr, stStore, tempDir
}

func TestUploadStage_TransientRetryPassRecovers(t *testing.T) {
	mock := &retryMockTG{
		failFn: func(base string, attempt int) error {
			if base == "01.txt" && attempt <= maxServerAttempts {
				return &tg.ServerError{Code: 500, Message: "No workers running"}
			}
			return nil
		},
	}
	mgr, stStore, tempDir := newRetryTestManager(t, mock)

	dest := filepath.Join(tempDir, "dest")
	_ = os.MkdirAll(dest, 0o755)
	for _, name := range []string{"01.txt", "02.txt", "03.txt"} {
		if err := os.WriteFile(filepath.Join(dest, name), []byte("data-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	job, err := stStore.CreateJob(context.Background(), 100, "https://example.com/list", false, "{}")
	if err != nil {
		t.Fatal(err)
	}
	st := newState(job, dest, filepath.Join(tempDir, "extract"), context.Background())
	st.finishDownload()

	mgr.uploadStage(st)

	sent, skipped := st.counts()
	if sent != 3 || skipped != 0 {
		t.Fatalf("got sent=%d skipped=%d, want sent=3 skipped=0", sent, skipped)
	}
	if mock.attemptCount("01.txt") != maxServerAttempts+1 {
		t.Fatalf("expected 01.txt attempts=%d, got %d", maxServerAttempts+1, mock.attemptCount("01.txt"))
	}

	wantOrder := []string{"02.txt", "03.txt", "01.txt"}
	mock.mu.Lock()
	gotOrder := append([]string(nil), mock.uploaded...)
	mock.mu.Unlock()
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("upload order = %v, want %v", gotOrder, wantOrder)
	}

	if left := fsutilListNames(t, dest); len(left) != 0 {
		t.Fatalf("expected all files deleted after retry recovery, remaining: %v", left)
	}

	sum := mgr.summary(st, sent, skipped)
	if !strings.Contains(sum, "Uploaded 3 file(s).") {
		t.Fatalf("unexpected summary header: %s", sum)
	}
	if strings.Contains(sum, "<b>Skipped</b>") {
		t.Fatalf("did not expect Skipped section in summary: %s", sum)
	}
	if !strings.Contains(sum, "Retried &amp; sent late (1)") || !strings.Contains(sum, "01.txt") {
		t.Fatalf("expected late retry note in summary, got: %s", sum)
	}
}

func TestUploadStage_TransientRetryPassKeepsPermanentSkipsAndUpdatesReason(t *testing.T) {
	mock := &retryMockTG{
		failFn: func(base string, attempt int) error {
			switch base {
			case "01.txt":
				return &tg.ServerError{Code: 500, Message: "RPC_CALL_FAIL"}
			case "02.txt":
				return &tg.BadRequestError{Message: "CHAT_ADMIN_REQUIRED"}
			default:
				return nil
			}
		},
	}
	mgr, stStore, tempDir := newRetryTestManager(t, mock)

	dest := filepath.Join(tempDir, "dest")
	_ = os.MkdirAll(dest, 0o755)
	for _, name := range []string{"01.txt", "02.txt", "03.txt"} {
		if err := os.WriteFile(filepath.Join(dest, name), []byte("data-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	job, err := stStore.CreateJob(context.Background(), 100, "https://example.com/list", false, "{}")
	if err != nil {
		t.Fatal(err)
	}
	st := newState(job, dest, filepath.Join(tempDir, "extract"), context.Background())
	st.finishDownload()

	mgr.uploadStage(st)

	sent, skipped := st.counts()
	if sent != 1 || skipped != 2 {
		t.Fatalf("got sent=%d skipped=%d, want sent=1 skipped=2", sent, skipped)
	}
	if mock.attemptCount("01.txt") != maxServerAttempts+1 {
		t.Fatalf("expected 01.txt attempts=%d, got %d", maxServerAttempts+1, mock.attemptCount("01.txt"))
	}
	if mock.attemptCount("02.txt") != 1 {
		t.Fatalf("expected non-transient 02.txt not retried (1 attempt), got %d", mock.attemptCount("02.txt"))
	}

	skips := st.skips()
	wantReason := "Telegram server error (retried 6 times): RPC_CALL_FAIL"
	if skips[0].Name != "01.txt" || skips[0].Reason != wantReason {
		t.Fatalf("skip[0] = %+v, want reason %q", skips[0], wantReason)
	}
	if skips[1].Name != "02.txt" || !strings.Contains(skips[1].Reason, "CHAT_ADMIN_REQUIRED") {
		t.Fatalf("skip[1] = %+v, want CHAT_ADMIN_REQUIRED", skips[1])
	}

	sum := mgr.summary(st, sent, skipped)
	if !strings.Contains(sum, "Uploaded 1 file(s). Skipped 2.") {
		t.Fatalf("unexpected summary counts: %s", sum)
	}
	if !strings.Contains(sum, wantReason) {
		t.Fatalf("expected updated retry skip reason in summary, got: %s", sum)
	}
}

func TestUploadStage_TransientRetryPassNaturalOrder(t *testing.T) {
	mock := &retryMockTG{
		failFn: func(base string, attempt int) error {
			if (base == "10.txt" || base == "2.txt") && attempt <= maxServerAttempts {
				return &tg.ServerError{Code: 500, Message: "No workers running"}
			}
			return nil
		},
	}
	mgr, stStore, tempDir := newRetryTestManager(t, mock)

	dest := filepath.Join(tempDir, "dest")
	_ = os.MkdirAll(dest, 0o755)
	for _, name := range []string{"1.txt", "2.txt", "10.txt"} {
		if err := os.WriteFile(filepath.Join(dest, name), []byte("data-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	job, err := stStore.CreateJob(context.Background(), 100, "https://example.com/list", false, "{}")
	if err != nil {
		t.Fatal(err)
	}
	st := newState(job, dest, filepath.Join(tempDir, "extract"), context.Background())
	st.finishDownload()

	mgr.uploadStage(st)

	wantOrder := []string{"1.txt", "2.txt", "10.txt"}
	mock.mu.Lock()
	gotOrder := append([]string(nil), mock.uploaded...)
	mock.mu.Unlock()
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("upload order = %v, want %v", gotOrder, wantOrder)
	}
}
