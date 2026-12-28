package tg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	sleeps  []time.Duration
	onSleep func(ctx context.Context, d time.Duration) error
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	hook := c.onSleep
	c.mu.Unlock()
	if hook != nil {
		return hook(ctx, d)
	}
	c.Advance(d)
	return ctx.Err()
}

func (c *fakeClock) recordedSleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Duration, len(c.sleeps))
	copy(out, c.sleeps)
	return out
}

func (c *fakeClock) resetSleeps() {
	c.mu.Lock()
	c.sleeps = nil
	c.mu.Unlock()
}

type funcInvoker func(ctx context.Context, input bin.Encoder, output bin.Decoder) error

func (f funcInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return f(ctx, input, output)
}

type fakeCloseInvoker struct {
	fn     funcInvoker
	closed atomic.Bool
}

func (f *fakeCloseInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return f.fn(ctx, input, output)
}

func (f *fakeCloseInvoker) Close() error {
	f.closed.Store(true)
	return nil
}

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func TestRPCGuardConcurrentFloodWaitSharedCooldownAndBurstSummary(t *testing.T) {
	var logBuf lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	clk := newFakeClock()
	var guard *rpcGuard
	var dlProceededWhilePaused atomic.Bool
	var sleepSawSemHeld atomic.Bool
	var firstSleep atomic.Bool
	var sleeperCount atomic.Int32
	allSleeping := make(chan struct{})
	releaseSleep := make(chan struct{})

	clk.onSleep = func(ctx context.Context, d time.Duration) error {
		if firstSleep.CompareAndSwap(false, true) {
			go func() {
				<-allSleeping
				if len(guard.upload.sem) != 0 {
					sleepSawSemHeld.Store(true)
				}
				dlErr := guard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
					dlProceededWhilePaused.Store(true)
					return nil
				})).Invoke(context.Background(), &tg.UploadGetFileRequest{}, nil)
				if dlErr != nil {
					t.Errorf("download call failed while upload paused: %v", dlErr)
				}
				clk.Advance(d)
				close(releaseSleep)
			}()
		}
		if sleeperCount.Add(1) == 2 {
			close(allSleeping)
		}
		select {
		case <-releaseSleep:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	guard = newRPCGuard(rpcGuardOptions{
		maxInFlightUpload:   2,
		maxInFlightDownload: 2,
		margin:              time.Second,
		maxConsecutive:      5,
		maxWait:             60 * time.Second,
		nowFn:               clk.Now,
		sleepFn:             clk.Sleep,
	})

	bothInFlight := make(chan struct{})
	var entered atomic.Int32
	var floodSent atomic.Int32
	inv := guard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		if floodSent.Add(1) <= 2 {
			if entered.Add(1) == 2 {
				close(bothInFlight)
			}
			<-bothInFlight
			return tgerr.New(420, "FLOOD_WAIT_2")
		}
		return nil
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := inv.Invoke(ctx, &tg.UploadSaveBigFilePartRequest{}, nil); err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()

	if sleepSawSemHeld.Load() {
		t.Fatal("upload semaphore was held while sleeping in cooldown")
	}
	if !dlProceededWhilePaused.Load() {
		t.Fatal("download request did not proceed while upload was paused")
	}

	logs := logBuf.String()
	if got := strings.Count(logs, "telegram mtproto flood wait burst"); got != 1 {
		t.Fatalf("expected 1 burst summary log, got %d in %q", got, logs)
	}
	for _, want := range []string{"kind=upload", "method=upload.saveBigFilePart", "count=2", "retry_after_s=2", "wave=1", "premium=false", "exhausted=false"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected %q in burst log %q", want, logs)
		}
	}
	for _, bad := range []string{"pool.(*DC)", "mtproto.(*Conn)", "rpcguard.go:"} {
		if strings.Contains(logs, bad) {
			t.Fatalf("unexpected stack detail %q in burst log %q", bad, logs)
		}
	}

	logBuf.Reset()
	extClk := newFakeClock()
	var extended atomic.Bool
	extClk.onSleep = func(_ context.Context, d time.Duration) error {
		if extended.CompareAndSwap(false, true) {
			extClk.Advance(time.Second)
			guard.upload.onFlood(0, "upload.saveBigFilePart", floodWaitInfo{Seconds: 4})
			extClk.Advance(d - time.Second)
			return nil
		}
		extClk.Advance(d)
		return nil
	}
	guard = newRPCGuard(rpcGuardOptions{
		maxInFlightUpload: 2,
		margin:            time.Second,
		maxConsecutive:    5,
		maxWait:           60 * time.Second,
		nowFn:             extClk.Now,
		sleepFn:           extClk.Sleep,
	})
	var onceFlood atomic.Bool
	err := guard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		if onceFlood.CompareAndSwap(false, true) {
			return tgerr.New(420, "FLOOD_WAIT_2")
		}
		return nil
	})).Invoke(ctx, &tg.UploadSaveBigFilePartRequest{}, nil)
	if err != nil {
		t.Fatalf("expected success after extended cooldown: %v", err)
	}
	var totalSleep time.Duration
	for _, d := range extClk.recordedSleeps() {
		totalSleep += d
	}
	if totalSleep != 6*time.Second {
		t.Fatalf("total sleep = %v; want 6s after cooldown extension", totalSleep)
	}
	if got := strings.Count(logBuf.String(), "telegram mtproto flood wait burst"); got != 1 {
		t.Fatalf("expected 1 burst log after extension, got %d in %q", got, logBuf.String())
	}
}

