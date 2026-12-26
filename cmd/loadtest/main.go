package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/diskgov"
	"github.com/burhanverse/tgdl/internal/fsutil"
	"github.com/burhanverse/tgdl/internal/jobs"
	"github.com/burhanverse/tgdl/internal/pacing"
	"github.com/burhanverse/tgdl/internal/store"
	"github.com/burhanverse/tgdl/internal/tg"
	"github.com/gotd/td/telegram/uploader"
	gotdtg "github.com/gotd/td/tg"
)

type discardUploaderClient struct{}

func (discardUploaderClient) UploadSaveFilePart(_ context.Context, _ *gotdtg.UploadSaveFilePartRequest) (bool, error) {
	return true, nil
}

func (discardUploaderClient) UploadSaveBigFilePart(_ context.Context, _ *gotdtg.UploadSaveBigFilePartRequest) (bool, error) {
	return true, nil
}

func main() {
	govMode := flag.Bool("governor", false, "run disk-governor tight-disk streaming simulation")
	flag.Parse()

	if *govMode {
		if err := runGovernorLoadtest(); err != nil {
			fmt.Fprintf(os.Stderr, "FAIL: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if flag.NArg() < 1 {
		fmt.Fprintf(os.Stderr, "usage: %s [-governor] <file-to-upload>\n", os.Args[0])
		os.Exit(1)
	}
	filePath := flag.Arg(0)

	up := uploader.NewUploader(discardUploaderClient{}).
		WithPartSize(512 * 1024).
		WithThreads(12)
	if _, err := up.FromPath(context.Background(), filePath); err != nil {
		fmt.Fprintf(os.Stderr, "stream failed: %v\n", err)
		os.Exit(1)
	}

	vmHWMKB := getVmHWMKB()
	fmt.Printf("Peak RSS (VmHWM): %d KiB (%.2f MiB)\n", vmHWMKB, float64(vmHWMKB)/1024)

	const maxKB = 200 * 1024
	if vmHWMKB > maxKB {
		fmt.Fprintf(os.Stderr, "FAIL: peak RSS %d KiB exceeded 200 MiB limit (%d KiB)\n", vmHWMKB, maxKB)
		os.Exit(1)
	}
	fmt.Println("SUCCESS: streaming upload peak RSS within limits.")
}

func getVmHWMKB() int64 {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "VmHWM:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				val, _ := strconv.ParseInt(fields[1], 10, 64)
				return val
			}
		}
	}
	return 0
}

type loadtestTG struct {
	tg.Client
	mu       sync.Mutex
	uploaded int
	delay    time.Duration
}

func (m *loadtestTG) Send(_ context.Context, chatID int64, _ string, _ tg.SendOpts) (tg.MessageRef, error) {
	return tg.MessageRef{ChatID: chatID, ID: 1}, nil
}

func (m *loadtestTG) Edit(_ context.Context, _ tg.MessageRef, _ string, _ tg.SendOpts) error {
	return nil
}

func (m *loadtestTG) Delete(_ context.Context, _ tg.MessageRef) error { return nil }
func (m *loadtestTG) Pin(_ context.Context, _ tg.MessageRef) error    { return nil }
func (m *loadtestTG) Unpin(_ context.Context, _ tg.MessageRef) error  { return nil }

func (m *loadtestTG) Upload(ctx context.Context, chatID int64, u tg.Upload) (tg.MessageRef, error) {
	f, err := os.Open(u.Path)
	if err == nil {
		buf := make([]byte, 512*1024)
		_, _ = io.CopyBuffer(io.Discard, f, buf)
		_ = f.Close()
	}
	if m.delay > 0 {
		if err := pacing.Sleep(ctx, m.delay); err != nil {
			return tg.MessageRef{}, err
		}
	}
	m.mu.Lock()
	m.uploaded++
	m.mu.Unlock()
	return tg.MessageRef{ChatID: chatID, ID: 1}, nil
}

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

