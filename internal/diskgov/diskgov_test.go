package diskgov

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/burhanverse/tgdl/internal/fsutil"
)

func fracBytes(b int64, f float64) int64 {
	return int64(float64(b) * f)
}

func TestCalibrate(t *testing.T) {
	defaultFloor := 2 * GiB

	cases := []struct {
		name         string
		probe        DiskProbe
		floor        int64
		cap          int64
		wantPause    int64
		wantResume   int64
		wantBand     int64
		wantPoll     time.Duration
		wantTiny     bool
		wantFallback bool
	}{
		{
			name:       "20GB_disk",
			probe:      DiskProbe{TotalBytes: 20 * GiB, FreeBytes: 18 * GiB},
			floor:      defaultFloor,
			wantPause:  fracBytes(18*GiB, PauseUsableFrac),
			wantResume: fracBytes(18*GiB, PauseUsableFrac) + fracBytes(18*GiB, HysteresisUsableFrac),
			wantBand:   fracBytes(18*GiB, PauseUsableFrac),
			wantPoll:   SmallDiskPollInterval,
		},
		{
			name:       "500GB_disk",
			probe:      DiskProbe{TotalBytes: 500 * GiB, FreeBytes: 400 * GiB},
			floor:      defaultFloor,
			wantPause:  PauseMarginMax,
			wantResume: PauseMarginMax + HysteresisMax,
			wantBand:   PauseMarginMax,
			wantPoll:   LargeDiskPollInterval,
		},
		{
			name:       "2TB_disk",
			probe:      DiskProbe{TotalBytes: 2048 * GiB, FreeBytes: 1500 * GiB},
			floor:      defaultFloor,
			wantPause:  PauseMarginMax,
			wantResume: PauseMarginMax + HysteresisMax,
			wantBand:   PauseMarginMax,
			wantPoll:   LargeDiskPollInterval,
		},
		{
			name:       "tiny_disk_3GB_with_2GB_floor",
			probe:      DiskProbe{TotalBytes: 3 * GiB, FreeBytes: 2500 * MiB},
			floor:      defaultFloor,
			wantPause:  256 * MiB,
			wantResume: fracBytes(1*GiB, TinyResumeFrac),
			wantBand:   256 * MiB,
			wantPoll:   SmallDiskPollInterval,
			wantTiny:   true,
		},
		{
			name:         "probe_failure_fallback",
			probe:        DiskProbe{Err: errors.New("statfs failed")},
			floor:        defaultFloor,
			wantPause:    FallbackPauseMargin,
			wantResume:   FallbackResumeMargin,
			wantBand:     FallbackThrottleBand,
			wantPoll:     MediumDiskPollInterval,
			wantFallback: true,
		},
		{
			name:       "cap_smaller_than_usable",
			probe:      DiskProbe{TotalBytes: 500 * GiB, FreeBytes: 400 * GiB},
			floor:      defaultFloor,
			cap:        4 * GiB,
			wantPause:  PauseMarginMax,
			wantResume: PauseMarginMax + HysteresisMax,
			wantBand:   PauseMarginMax,
			wantPoll:   LargeDiskPollInterval,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := Calibrate(tc.probe, tc.floor, tc.cap)
			if p.PauseMargin != tc.wantPause {
				t.Errorf("PauseMargin = %d, want %d", p.PauseMargin, tc.wantPause)
			}
			if p.ResumeMargin != tc.wantResume {
				t.Errorf("ResumeMargin = %d, want %d", p.ResumeMargin, tc.wantResume)
			}
			if p.ThrottleBand != tc.wantBand {
				t.Errorf("ThrottleBand = %d, want %d", p.ThrottleBand, tc.wantBand)
			}
			if p.PollInterval != tc.wantPoll {
				t.Errorf("PollInterval = %v, want %v", p.PollInterval, tc.wantPoll)
			}
			if p.DegradedTinyDisk != tc.wantTiny {
				t.Errorf("DegradedTinyDisk = %v, want %v", p.DegradedTinyDisk, tc.wantTiny)
			}
			if p.Fallback != tc.wantFallback {
				t.Errorf("Fallback = %v, want %v", p.Fallback, tc.wantFallback)
			}
			if tc.cap > 0 {
				if p.CapPauseMargin <= 0 || p.CapResumeMargin <= p.CapPauseMargin {
					t.Errorf("invalid cap margins: pause=%d resume=%d", p.CapPauseMargin, p.CapResumeMargin)
				}
			}
		})
	}
}