func TestRPCGuardGlobalInFlightCapAcrossMultipleTransfers(t *testing.T) {
	guard := newRPCGuard(rpcGuardOptions{
		maxInFlightUpload:   3,
		maxInFlightDownload: 2,
	})

	var curUp, maxUp, curDl, maxDl atomic.Int64
	upStarted := make(chan struct{}, 3)
	dlStarted := make(chan struct{}, 2)
	release := make(chan struct{})

	recordMax := func(target *atomic.Int64, v int64) {
		for {
			prev := target.Load()
			if v <= prev || target.CompareAndSwap(prev, v) {
				return
			}
		}
	}

	inv := guard.Wrap(funcInvoker(func(ctx context.Context, input bin.Encoder, _ bin.Decoder) error {
		switch input.(type) {
		case *tg.UploadSaveBigFilePartRequest:
			v := curUp.Add(1)
			recordMax(&maxUp, v)
			select {
			case upStarted <- struct{}{}:
			default:
			}
			defer curUp.Add(-1)
		case *tg.UploadGetFileRequest:
			v := curDl.Add(1)
			recordMax(&maxDl, v)
			select {
			case dlStarted <- struct{}{}:
			default:
			}
			defer curDl.Add(-1)
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := inv.Invoke(ctx, &tg.UploadSaveBigFilePartRequest{}, nil); err != nil {
				t.Errorf("upload invoke: %v", err)
			}
		}()
	}
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := inv.Invoke(ctx, &tg.UploadGetFileRequest{}, nil); err != nil {
				t.Errorf("download invoke: %v", err)
			}
		}()
	}

	for range 3 {
		<-upStarted
	}
	for range 2 {
		<-dlStarted
	}
	close(release)
	wg.Wait()

	if maxUp.Load() > 3 || maxUp.Load() == 0 {
		t.Fatalf("max upload in-flight = %d; want 1..3", maxUp.Load())
	}
	if maxDl.Load() > 2 || maxDl.Load() == 0 {
		t.Fatalf("max download in-flight = %d; want 1..2", maxDl.Load())
	}
}

