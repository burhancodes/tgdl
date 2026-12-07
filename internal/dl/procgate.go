package dl

import (
	"context"
	"log/slog"
	"os/exec"
	"syscall"
	"time"

	"github.com/burhanverse/tgdl/internal/diskgov"
)

func procTargetPID(cmd *exec.Cmd) int {
	if cmd == nil || cmd.Process == nil {
		return 0
	}
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid {
		return -cmd.Process.Pid
	}
	return cmd.Process.Pid
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGCONT)
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			_ = cmd.Process.Kill()
		}
		return
	}
	_ = cmd.Process.Signal(syscall.SIGCONT)
	_ = cmd.Process.Kill()
}

func watchSubprocGate(ctx context.Context, cmd *exec.Cmd, gate diskgov.Gate) func() {
	if gate == nil || cmd == nil || cmd.Process == nil || gate.IsWaitAll() {
		return func() {}
	}
	target := procTargetPID(cmd)
	if target == 0 {
		return func() {}
	}

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})

	go func() {
		defer close(doneCh)
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()

		stopped := false
		var stoppedAt time.Time
		var maxPause time.Duration
		var cooldownUntil time.Time

		resume := func() {
			if stopped {
				_ = syscall.Kill(target, syscall.SIGCONT)
				stopped = false
			}
		}
		defer resume()

		for {
			select {
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			case <-t.C:
				mode := gate.Mode()
				now := time.Now()
				if !stopped {
					if mode == diskgov.ModePause && now.After(cooldownUntil) {
						if err := syscall.Kill(target, syscall.SIGSTOP); err == nil {
							stopped = true
							stoppedAt = now
							maxPause = gate.MaxPause(true)
						}
					}
					continue
				}
				if mode != diskgov.ModePause {
					resume()
					continue
				}
				if maxPause > 0 && now.Sub(stoppedAt) >= maxPause {
					slog.Warn("subprocess pause episode exceeded max duration; sending SIGCONT", "pid", cmd.Process.Pid, "max_pause", maxPause)
					resume()
					cooldownUntil = now.Add(15 * time.Second)
				}
			}
		}
	}()

	return func() {
		close(stopCh)
		<-doneCh
	}
}