func runGovernorLoadtest() error {
	tmp, err := os.MkdirTemp("", "tgdl-gov-loadtest-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	const (
		totalDisk = 160 * diskgov.MiB
		floor     = 32 * diskgov.MiB
		fileCount = 24
		fileSize  = 10 * diskgov.MiB
	)

	payload := bytes.Repeat([]byte("G"), int(fileSize))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	var urls []string
	for i := 1; i <= fileCount; i++ {
		urls = append(urls, fmt.Sprintf("%s/file_%02d.bin", srv.URL, i))
	}
	rawURLs, _ := json.Marshal(urls)

	cfg := &config.Config{
		DataDir:            tmp,
		AllowPrivateURLs:   true,
		MinFreeDiskBytes:   floor,
		AlbumMaxTotalBytes: 64 * 1024 * 1024,
	}
	if err := os.MkdirAll(cfg.DownloadsDir(), 0o755); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	st, err := store.Open(ctx, filepath.Join(tmp, "state.sqlite3"))
	if err != nil {
		return err
	}
	defer st.Close()

	mock := &loadtestTG{delay: 50 * time.Millisecond}
	lim := pacing.NewTelegramLimiter()
	lim.SetGaps(0, 0)
	lim.SetWindow(0, 0)
	mgr := jobs.NewManager(&jobs.Deps{Cfg: cfg, Store: st, TG: mock}, lim)
	mgr.SetTiming(10*time.Millisecond, 15*time.Millisecond)

	gov := diskgov.NewGovernor(diskgov.Options{
		DownloadsDir: cfg.DownloadsDir(),
		FloorFunc:    func() int64 { return cfg.MinFreeDiskBytes },
		ProbeFunc: func(string) (fsutil.DiskStats, error) {
			used := sumDirBytes(cfg.DownloadsDir())
			free := totalDisk - used
			if free < 0 {
				free = 0
			}
			return fsutil.DiskStats{Total: uint64(totalDisk), Free: uint64(free)}, nil
		},
		FastTickOverride: 10 * time.Millisecond,
		WalkTickOverride: 20 * time.Millisecond,
	})
	gov.ProbeAndCalibrate()
	mgr.SetGovernor(gov)

	if err := mgr.Start(ctx); err != nil {
		return err
	}
	defer mgr.Stop()

	job, err := st.CreateJob(ctx, 1, string(rawURLs), false, "{}")
	if err != nil {
		return err
	}
	mgr.Add(job.ID)

	for {
		j, err := st.GetJob(ctx, job.ID)
		if err != nil {
			return err
		}
		if j.Status.IsTerminal() {
			if j.Status != store.StatusDone {
				return fmt.Errorf("job ended with status %s: %s", j.Status, j.Error)
			}
			break
		}
		if err := pacing.Sleep(ctx, 25*time.Millisecond); err != nil {
			return err
		}
	}

	stats := gov.Stats()
	vmHWMKB := getVmHWMKB()
	fmt.Printf("Peak RSS (VmHWM): %d KiB (%.2f MiB)\n", vmHWMKB, float64(vmHWMKB)/1024)
	fmt.Printf("Minimum free space reached: %d bytes (%.2f MiB), floor: %d bytes (%.2f MiB)\n",
		stats.MinFreeBytes, float64(stats.MinFreeBytes)/float64(diskgov.MiB),
		floor, float64(floor)/float64(diskgov.MiB))
	fmt.Printf("Pause episodes: %d\n", stats.PauseEpisodes)
	fmt.Printf("Total pause time: %v\n", stats.TotalPauseDuration)
	fmt.Printf("Uploaded files: %d\n", mock.uploaded)

	const maxKB = 200 * 1024
	if vmHWMKB > maxKB {
		return fmt.Errorf("peak RSS %d KiB exceeded 200 MiB limit (%d KiB)", vmHWMKB, maxKB)
	}
	if stats.MinFreeBytes < floor {
		return fmt.Errorf("minimum free space %d fell below floor %d", stats.MinFreeBytes, floor)
	}
	if stats.PauseEpisodes == 0 {
		return fmt.Errorf("expected at least 1 pause episode on tight disk")
	}
	fmt.Println("SUCCESS: disk governor loadtest within RSS and disk floor limits.")
	return nil
}