func TestRPCGuardConsecutiveFloodCapVsInterleavedProgress(t *testing.T) {
	t.Run("interleaved_progress_resets_counter", func(t *testing.T) {
		clk := newFakeClock()
		guard := newRPCGuard(rpcGuardOptions{
			maxInFlightUpload: 2,
			maxConsecutive:    5,
			maxWait:           60 * time.Second,
			margin:            time.Second,
			nowFn:             clk.Now,
			sleepFn:           clk.Sleep,
		})
		pattern := []bool{true, true, true, false, true, true, true, false, true, true, true, true, false}
		var idx atomic.Int32
		inv := guard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
			i := int(idx.Add(1)) - 1
			if i < len(pattern) && pattern[i] {
				return tgerr.New(420, "FLOOD_WAIT_1")
			}
			return nil
		}))
		for range 3 {
			if err := inv.Invoke(context.Background(), &tg.UploadSaveBigFilePartRequest{}, nil); err != nil {
				t.Fatalf("expected interleaved flood waits to succeed, got %v", err)
			}
		}
		if got := int(idx.Load()); got != len(pattern) {
			t.Fatalf("calls = %d; want %d", got, len(pattern))
		}
	})

	t.Run("six_consecutive_waves_stop_uploader_and_downloader", func(t *testing.T) {
		tmp := filepath.Join(t.TempDir(), "one_mib.bin")
		if err := os.WriteFile(tmp, bytes.Repeat([]byte("a"), 1024*1024), 0o600); err != nil {
			t.Fatal(err)
		}

		clk := newFakeClock()
		guard := newRPCGuard(rpcGuardOptions{
			maxInFlightUpload:   1,
			maxInFlightDownload: 1,
			maxConsecutive:      5,
			maxWait:             60 * time.Second,
			margin:              time.Second,
			nowFn:               clk.Now,
			sleepFn:             clk.Sleep,
		})

		var singleCalls atomic.Int32
		singleInv := guard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
			singleCalls.Add(1)
			return tgerr.New(420, "FLOOD_WAIT_1")
		}))
		err := singleInv.Invoke(context.Background(), &tg.UploadSaveBigFilePartRequest{}, nil)
		if !IsFloodExhausted(err) {
			t.Fatalf("expected single-thread call to stop with exhausted FloodError, got %v", err)
		}
		if singleCalls.Load() != 6 {
			t.Fatalf("single-thread calls = %d; want 6", singleCalls.Load())
		}

		upGuard := newRPCGuard(rpcGuardOptions{
			maxInFlightUpload: 1,
			maxConsecutive:    5,
			maxWait:           60 * time.Second,
			margin:            time.Second,
			nowFn:             clk.Now,
			sleepFn:           clk.Sleep,
		})
		var upCalls atomic.Int32
		upInv := upGuard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
			upCalls.Add(1)
			return tgerr.New(420, "FLOOD_WAIT_1")
		}))
		up := uploader.NewUploader(tg.NewClient(upInv)).WithPartSize(512 * 1024).WithThreads(4)
		_, err = up.FromPath(context.Background(), tmp)
		if !IsFloodExhausted(err) {
			t.Fatalf("expected uploader to stop with exhausted FloodError, got %v", err)
		}
		if n := upCalls.Load(); n < 6 || n > 8 {
			t.Fatalf("uploader calls = %d; want 6..8", n)
		}

		dlGuard := newRPCGuard(rpcGuardOptions{
			maxInFlightDownload: 1,
			maxConsecutive:      5,
			maxWait:             60 * time.Second,
			margin:              time.Second,
			nowFn:               clk.Now,
			sleepFn:             clk.Sleep,
		})
		var dlCalls atomic.Int32
		dlInv := dlGuard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
			dlCalls.Add(1)
			return tgerr.New(420, "FLOOD_WAIT_1")
		}))
		dst := filepath.Join(t.TempDir(), "out.bin")
		_, err = downloader.NewDownloader().
			WithPartSize(512*1024).
			Download(tg.NewClient(dlInv), &tg.InputDocumentFileLocation{ID: 1}).
			WithThreads(4).
			WithSize(1024*1024).
			ToPath(context.Background(), dst)
		if !IsFloodExhausted(err) {
			t.Fatalf("expected downloader to stop with exhausted FloodError, got %v", err)
		}
		if n := dlCalls.Load(); n < 6 || n > 8 {
			t.Fatalf("downloader calls = %d; want 6..8", n)
		}
	})

	t.Run("max_wait_exceeded_aborts_immediately", func(t *testing.T) {
		var logBuf lockedBuffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
		defer slog.SetDefault(prev)

		clk := newFakeClock()
		guard := newRPCGuard(rpcGuardOptions{
			maxInFlightUpload: 2,
			maxConsecutive:    5,
			maxWait:           60 * time.Second,
			margin:            time.Second,
			nowFn:             clk.Now,
			sleepFn:           clk.Sleep,
		})
		var calls atomic.Int32
		inv := guard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
			calls.Add(1)
			return tgerr.New(420, "FLOOD_WAIT_120")
		}))
		err := inv.Invoke(context.Background(), &tg.UploadSaveBigFilePartRequest{}, nil)
		var fe *FloodError
		if !errors.As(err, &fe) || !fe.Exhausted || fe.Seconds != 120 {
			t.Fatalf("expected FloodError{Seconds:120, Exhausted:true}, got %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d; want 1", calls.Load())
		}
		if !strings.Contains(logBuf.String(), "reason=max_wait_exceeded") {
			t.Fatalf("expected reason=max_wait_exceeded in %q", logBuf.String())
		}
	})
}

func TestRPCGuardFloodPremiumWaitAndCancel(t *testing.T) {
	var logBuf lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	clk := newFakeClock()
	guard := newRPCGuard(rpcGuardOptions{
		maxInFlightUpload: 2,
		maxConsecutive:    5,
		maxWait:           60 * time.Second,
		margin:            time.Second,
		nowFn:             clk.Now,
		sleepFn:           clk.Sleep,
	})
	var attempt atomic.Int32
	inv := guard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		switch attempt.Add(1) {
		case 1:
			return tgerr.New(420, "FLOOD_PREMIUM_WAIT_3")
		case 2:
			return &tgerr.Error{Code: 420, Message: "FLOOD_PREMIUM_WAIT_4"}
		default:
			return nil
		}
	}))
	if err := inv.Invoke(context.Background(), &tg.UploadSaveBigFilePartRequest{}, nil); err != nil {
		t.Fatalf("expected premium flood wait retry to succeed, got %v", err)
	}
	if !strings.Contains(logBuf.String(), "premium=true") || !strings.Contains(logBuf.String(), "retry_after_s=4") {
		t.Fatalf("expected premium=true and retry_after_s=4 in %q", logBuf.String())
	}

	cancelInSleep := func(t *testing.T, label string, setup func(ctx context.Context, cancel context.CancelFunc) (*rpcGuard, tg.Invoker)) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		g, wrapped := setup(ctx, cancel)
		err := wrapped.Invoke(ctx, &tg.UploadSaveBigFilePartRequest{}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%s: got %v; want context.Canceled", label, err)
		}
		if len(g.upload.sem) != 0 {
			t.Fatalf("%s: semaphore leaked (%d)", label, len(g.upload.sem))
		}
	}

	cancelInSleep(t, "cooldown", func(ctx context.Context, cancel context.CancelFunc) (*rpcGuard, tg.Invoker) {
		c := newFakeClock()
		c.onSleep = func(_ context.Context, _ time.Duration) error {
			cancel()
			return context.Canceled
		}
		g := newRPCGuard(rpcGuardOptions{maxInFlightUpload: 1, nowFn: c.Now, sleepFn: c.Sleep})
		return g, g.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
			return tgerr.New(420, "FLOOD_WAIT_5")
		}))
	})

	cancelInSleep(t, "rate_limit", func(ctx context.Context, cancel context.CancelFunc) (*rpcGuard, tg.Invoker) {
		c := newFakeClock()
		c.onSleep = func(_ context.Context, _ time.Duration) error {
			cancel()
			return context.Canceled
		}
		g := newRPCGuard(rpcGuardOptions{maxInFlightUpload: 1, uploadRate: 1, nowFn: c.Now, sleepFn: c.Sleep})
		g.upload.limiter.next = c.Now().Add(time.Second)
		return g, g.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
			return nil
		}))
	})

	cancelInSleep(t, "semaphore", func(ctx context.Context, cancel context.CancelFunc) (*rpcGuard, tg.Invoker) {
		g := newRPCGuard(rpcGuardOptions{maxInFlightUpload: 1})
		g.upload.sem <- struct{}{}
		cancel()
		err := g.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
			return nil
		})).Invoke(ctx, &tg.UploadSaveBigFilePartRequest{}, nil)
		<-g.upload.sem
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("semaphore: got %v; want context.Canceled", err)
		}
		return g, funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
			return context.Canceled
		})
	})

	cancelInSleep(t, "part_backoff", func(ctx context.Context, cancel context.CancelFunc) (*rpcGuard, tg.Invoker) {
		c := newFakeClock()
		c.onSleep = func(_ context.Context, _ time.Duration) error {
			cancel()
			return context.Canceled
		}
		g := newRPCGuard(rpcGuardOptions{maxInFlightUpload: 1, nowFn: c.Now, sleepFn: c.Sleep})
		return g, g.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
			return tgerr.New(500, "RPC_CALL_FAIL")
		}))
	})
}