func TestCalibrate_PopulatedDownloadsDir(t *testing.T) {
	dir := t.TempDir()
	orphan := filepath.Join(dir, "job_old")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "leftover.bin"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	gov := NewGovernor(Options{
		DownloadsDir: dir,
		FloorFunc:    func() int64 { return 1 * GiB },
		ProbeFunc: func(string) (fsutil.DiskStats, error) {
			return fsutil.DiskStats{Total: 20 * uint64(GiB), Free: 10 * uint64(GiB)}, nil
		},
	})
	gov.ProbeAndCalibrate()
	st := gov.Status()
	if st.BacklogBytes != 4096 {
		t.Fatalf("expected initial backlog 4096, got %d", st.BacklogBytes)
	}
}

func TestDecide(t *testing.T) {
	pol := Calibrate(DiskProbe{TotalBytes: 20 * GiB, FreeBytes: 18 * GiB}, 2*GiB, 0)

	cases := []struct {
		name       string
		in         DecideInput
		wantMode   Mode
		wantHard   bool
		wantSkip   bool
		checkThrot func(t *testing.T, rate int64)
	}{
		{
			name: "above_throttle_runs",
			in: DecideInput{
				Policy:           pol,
				CurrentMode:      ModeRun,
				FreeBytes:        pol.FloorBytes + pol.PauseMargin + pol.ThrottleBand + 100*MiB,
				BacklogBytes:     1 * GiB,
				DrainableBacklog: 1 * GiB,
				UploaderActive:   true,
			},
			wantMode: ModeRun,
		},
		{
			name: "in_throttle_band_throttles",
			in: DecideInput{
				Policy:           pol,
				CurrentMode:      ModeRun,
				FreeBytes:        pol.FloorBytes + pol.PauseMargin + pol.ThrottleBand/2,
				BacklogBytes:     1 * GiB,
				DrainableBacklog: 1 * GiB,
				UploaderActive:   true,
				DownloadRateBps:  20 * float64(MiB),
				UploadDrainBps:   2 * float64(MiB),
				MaxSpeedBps:      20 * MiB,
			},
			wantMode: ModeThrottle,
			checkThrot: func(t *testing.T, rate int64) {
				if rate <= 2*MiB || rate >= 20*MiB {
					t.Errorf("expected proportional throttle rate between 2MiB and 20MiB, got %d", rate)
				}
			},
		},
		{
			name: "drain_faster_than_download_exempt_from_throttle",
			in: DecideInput{
				Policy:           pol,
				CurrentMode:      ModeRun,
				FreeBytes:        pol.FloorBytes + pol.PauseMargin + pol.ThrottleBand/2,
				BacklogBytes:     1 * GiB,
				DrainableBacklog: 1 * GiB,
				UploaderActive:   true,
				DownloadRateBps:  5 * float64(MiB),
				UploadDrainBps:   8 * float64(MiB),
			},
			wantMode: ModeRun,
		},
		{
			name: "below_pause_margin_pauses",
			in: DecideInput{
				Policy:           pol,
				CurrentMode:      ModeRun,
				FreeBytes:        pol.FloorBytes + pol.PauseMargin - 10*MiB,
				BacklogBytes:     2 * GiB,
				DrainableBacklog: 2 * GiB,
				UploaderActive:   true,
			},
			wantMode: ModePause,
		},
		{
			name: "hysteresis_stays_paused_between_pause_and_resume",
			in: DecideInput{
				Policy:           pol,
				CurrentMode:      ModePause,
				FreeBytes:        pol.FloorBytes + pol.PauseMargin + (pol.ResumeMargin-pol.PauseMargin)/2,
				BacklogBytes:     2 * GiB,
				DrainableBacklog: 2 * GiB,
				UploaderActive:   true,
			},
			wantMode: ModePause,
		},
		{
			name: "hysteresis_resumes_above_resume_margin",
			in: DecideInput{
				Policy:           pol,
				CurrentMode:      ModePause,
				FreeBytes:        pol.FloorBytes + pol.ResumeMargin + 10*MiB,
				BacklogBytes:     1 * GiB,
				DrainableBacklog: 1 * GiB,
				UploaderActive:   true,
			},
			wantMode: ModeThrottle,
		},
		{
			name: "early_pause_on_short_time_to_fill",
			in: DecideInput{
				Policy:           pol,
				CurrentMode:      ModeRun,
				FreeBytes:        pol.FloorBytes + pol.PauseMargin + pol.ThrottleBand + 50*MiB,
				BacklogBytes:     1 * GiB,
				DrainableBacklog: 1 * GiB,
				UploaderActive:   true,
				DownloadRateBps:  500 * float64(MiB),
				UploadDrainBps:   1 * float64(MiB),
			},
			wantMode: ModePause,
		},
		{
			name: "deadlock_zero_drainable_backlog_with_headroom_resumes",
			in: DecideInput{
				Policy:           pol,
				CurrentMode:      ModeRun,
				FreeBytes:        pol.FloorBytes + pol.PauseMargin - 10*MiB,
				BacklogBytes:     100 * MiB,
				DrainableBacklog: 0,
				UploaderActive:   false,
			},
			wantMode: ModeRun,
		},
		{
			name: "deadlock_zero_drainable_backlog_and_zero_headroom_fails",
			in: DecideInput{
				Policy:           pol,
				CurrentMode:      ModeRun,
				FreeBytes:        pol.FloorBytes,
				BacklogBytes:     0,
				DrainableBacklog: 0,
				UploaderActive:   false,
			},
			wantMode: ModeRun,
			wantHard: true,
		},
		{
			name: "oversized_incoming_file_skips",
			in: DecideInput{
				Policy:           pol,
				CurrentMode:      ModeRun,
				FreeBytes:        pol.FloorBytes + 1*GiB,
				DrainableBacklog: 512 * MiB,
				IncomingFileSize: 2 * GiB,
			},
			wantMode: ModeRun,
			wantSkip: true,
		},
		{
			name: "below_floor_hard_fails_immediately",
			in: DecideInput{
				Policy:           pol,
				CurrentMode:      ModeRun,
				FreeBytes:        pol.FloorBytes - 1,
				DrainableBacklog: 1 * GiB,
				UploaderActive:   true,
			},
			wantMode: ModeRun,
			wantHard: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Decide(tc.in)
			if got.Mode != tc.wantMode {
				t.Errorf("Mode = %v, want %v (reason: %s)", got.Mode, tc.wantMode, got.Reason)
			}
			if got.HardFail != tc.wantHard {
				t.Errorf("HardFail = %v, want %v (reason: %s)", got.HardFail, tc.wantHard, got.Reason)
			}
			if got.SkipIncoming != tc.wantSkip {
				t.Errorf("SkipIncoming = %v, want %v", got.SkipIncoming, tc.wantSkip)
			}
			if tc.checkThrot != nil {
				tc.checkThrot(t, got.ThrottleBps)
			}
		})
	}
}

