package dl

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/burhanverse/tgdl/internal/diskgov"
)

type fakeSubprocGate struct {
	mode     atomic.Int32
	maxPause time.Duration
}

func (g *fakeSubprocGate) Wait(context.Context) error       { return nil }
func (g *fakeSubprocGate) ThrottleRate() int64              { return 0 }
func (g *fakeSubprocGate) CheckIncoming(int64) error        { return nil }
func (g *fakeSubprocGate) CheckPreflight(int64, bool) error { return nil }
func (g *fakeSubprocGate) CheckHardFloor() error            { return nil }
func (g *fakeSubprocGate) RecordDownloaded(int64)           {}
func (g *fakeSubprocGate) Mode() diskgov.Mode               { return diskgov.Mode(g.mode.Load()) }
func (g *fakeSubprocGate) MaxPause(bool) time.Duration      { return g.maxPause }
func (g *fakeSubprocGate) IsWaitAll() bool                  { return false }

func procStateChar(pid int) (byte, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	s := string(b)
	idx := strings.LastIndex(s, ") ")
	if idx < 0 || idx+2 >= len(s) {
		return 0, fmt.Errorf("unexpected stat format")
	}
	return s[idx+2], nil
}

func TestSubprocGate_SIGSTOPAndSIGCONTAndCancel(t *testing.T) {
	cmd := exec.Command("sh", "-c", "while true; do sleep 0.05; done")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start script: %v", err)
	}
	pid := cmd.Process.Pid
	defer func() {
		killProcessGroup(cmd)
		_ = cmd.Wait()
	}()

	gate := &fakeSubprocGate{maxPause: 30 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	stopWatch := watchSubprocGate(ctx, cmd, gate)

	gate.mode.Store(int32(diskgov.ModePause))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, err := procStateChar(pid)
		if err == nil && st == 'T' {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	st, err := procStateChar(pid)
	if err != nil || st != 'T' {
		t.Fatalf("expected process state 'T' (stopped), got %q (err=%v)", st, err)
	}

	gate.mode.Store(int32(diskgov.ModeRun))
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, err = procStateChar(pid)
		if err == nil && st != 'T' {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	st, err = procStateChar(pid)
	if err != nil || st == 'T' {
		t.Fatalf("expected process to resume from 'T', got %q (err=%v)", st, err)
	}

	gate.mode.Store(int32(diskgov.ModePause))
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, err = procStateChar(pid)
		if err == nil && st == 'T' {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st != 'T' {
		t.Fatalf("expected process to stop again before cancel, got %q", st)
	}

	cancel()
	stopWatch()
	killProcessGroup(cmd)
	_ = cmd.Wait()

	if err := syscall.Kill(pid, 0); !os.IsNotExist(err) && err != syscall.ESRCH {
		t.Errorf("expected ESRCH after cancel+kill, got %v", err)
	}
}