func TestRPCGuardRateLimiterOffByDefaultAndOrder(t *testing.T) {
	clk := newFakeClock()
	defaultGuard := newRPCGuard(rpcGuardOptions{
		maxInFlightUpload:   4,
		maxInFlightDownload: 4,
		nowFn:               clk.Now,
		sleepFn:             clk.Sleep,
	})
	if defaultGuard.upload.limiter != nil || defaultGuard.download.limiter != nil {
		t.Fatal("expected rate limiters to be nil by default")
	}
	noop := defaultGuard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error { return nil }))
	for range 10 {
		if err := noop.Invoke(context.Background(), &tg.UploadSaveBigFilePartRequest{}, nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if len(clk.recordedSleeps()) != 0 {
		t.Fatalf("expected 0 sleeps with default rate 0, got %v", clk.recordedSleeps())
	}

	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}

	ordClk := newFakeClock()
	var ordGuard *rpcGuard
	sleepStep := 0
	ordClk.onSleep = func(_ context.Context, d time.Duration) error {
		if len(ordGuard.upload.sem) != 0 {
			t.Errorf("semaphore held during sleep %v", d)
		}
		sleepStep++
		switch sleepStep {
		case 1:
			record("cooldown_sleep")
			ordClk.Advance(d)
		case 2:
			record("rate_sleep")
			ordClk.Advance(d)
			ordGuard.upload.onFlood(0, "upload.saveBigFilePart", floodWaitInfo{Seconds: 1})
		case 3:
			record("cooldown_recheck_sleep")
			ordClk.Advance(d)
		default:
			ordClk.Advance(d)
		}
		return nil
	}
	ordGuard = newRPCGuard(rpcGuardOptions{
		maxInFlightUpload: 1,
		uploadRate:        2,
		margin:            time.Second,
		nowFn:             ordClk.Now,
		sleepFn:           ordClk.Sleep,
	})
	ordGuard.upload.cooldownUntil = ordClk.Now().Add(2 * time.Second)
	ordGuard.upload.limiter.next = ordClk.Now().Add(2500 * time.Millisecond)

	err := ordGuard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		record("invoke")
		if len(ordGuard.upload.sem) != 1 {
			t.Errorf("expected semaphore held during invoke, len=%d", len(ordGuard.upload.sem))
		}
		return nil
	})).Invoke(context.Background(), &tg.UploadSaveBigFilePartRequest{}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "cooldown_sleep,rate_sleep,cooldown_recheck_sleep,invoke"
	if got := strings.Join(events, ","); got != want {
		t.Fatalf("order = %s; want %s", got, want)
	}
}