func TestDecide_CapPath(t *testing.T) {
	pol := Calibrate(DiskProbe{TotalBytes: 500 * GiB, FreeBytes: 400 * GiB}, 2*GiB, 10*GiB)
	in := DecideInput{
		Policy:           pol,
		CurrentMode:      ModeRun,
		FreeBytes:        400 * GiB,
		BacklogBytes:     10*GiB - pol.CapPauseMargin/2,
		DrainableBacklog: 9 * GiB,
		UploaderActive:   true,
	}
	dec := Decide(in)
	if dec.Mode != ModePause {
		t.Fatalf("expected ModePause near cap, got %v (%s)", dec.Mode, dec.Reason)
	}

	in.CurrentMode = ModePause
	in.BacklogBytes = 10*GiB - pol.CapResumeMargin - 10*MiB
	dec2 := Decide(in)
	if dec2.Mode == ModePause {
		t.Fatalf("expected resume below cap resume margin, stayed paused")
	}
}

func TestAssignJobModes_Fairness(t *testing.T) {
	pol := Calibrate(DiskProbe{TotalBytes: 20 * GiB, FreeBytes: 18 * GiB}, 2*GiB, 0)
	in := DecideInput{
		Policy:           pol,
		CurrentMode:      ModePause,
		FreeBytes:        pol.FloorBytes + pol.PauseMargin - 10*MiB,
		BacklogBytes:     3 * GiB,
		DrainableBacklog: 3 * GiB,
		UploaderActive:   true,
		UploadDrainBps:   4 * float64(MiB),
	}
	global := Decide(in)
	if global.Mode != ModePause || global.Severe {
		t.Fatalf("expected non-severe ModePause, got %+v", global)
	}

	jobs := []JobMetrics{
		{ID: "job-small", BacklogBytes: 500 * MiB, DrainableBacklog: 500 * MiB, Downloading: true},
		{ID: "job-large", BacklogBytes: 2 * GiB, DrainableBacklog: 2 * GiB, Downloading: true},
		{ID: "job-waitall", BacklogBytes: 3 * GiB, DrainableBacklog: 0, Downloading: true, WaitAll: true},
	}
	out := AssignJobModes(global, in, jobs)
	if out["job-large"].Mode != ModePause {
		t.Errorf("expected job-large to be paused, got %v", out["job-large"].Mode)
	}
	if out["job-small"].Mode != ModeThrottle {
		t.Errorf("expected job-small to be throttled, got %v", out["job-small"].Mode)
	}
	if out["job-waitall"].Mode != ModeRun {
		t.Errorf("expected job-waitall to remain ModeRun, got %v", out["job-waitall"].Mode)
	}
}

