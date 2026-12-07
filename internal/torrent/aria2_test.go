package torrent

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/burhanverse/tgdl/internal/diskgov"
)

func newMockAria(t *testing.T, handler http.HandlerFunc) (*Aria2, *httptest.Server) {
	t.Helper()
	ts := httptest.NewServer(handler)
	port := ts.Listener.Addr().(*net.TCPAddr).Port
	aria := &Aria2{
		client: ts.Client(),
		port:   port,
		cmd:    &exec.Cmd{},
		exited: make(chan struct{}),
	}
	return aria, ts
}

func TestAria2_TellStatus(t *testing.T) {
	aria, ts := newMockAria(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "aria2.tellStatus" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      "tgdl",
				"result": map[string]any{
					"gid":             "gid999",
					"status":          "active",
					"completedLength": "500",
					"totalLength":     "1000",
					"downloadSpeed":   "250",
					"bittorrent": map[string]any{
						"info": map[string]string{
							"name": "sample_video.mp4",
						},
					},
					"files": []map[string]any{
						{
							"path": "/tmp/sample_video.mp4",
						},
					},
				},
			})
			return
		}
		http.Error(w, "unknown method", http.StatusBadRequest)
	})
	defer ts.Close()

	st, err := aria.TellStatus(context.Background(), "gid999")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.GID != "gid999" || st.Name != "sample_video.mp4" || st.Status != "active" {
		t.Errorf("unexpected status: %+v", st)
	}
	if st.CompletedLength != 500 || st.TotalLength != 1000 || st.DownloadSpeed != 250 {
		t.Errorf("unexpected metrics: %+v", st)
	}
}

func TestAria2_HandleKill(t *testing.T) {
	killed := false
	aria, ts := newMockAria(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "aria2.forceRemove" {
			killed = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      "tgdl",
				"result":  "OK",
			})
			return
		}
		http.Error(w, "unknown method", http.StatusBadRequest)
	})
	defer ts.Close()

	h := &Handle{a: aria, gid: "gidKillTest"}
	h.Kill()
	if !killed {
		t.Error("expected aria2.forceRemove to be called on Kill")
	}
}

func TestAria2_ErrorResponse(t *testing.T) {
	aria, ts := newMockAria(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      "tgdl",
			"error": map[string]any{
				"code":    1,
				"message": "GID not found",
			},
		})
	})
	defer ts.Close()

	if _, err := aria.TellStatus(context.Background(), "invalid_gid"); err == nil {
		t.Fatal("expected error, got nil")
	}
}

type fakeAriaGate struct {
	mode     atomic.Int32
	throttle atomic.Int64
	prefErr  error
	waitAll  bool
}

func (g *fakeAriaGate) Wait(context.Context) error       { return nil }
func (g *fakeAriaGate) ThrottleRate() int64              { return g.throttle.Load() }
func (g *fakeAriaGate) CheckIncoming(int64) error        { return nil }
func (g *fakeAriaGate) CheckPreflight(int64, bool) error { return g.prefErr }
func (g *fakeAriaGate) CheckHardFloor() error            { return nil }
func (g *fakeAriaGate) RecordDownloaded(int64)           {}
func (g *fakeAriaGate) Mode() diskgov.Mode               { return diskgov.Mode(g.mode.Load()) }
func (g *fakeAriaGate) MaxPause(bool) time.Duration      { return 10 * time.Second }
func (g *fakeAriaGate) IsWaitAll() bool                  { return g.waitAll }

func TestTorrentTotalSize(t *testing.T) {
	single := []byte("d4:infod6:lengthi1048576e4:name8:test.isoe")
	if got := TorrentTotalSize(single, ""); got != 1048576 {
		t.Errorf("single file size = %d, want 1048576", got)
	}

	multi := []byte("d4:infod5:filesld6:lengthi100e4:pathl5:a.txteed6:lengthi200e4:pathl5:b.txteed6:lengthi300e4:pathl5:c.txteee4:name3:diree")
	if got := TorrentTotalSize(multi, ""); got != 600 {
		t.Errorf("multi file total = %d, want 600", got)
	}
	if got := TorrentTotalSize(multi, "1,3"); got != 400 {
		t.Errorf("multi file select 1,3 = %d, want 400", got)
	}
	if got := TorrentTotalSize(multi, "2-3"); got != 500 {
		t.Errorf("multi file select 2-3 = %d, want 500", got)
	}
}

func TestAria2_TorrentPreflightFailsEarly(t *testing.T) {
	added := false
	aria, ts := newMockAria(t, func(w http.ResponseWriter, r *http.Request) {
		added = true
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": "tgdl", "result": "gid1"})
	})
	defer ts.Close()

	dir := t.TempDir()
	torPath := filepath.Join(dir, "big.torrent")
	if err := os.WriteFile(torPath, []byte("d4:infod6:lengthi5368709120e4:name7:big.isoe"), 0o644); err != nil {
		t.Fatal(err)
	}

	gate := &fakeAriaGate{
		prefErr: diskgov.ErrPreflightFailed,
		waitAll: true,
	}
	res := aria.DownloadWithGate(context.Background(), "torrent:"+torPath, dir, nil, nil, gate, true)
	if res.OK {
		t.Fatal("expected preflight failure")
	}
	if added {
		t.Fatal("expected aria2.addTorrent NOT to be called on preflight failure")
	}
	if !strings.Contains(res.ErrorTail, diskgov.ErrPreflightFailed.Error()) {
		t.Errorf("unexpected error tail: %q", res.ErrorTail)
	}
}

func TestAria2_PauseUnpauseAndCleanupOnCancel(t *testing.T) {
	var mu sync.Mutex
	var methods []string

	aria, ts := newMockAria(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		methods = append(methods, req.Method)
		mu.Unlock()

		switch req.Method {
		case "aria2.addUri":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": "tgdl", "result": "gid123"})
		case "aria2.tellStatus":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      "tgdl",
				"result": map[string]any{
					"gid":             "gid123",
					"status":          "active",
					"completedLength": "100",
					"totalLength":     "1000",
					"downloadSpeed":   "50",
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": "tgdl", "result": "OK"})
		}
	})
	defer ts.Close()

	gate := &fakeAriaGate{}
	gate.mode.Store(int32(diskgov.ModePause))

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(2300 * time.Millisecond)
		cancel()
	}()

	_ = aria.DownloadWithGate(ctx, "https://example.com/file.bin", t.TempDir(), nil, nil, gate, false)

	mu.Lock()
	defer mu.Unlock()
	sawPause := false
	sawUnpause := false
	for _, m := range methods {
		if m == "aria2.pause" {
			sawPause = true
		}
		if m == "aria2.unpause" {
			sawUnpause = true
		}
	}
	if !sawPause {
		t.Errorf("expected aria2.pause to be called, got %v", methods)
	}
	if !sawUnpause {
		t.Errorf("expected aria2.unpause to be called on exit, got %v", methods)
	}
}