func TestRPCGuardUploadPartTransientRetry(t *testing.T) {
	t.Run("saveFilePart_and_saveBigFilePart_retry_on_timeout_and_5xx", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			req  bin.Encoder
		}{
			{name: "saveFilePart", req: &tg.UploadSaveFilePartRequest{}},
			{name: "saveBigFilePart", req: &tg.UploadSaveBigFilePartRequest{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clk := newFakeClock()
				guard := newRPCGuard(rpcGuardOptions{
					maxInFlightUpload: 2,
					partMaxRetries:    4,
					partBackoffBase:   500 * time.Millisecond,
					partBackoffMax:    8 * time.Second,
					nowFn:             clk.Now,
					sleepFn:           clk.Sleep,
				})
				var calls atomic.Int32
				err := guard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
					switch calls.Add(1) {
					case 1:
						return timeoutNetErr{}
					case 2:
						return tgerr.New(503, "SERVICE_UNAVAILABLE")
					default:
						return nil
					}
				})).Invoke(context.Background(), tc.req, nil)
				if err != nil {
					t.Fatalf("expected retry success, got %v", err)
				}
				if calls.Load() != 3 {
					t.Fatalf("calls = %d; want 3", calls.Load())
				}
				sleeps := clk.recordedSleeps()
				if len(sleeps) != 2 || sleeps[0] != 500*time.Millisecond || sleeps[1] != time.Second {
					t.Fatalf("sleeps = %v; want [500ms 1s]", sleeps)
				}
			})
		}
	})

	t.Run("upload_part_exhausts_bounded_retries", func(t *testing.T) {
		clk := newFakeClock()
		guard := newRPCGuard(rpcGuardOptions{
			maxInFlightUpload: 2,
			partMaxRetries:    4,
			partBackoffBase:   500 * time.Millisecond,
			partBackoffMax:    8 * time.Second,
			nowFn:             clk.Now,
			sleepFn:           clk.Sleep,
		})
		var calls atomic.Int32
		wantErr := tgerr.New(500, "RPC_CALL_FAIL")
		err := guard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
			calls.Add(1)
			return wantErr
		})).Invoke(context.Background(), &tg.UploadSaveBigFilePartRequest{}, nil)
		if !errors.Is(err, wantErr) {
			t.Fatalf("got %v; want %v", err, wantErr)
		}
		if calls.Load() != 5 {
			t.Fatalf("calls = %d; want 5", calls.Load())
		}
		sleeps := clk.recordedSleeps()
		wantSleeps := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second}
		if len(sleeps) != len(wantSleeps) {
			t.Fatalf("sleeps = %v; want %v", sleeps, wantSleeps)
		}
		for i := range wantSleeps {
			if sleeps[i] != wantSleeps[i] {
				t.Fatalf("sleep[%d] = %v; want %v", i, sleeps[i], wantSleeps[i])
			}
		}
	})

	t.Run("sendMedia_not_retried_on_5xx_or_timeout", func(t *testing.T) {
		clk := newFakeClock()
		guard := newRPCGuard(rpcGuardOptions{
			maxInFlightUpload: 2,
			nowFn:             clk.Now,
			sleepFn:           clk.Sleep,
		})
		var calls atomic.Int32
		wantErr := tgerr.New(500, "RPC_CALL_FAIL")
		err := guard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
			calls.Add(1)
			return wantErr
		})).Invoke(context.Background(), &tg.MessagesSendMediaRequest{}, nil)
		if !errors.Is(err, wantErr) {
			t.Fatalf("got %v; want %v", err, wantErr)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d; want 1", calls.Load())
		}
		if len(clk.recordedSleeps()) != 0 {
			t.Fatalf("expected 0 sleeps, got %v", clk.recordedSleeps())
		}
	})
}