func TestGate_PauseResumeCancelAndNoLeak(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	free := uint64(300 * MiB)

	gov := NewGovernor(Options{
		DownloadsDir: dir,
		FloorFunc:    func() int64 { return 200 * MiB },
		ProbeFunc: func(string) (fsutil.DiskStats, error) {
			mu.Lock()
			defer mu.Unlock()
			return fsutil.DiskStats{Total: 1000 * uint64(MiB), Free: free}, nil
		},
		FastTickOverride: 10 * time.Millisecond,
		WalkTickOverride: 20 * time.Millisecond,
	})
	gov.ProbeAndCalibrate()

	if err := os.WriteFile(filepath.Join(dir, "pending.bin"), make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		gov.Start(ctx)
	}()

	gate := gov.RegisterJob(JobSpec{ID: "j1", Dest: dir})
	gov.SetDownloading("j1", true)
	gov.SetUploaderRunning("j1", true)

	deadline := time.Now().Add(2 * time.Second)
	for gate.Mode() != ModePause && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if gate.Mode() != ModePause {
		t.Fatalf("expected gate to enter ModePause, got %v", gate.Mode())
	}

	released := make(chan error, 1)
	go func() {
		released <- gate.Wait(ctx)
	}()

	select {
	case err := <-released:
		t.Fatalf("gate.Wait returned early while paused: %v", err)
	case <-time.After(60 * time.Millisecond):
	}

	mu.Lock()
	free = uint64(900 * MiB)
	mu.Unlock()

	select {
	case err := <-released:
		if err != nil {
			t.Fatalf("expected nil on resume, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for gate.Wait to resume")
	}

	mu.Lock()
	free = uint64(300 * MiB)
	mu.Unlock()
	deadline = time.Now().Add(2 * time.Second)
	for gate.Mode() != ModePause && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	jobCtx, jobCancel := context.WithCancel(ctx)
	cancelErr := make(chan error, 1)
	go func() {
		cancelErr <- gate.Wait(jobCtx)
	}()
	time.Sleep(20 * time.Millisecond)
	jobCancel()

	select {
	case err := <-cancelErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("gate.Wait did not return promptly on cancel")
	}

	baseGoroutines := runtime.NumGoroutine()
	cancel()
	<-done
	time.Sleep(20 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > baseGoroutines {
		t.Errorf("goroutine count increased after stop: before=%d after=%d", baseGoroutines, after)
	}
}

func TestGovernor_RecalibrateSkipsWhilePaused(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	total := uint64(20 * GiB)
	free := uint64(18 * GiB)

	gov := NewGovernor(Options{
		DownloadsDir: dir,
		FloorFunc:    func() int64 { return 2 * GiB },
		ProbeFunc: func(string) (fsutil.DiskStats, error) {
			mu.Lock()
			defer mu.Unlock()
			return fsutil.DiskStats{Total: total, Free: free}, nil
		},
	})
	gov.ProbeAndCalibrate()

	gov.mu.Lock()
	gov.globalMode = ModePause
	gov.mu.Unlock()

	mu.Lock()
	total = uint64(100 * GiB)
	mu.Unlock()

	if changed := gov.RecalibrateIfIdle(); changed {
		t.Fatal("expected RecalibrateIfIdle to skip while paused")
	}
	if gov.Status().Policy.TotalBytes != 20*GiB {
		t.Fatalf("expected policy TotalBytes to remain 20GiB while paused, got %d", gov.Status().Policy.TotalBytes)
	}

	gov.mu.Lock()
	gov.globalMode = ModeRun
	gov.mu.Unlock()

	if changed := gov.RecalibrateIfIdle(); !changed {
		t.Fatal("expected RecalibrateIfIdle to update when running")
	}
	if gov.Status().Policy.TotalBytes != 100*GiB {
		t.Fatalf("expected policy TotalBytes to update to 100GiB, got %d", gov.Status().Policy.TotalBytes)
	}
}