func TestUploadAndUploadGroupRetrySendOnlySameRandomID(t *testing.T) {
	dir := t.TempDir()
	docPath := filepath.Join(dir, "doc.bin")
	if err := os.WriteFile(docPath, bytes.Repeat([]byte("x"), 600*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	img1 := filepath.Join(dir, "a.jpg")
	img2 := filepath.Join(dir, "b.jpg")
	if err := os.WriteFile(img1, []byte("img1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(img2, []byte("img2"), 0o600); err != nil {
		t.Fatal(err)
	}

	makeMTProto := func(clk *fakeClock, inv funcInvoker) *MTProto {
		guard := newRPCGuard(rpcGuardOptions{
			maxInFlightUpload: 4,
			maxConsecutive:    5,
			maxWait:           60 * time.Second,
			margin:            time.Second,
			nowFn:             clk.Now,
			sleepFn:           clk.Sleep,
		})
		rawAPI := tg.NewClient(guard.Wrap(inv))
		ready := make(chan struct{})
		close(ready)
		return &MTProto{
			cfg:    normalizeMTProtoConfig(MTProtoConfig{UploadThreads: 4}),
			rawAPI: rawAPI,
			sender: message.NewSender(rawAPI).WithUploader(newClientUploader(nil, rawAPI, 4)),
			guard:  guard,
			peers:  NewPeerStore(nil),
			ready:  ready,
		}
	}

	t.Run("sendMedia_flood_retries_send_only_with_same_file_and_random_id", func(t *testing.T) {
		var mu sync.Mutex
		var partCalls int
		var sendCalls int
		var fileIDs []int64
		var randomIDs []int64

		clk := newFakeClock()
		m := makeMTProto(clk, func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
			switch req := input.(type) {
			case *tg.UploadSaveFilePartRequest:
				mu.Lock()
				partCalls++
				mu.Unlock()
				output.(*tg.BoolBox).Bool = &tg.BoolTrue{}
				return nil
			case *tg.MessagesSendMediaRequest:
				mu.Lock()
				sendCalls++
				n := sendCalls
				doc := req.Media.(*tg.InputMediaUploadedDocument)
				fileIDs = append(fileIDs, doc.File.(*tg.InputFile).ID)
				randomIDs = append(randomIDs, req.RandomID)
				mu.Unlock()
				if n <= 2 {
					return tgerr.New(420, "FLOOD_WAIT_1")
				}
				output.(*tg.UpdatesBox).Updates = &tg.UpdateShortSentMessage{ID: 777}
				return nil
			default:
				return fmt.Errorf("unexpected request %T", input)
			}
		})

		ref, err := m.Upload(context.Background(), -10001, Upload{Path: docPath, FileName: "doc.bin", Kind: KindDocument})
		if err != nil {
			t.Fatalf("Upload: %v", err)
		}
		if ref.ID != 777 {
			t.Fatalf("ref.ID = %d; want 777", ref.ID)
		}
		if partCalls != 2 {
			t.Fatalf("partCalls = %d; want 2 (no full re-upload)", partCalls)
		}
		if sendCalls != 3 {
			t.Fatalf("sendCalls = %d; want 3", sendCalls)
		}
		for i := 1; i < len(randomIDs); i++ {
			if randomIDs[i] == 0 || randomIDs[i] != randomIDs[0] {
				t.Fatalf("randomIDs mismatch: %v", randomIDs)
			}
			if fileIDs[i] != fileIDs[0] {
				t.Fatalf("fileIDs mismatch: %v", fileIDs)
			}
		}
	})

	t.Run("sendMedia_exhausted_flood_does_not_reupload", func(t *testing.T) {
		var mu sync.Mutex
		var partCalls int
		var sendCalls int
		clk := newFakeClock()
		m := makeMTProto(clk, func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
			switch input.(type) {
			case *tg.UploadSaveFilePartRequest:
				mu.Lock()
				partCalls++
				mu.Unlock()
				output.(*tg.BoolBox).Bool = &tg.BoolTrue{}
				return nil
			case *tg.MessagesSendMediaRequest:
				mu.Lock()
				sendCalls++
				mu.Unlock()
				return tgerr.New(420, "FLOOD_WAIT_120")
			default:
				return fmt.Errorf("unexpected request %T", input)
			}
		})

		_, err := m.Upload(context.Background(), -10001, Upload{Path: docPath, FileName: "doc.bin", Kind: KindDocument})
		if !IsFloodExhausted(err) {
			t.Fatalf("expected exhausted FloodError, got %v", err)
		}
		if partCalls != 2 || sendCalls != 1 {
			t.Fatalf("partCalls=%d sendCalls=%d; want 2 / 1", partCalls, sendCalls)
		}
	})

	t.Run("sendMultiMedia_flood_retries_album_send_only_with_same_random_ids", func(t *testing.T) {
		var mu sync.Mutex
		var partCalls int
		var sendCalls int
		var mediaDocID atomic.Int64
		var randomIDBatches [][]int64

		clk := newFakeClock()
		m := makeMTProto(clk, func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
			switch req := input.(type) {
			case *tg.UploadSaveFilePartRequest:
				mu.Lock()
				partCalls++
				mu.Unlock()
				output.(*tg.BoolBox).Bool = &tg.BoolTrue{}
				return nil
			case *tg.MessagesUploadMediaRequest:
				id := mediaDocID.Add(1)
				output.(*tg.MessageMediaBox).MessageMedia = &tg.MessageMediaPhoto{
					Photo: &tg.Photo{ID: id, AccessHash: id * 10, FileReference: []byte{byte(id)}},
				}
				return nil
			case *tg.MessagesSendMultiMediaRequest:
				mu.Lock()
				sendCalls++
				n := sendCalls
				batch := make([]int64, len(req.MultiMedia))
				for i, item := range req.MultiMedia {
					batch[i] = item.RandomID
				}
				randomIDBatches = append(randomIDBatches, batch)
				mu.Unlock()
				if n <= 2 {
					return tgerr.New(420, "FLOOD_WAIT_1")
				}
				output.(*tg.UpdatesBox).Updates = &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateMessageID{ID: 801},
						&tg.UpdateMessageID{ID: 802},
					},
				}
				return nil
			default:
				return fmt.Errorf("unexpected request %T", input)
			}
		})

		refs, err := m.UploadGroup(context.Background(), -10001, []GroupItem{
			{Path: img1, FileName: "a.jpg", Photo: true},
			{Path: img2, FileName: "b.jpg", Photo: true},
		})
		if err != nil {
			t.Fatalf("UploadGroup: %v", err)
		}
		if len(refs) != 2 || refs[0].ID != 801 || refs[1].ID != 802 {
			t.Fatalf("refs = %+v; want IDs 801, 802", refs)
		}
		if partCalls != 2 {
			t.Fatalf("partCalls = %d; want 2 (no full re-upload)", partCalls)
		}
		if sendCalls != 3 {
			t.Fatalf("sendCalls = %d; want 3", sendCalls)
		}
		for b := 1; b < len(randomIDBatches); b++ {
			for i := range randomIDBatches[0] {
				if randomIDBatches[b][i] == 0 || randomIDBatches[b][i] != randomIDBatches[0][i] {
					t.Fatalf("album randomID mismatch: %v", randomIDBatches)
				}
			}
		}
	})
}

func TestGuardedCDNProviderWrapsCDNCalls(t *testing.T) {
	var logBuf lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	clk := newFakeClock()
	guard := newRPCGuard(rpcGuardOptions{
		maxInFlightDownload: 1,
		maxConsecutive:      5,
		maxWait:             60 * time.Second,
		margin:              time.Second,
		nowFn:               clk.Now,
		sleepFn:             clk.Sleep,
	})
	var calls atomic.Int32
	fakeInv := &fakeCloseInvoker{
		fn: func(_ context.Context, _ bin.Encoder, output bin.Decoder) error {
			if calls.Add(1) == 1 {
				return tgerr.New(420, "FLOOD_WAIT_1")
			}
			output.(*tg.UploadCDNFileBox).CdnFile = &tg.UploadCDNFile{Bytes: []byte("cdn-ok")}
			return nil
		},
	}

	provider := guardedCDNProvider{
		guard: guard,
		open: func(_ context.Context, _ int, _ int64) (telegram.CloseInvoker, error) {
			return fakeInv, nil
		},
	}
	cdnClient, closer, err := provider.CDN(context.Background(), 203, 4)
	if err != nil {
		t.Fatalf("CDN: %v", err)
	}
	defer closer.Close()

	resp, err := cdnClient.UploadGetCDNFile(context.Background(), &tg.UploadGetCDNFileRequest{Limit: 1024})
	if err != nil {
		t.Fatalf("UploadGetCDNFile: %v", err)
	}
	got := resp.(*tg.UploadCDNFile).Bytes
	if string(got) != "cdn-ok" {
		t.Fatalf("bytes = %q; want cdn-ok", got)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d; want 2", calls.Load())
	}
	if !strings.Contains(logBuf.String(), "method=upload.getCdnFile") || !strings.Contains(logBuf.String(), "kind=download") {
		t.Fatalf("expected CDN call in rpcGuard burst log, got %q", logBuf.String())
	}
	_ = closer.Close()
	if !fakeInv.closed.Load() {
		t.Fatal("expected underlying CDN invoker to close")
	}
}

type simResult struct {
	floodWaits int64
	logLines   int64
	elapsed    time.Duration
	mibPerSec  float64
}

func runSimulatedTransfer(t *testing.T, label string, guarded bool, threads, capInFlight, parts, serverLimit int) simResult {
	t.Helper()
	const (
		partBytes = 512 * 1024
		rtt       = 25 * time.Millisecond
		floodWait = time.Second
	)

	maxParallel := threads
	if guarded && capInFlight > 0 && capInFlight < maxParallel {
		maxParallel = capInFlight
	}

	var (
		mu            sync.Mutex
		virtualNow    = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		floodWaits    atomic.Int64
		rawLogLines   atomic.Int64
		logBuf        lockedBuffer
		waveCond      = sync.NewCond(&mu)
		activeWorkers = threads
		waveArrived   int
		waveGen       int
	)

	targetLocked := func() int {
		return max(1, min(activeWorkers, maxParallel))
	}

	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(prev)

	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return virtualNow
	}
	advanceTo := func(target time.Time) {
		mu.Lock()
		if target.After(virtualNow) {
			virtualNow = target
		}
		mu.Unlock()
	}

	rawInv := funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		mu.Lock()
		gen := waveGen
		waveArrived++
		rank := waveArrived
		if waveArrived >= targetLocked() {
			waveGen++
			waveArrived = 0
			virtualNow = virtualNow.Add(rtt)
			waveCond.Broadcast()
		} else {
			for waveGen == gen {
				waveCond.Wait()
			}
		}
		mu.Unlock()
		if rank > serverLimit {
			floodWaits.Add(1)
			if !guarded {
				rawLogLines.Add(1)
				slog.Warn("telegram mtproto flood wait", "method", label, "retry_after_s", int(floodWait.Seconds()))
			}
			return tgerr.New(420, "FLOOD_WAIT_1")
		}
		return nil
	})

	start := nowFn()
	var inv tg.Invoker = rawInv
	if guarded {
		guard := newRPCGuard(rpcGuardOptions{
			maxInFlightUpload:   capInFlight,
			maxInFlightDownload: capInFlight,
			maxConsecutive:      10,
			maxWait:             60 * time.Second,
			margin:              time.Second,
			nowFn:               nowFn,
			sleepFn: func(ctx context.Context, d time.Duration) error {
				advanceTo(nowFn().Add(d))
				return ctx.Err()
			},
		})
		inv = guard.Wrap(rawInv)
	}

	jobs := make(chan struct{}, parts)
	for range parts {
		jobs <- struct{}{}
	}
	close(jobs)

	var wg sync.WaitGroup
	for range threads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				mu.Lock()
				activeWorkers--
				if waveArrived > 0 && waveArrived >= targetLocked() {
					waveGen++
					waveArrived = 0
					virtualNow = virtualNow.Add(rtt)
					waveCond.Broadcast()
				}
				mu.Unlock()
			}()
			for range jobs {
				for {
					var req bin.Encoder = &tg.UploadSaveBigFilePartRequest{}
					if label == "upload.getFile" {
						req = &tg.UploadGetFileRequest{}
					}
					err := inv.Invoke(context.Background(), req, nil)
					if err == nil {
						break
					}
					if guarded {
						t.Errorf("guarded %s failed: %v", label, err)
						return
					}
					advanceTo(nowFn().Add(floodWait + time.Second))
				}
			}
		}()
	}
	wg.Wait()

	elapsed := nowFn().Sub(start)
	totalBytes := int64(parts) * partBytes
	lines := rawLogLines.Load()
	if guarded {
		lines = int64(strings.Count(logBuf.String(), "telegram mtproto flood wait burst"))
	}
	return simResult{
		floodWaits: floodWaits.Load(),
		logLines:   lines,
		elapsed:    elapsed,
		mibPerSec:  mibPerSec(totalBytes, elapsed),
	}
}

func TestSimulatedBeforeAfterFloodWaits(t *testing.T) {
	const (
		parts       = 40
		serverLimit = 4
	)

	upBefore := runSimulatedTransfer(t, "upload.saveBigFilePart", false, 12, 0, parts, serverLimit)
	upAfter := runSimulatedTransfer(t, "upload.saveBigFilePart", true, 4, 6, parts, serverLimit)
	dlBefore := runSimulatedTransfer(t, "upload.getFile", false, 8, 0, parts, serverLimit)
	dlAfter := runSimulatedTransfer(t, "upload.getFile", true, 4, 6, parts, serverLimit)
	multiUpBefore := runSimulatedTransfer(t, "upload.saveBigFilePart", false, 24, 0, parts*2, serverLimit)
	multiUpAfter := runSimulatedTransfer(t, "upload.saveBigFilePart", true, 8, 6, parts*2, serverLimit)

	t.Logf("SIMULATED 20 MiB upload BEFORE (12 threads, unguarded): flood_waits=%d log_lines=%d elapsed=%v sim_mib_s=%.2f",
		upBefore.floodWaits, upBefore.logLines, upBefore.elapsed, upBefore.mibPerSec)
	t.Logf("SIMULATED 20 MiB upload AFTER  (4 threads, cap 6, rpcGuard): flood_waits=%d log_lines=%d elapsed=%v sim_mib_s=%.2f",
		upAfter.floodWaits, upAfter.logLines, upAfter.elapsed, upAfter.mibPerSec)
	t.Logf("SIMULATED 20 MiB download BEFORE (8 threads, unguarded): flood_waits=%d log_lines=%d elapsed=%v sim_mib_s=%.2f",
		dlBefore.floodWaits, dlBefore.logLines, dlBefore.elapsed, dlBefore.mibPerSec)
	t.Logf("SIMULATED 20 MiB download AFTER  (4 threads, cap 6, rpcGuard): flood_waits=%d log_lines=%d elapsed=%v sim_mib_s=%.2f",
		dlAfter.floodWaits, dlAfter.logLines, dlAfter.elapsed, dlAfter.mibPerSec)
	t.Logf("SIMULATED 2x20 MiB upload BEFORE (24 threads, unguarded): flood_waits=%d log_lines=%d elapsed=%v sim_mib_s=%.2f",
		multiUpBefore.floodWaits, multiUpBefore.logLines, multiUpBefore.elapsed, multiUpBefore.mibPerSec)
	t.Logf("SIMULATED 2x20 MiB upload AFTER  (8 threads, cap 6, rpcGuard): flood_waits=%d log_lines=%d elapsed=%v sim_mib_s=%.2f",
		multiUpAfter.floodWaits, multiUpAfter.logLines, multiUpAfter.elapsed, multiUpAfter.mibPerSec)

	if upAfter.floodWaits >= upBefore.floodWaits {
		t.Fatalf("expected upload flood waits to drop: before=%d after=%d", upBefore.floodWaits, upAfter.floodWaits)
	}
	if dlAfter.floodWaits >= dlBefore.floodWaits {
		t.Fatalf("expected download flood waits to drop: before=%d after=%d", dlBefore.floodWaits, dlAfter.floodWaits)
	}
	if multiUpAfter.floodWaits >= multiUpBefore.floodWaits {
		t.Fatalf("expected 2-job upload flood waits to drop: before=%d after=%d", multiUpBefore.floodWaits, multiUpAfter.floodWaits)
	}
	if upAfter.logLines >= upBefore.logLines || dlAfter.logLines >= dlBefore.logLines || multiUpAfter.logLines >= multiUpBefore.logLines {
		t.Fatalf("expected burst log reduction: up %d->%d dl %d->%d multi %d->%d",
			upBefore.logLines, upAfter.logLines, dlBefore.logLines, dlAfter.logLines, multiUpBefore.logLines, multiUpAfter.logLines)
	}
}
