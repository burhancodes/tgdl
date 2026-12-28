package tg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const (
	uploadPoolSize                   = 8
	filePoolSize                     = 2
	defaultUploadThreads             = 4
	maxUploadThreads                 = 16
	defaultDownloadThreads           = 4
	maxDownloadThreads               = 16
	defaultMaxInFlightUploadChunks   = 6
	defaultMaxInFlightDownloadChunks = 6
	maxInFlightChunks                = 32
	downloadSchedulerStart           = 4
	floodMaxConsecutiveNoProgress    = 5
	floodMaxWait                     = 60 * time.Second
	floodWaitMargin                  = 1 * time.Second
	uploadPartMaxRetries             = 4
	uploadPartBackoffBase            = 500 * time.Millisecond
	uploadPartBackoffMax             = 8 * time.Second
	maxBurstMethodsTracked           = 16
)

type rpcKind uint8

const (
	rpcKindControl rpcKind = iota
	rpcKindUpload
	rpcKindDownload
)

func (k rpcKind) String() string {
	switch k {
	case rpcKindUpload:
		return "upload"
	case rpcKindDownload:
		return "download"
	default:
		return "control"
	}
}

func classifyRPCMethod(method string) rpcKind {
	switch method {
	case "upload.saveFilePart", "upload.saveBigFilePart":
		return rpcKindUpload
	case "upload.getFile", "upload.getCdnFile", "upload.getFileHashes", "upload.getCdnFileHashes", "upload.reuploadCdnFile", "upload.getWebFile":
		return rpcKindDownload
	default:
		return rpcKindControl
	}
}

func isUploadPartMethod(method string) bool {
	return method == "upload.saveFilePart" || method == "upload.saveBigFilePart"
}

type floodWaitInfo struct {
	Seconds int
	Premium bool
}

func extractFloodWaitInfo(err error) (floodWaitInfo, bool) {
	if err == nil {
		return floodWaitInfo{}, false
	}
	if d, ok := tgerr.AsFloodWait(err); ok {
		_, premium := tgerr.AsType(err, tgerr.ErrPremiumFloodWait)
		return floodWaitInfo{Seconds: int(d.Seconds()), Premium: premium}, true
	}
	var rpcErr *tgerr.Error
	if errors.As(err, &rpcErr) {
		if strings.HasPrefix(rpcErr.Message, "FLOOD_PREMIUM_WAIT_") {
			secs, convErr := strconv.Atoi(strings.TrimPrefix(rpcErr.Message, "FLOOD_PREMIUM_WAIT_"))
			if convErr == nil {
				return floodWaitInfo{Seconds: secs, Premium: true}, true
			}
		}
		if strings.HasPrefix(rpcErr.Message, "FLOOD_WAIT_") {
			secs, convErr := strconv.Atoi(strings.TrimPrefix(rpcErr.Message, "FLOOD_WAIT_"))
			if convErr == nil {
				return floodWaitInfo{Seconds: secs}, true
			}
		}
	}
	return floodWaitInfo{}, false
}

func isRetryableUploadPartError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if tgerr.Is(err, tg.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	var rpcErr *tgerr.Error
	return errors.As(err, &rpcErr) && isTransientServerRPC(rpcErr)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type rpcRateLimiter struct {
	mu      sync.Mutex
	rate    float64
	next    time.Time
	nowFn   func() time.Time
	sleepFn func(context.Context, time.Duration) error
}

func newRPCRateLimiter(rate float64, nowFn func() time.Time, sleepFn func(context.Context, time.Duration) error) *rpcRateLimiter {
	if rate <= 0 {
		return nil
	}
	return &rpcRateLimiter{
		rate:    rate,
		nowFn:   nowFn,
		sleepFn: sleepFn,
	}
}

func (l *rpcRateLimiter) wait(ctx context.Context) error {
	if l == nil || l.rate <= 0 {
		return ctx.Err()
	}
	interval := time.Duration(float64(time.Second) / l.rate)
	l.mu.Lock()
	now := l.nowFn()
	slot := l.next
	if slot.Before(now) {
		slot = now
	}
	l.next = slot.Add(interval)
	delay := slot.Sub(now)
	l.mu.Unlock()
	if delay > 0 {
		return l.sleepFn(ctx, delay)
	}
	return ctx.Err()
}

type burstSummary struct {
	kind      rpcKind
	methods   map[string]int
	count     int
	maxWait   int
	cooldown  time.Duration
	wave      int
	premium   bool
	exhausted bool
	reason    string
}

func formatBurstMethods(methods map[string]int) string {
	if len(methods) == 0 {
		return "unknown"
	}
	if len(methods) == 1 {
		for m := range methods {
			return m
		}
	}
	keys := make([]string, 0, len(methods))
	for m := range methods {
		keys = append(keys, m)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s:%d", k, methods[k]))
	}
	return strings.Join(parts, ",")
}

func logBurst(sum *burstSummary) {
	if sum == nil {
		return
	}
	attrs := []any{
		"kind", sum.kind.String(),
		"method", formatBurstMethods(sum.methods),
		"count", sum.count,
		"retry_after_s", sum.maxWait,
		"cooldown_ms", sum.cooldown.Milliseconds(),
		"wave", sum.wave,
		"premium", sum.premium,
		"exhausted", sum.exhausted,
	}
	if sum.reason != "" {
		attrs = append(attrs, "reason", sum.reason)
	}
	slog.Warn("telegram mtproto flood wait burst", attrs...)
}

type kindState struct {
	kind           rpcKind
	sem            chan struct{}
	limiter        *rpcRateLimiter
	maxConsecutive int
	maxWait        time.Duration
	margin         time.Duration
	backoffBase    time.Duration
	backoffMax     time.Duration
	maxPartRetries int
	nowFn          func() time.Time
	sleepFn        func(context.Context, time.Duration) error

	mu               sync.Mutex
	cooldownUntil    time.Time
	floodEpoch       uint64
	consecutiveWaves int
	lastFloodAt      time.Time
	burstActive      bool
	burstMethods     map[string]int
	burstCount       int
	burstMaxWait     int
	burstCooldown    time.Duration
	burstWave        int
	burstPremium     bool
}

type rpcGuardOptions struct {
	maxInFlightUpload   int
	maxInFlightDownload int
	uploadRate          float64
	downloadRate        float64
	maxConsecutive      int
	maxWait             time.Duration
	margin              time.Duration
	partMaxRetries      int
	partBackoffBase     time.Duration
	partBackoffMax      time.Duration
	nowFn               func() time.Time
	sleepFn             func(context.Context, time.Duration) error
}

type rpcGuard struct {
	upload   *kindState
	download *kindState
	control  *kindState
}

func newRPCGuard(opts rpcGuardOptions) *rpcGuard {
	if opts.nowFn == nil {
		opts.nowFn = time.Now
	}
	if opts.sleepFn == nil {
		opts.sleepFn = defaultSleep
	}
	if opts.maxConsecutive == 0 {
		opts.maxConsecutive = floodMaxConsecutiveNoProgress
	}
	if opts.maxWait == 0 {
		opts.maxWait = floodMaxWait
	}
	if opts.margin == 0 {
		opts.margin = floodWaitMargin
	}
	if opts.partMaxRetries == 0 {
		opts.partMaxRetries = uploadPartMaxRetries
	}
	if opts.partBackoffBase == 0 {
		opts.partBackoffBase = uploadPartBackoffBase
	}
	if opts.partBackoffMax == 0 {
		opts.partBackoffMax = uploadPartBackoffMax
	}
	var upSem, dlSem chan struct{}
	if opts.maxInFlightUpload > 0 {
		upSem = make(chan struct{}, opts.maxInFlightUpload)
	}
	if opts.maxInFlightDownload > 0 {
		dlSem = make(chan struct{}, opts.maxInFlightDownload)
	}
	makeState := func(kind rpcKind, sem chan struct{}, rate float64) *kindState {
		return &kindState{
			kind:           kind,
			sem:            sem,
			limiter:        newRPCRateLimiter(rate, opts.nowFn, opts.sleepFn),
			maxConsecutive: opts.maxConsecutive,
			maxWait:        opts.maxWait,
			margin:         opts.margin,
			backoffBase:    opts.partBackoffBase,
			backoffMax:     opts.partBackoffMax,
			maxPartRetries: opts.partMaxRetries,
			nowFn:          opts.nowFn,
			sleepFn:        opts.sleepFn,
		}
	}
	return &rpcGuard{
		upload:   makeState(rpcKindUpload, upSem, opts.uploadRate),
		download: makeState(rpcKindDownload, dlSem, opts.downloadRate),
		control:  makeState(rpcKindControl, nil, 0),
	}
}

func (g *rpcGuard) stateFor(method string) *kindState {
	switch classifyRPCMethod(method) {
	case rpcKindUpload:
		return g.upload
	case rpcKindDownload:
		return g.download
	default:
		return g.control
	}
}

func (g *rpcGuard) Middleware() telegram.MiddlewareFunc {
	return func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			method := telegram.MethodName(input)
			return g.stateFor(method).invoke(ctx, method, input, output, next)
		}
	}
}

func (g *rpcGuard) Wrap(next tg.Invoker) tg.Invoker {
	if g == nil || next == nil {
		return next
	}
	return g.Middleware().Handle(next)
}

func (s *kindState) acquireSem(ctx context.Context) error {
	if s.sem == nil {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	select {
	case s.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *kindState) releaseSem() {
	if s.sem == nil {
		return
	}
	<-s.sem
}

func (s *kindState) cooldownActive() bool {
	s.mu.Lock()
	active := s.nowFn().Before(s.cooldownUntil)
	s.mu.Unlock()
	return active
}

func (s *kindState) snapshotEpoch() uint64 {
	s.mu.Lock()
	epoch := s.floodEpoch
	s.mu.Unlock()
	return epoch
}

func (s *kindState) recordBurstLocked(method string, fw floodWaitInfo, cooldown time.Duration) {
	s.burstActive = true
	s.burstCount++
	if fw.Seconds > s.burstMaxWait {
		s.burstMaxWait = fw.Seconds
	}
	if cooldown > s.burstCooldown {
		s.burstCooldown = cooldown
	}
	if fw.Premium {
		s.burstPremium = true
	}
	s.burstWave = s.consecutiveWaves
	if s.burstMethods == nil {
		s.burstMethods = make(map[string]int)
	}
	if _, ok := s.burstMethods[method]; !ok && len(s.burstMethods) >= maxBurstMethodsTracked {
		s.burstMethods["other"]++
		return
	}
	s.burstMethods[method]++
}

func (s *kindState) takeBurstLocked(exhausted bool, reason string) *burstSummary {
	if !s.burstActive {
		return nil
	}
	sum := &burstSummary{
		kind:      s.kind,
		methods:   s.burstMethods,
		count:     s.burstCount,
		maxWait:   s.burstMaxWait,
		cooldown:  s.burstCooldown,
		wave:      s.burstWave,
		premium:   s.burstPremium,
		exhausted: exhausted,
		reason:    reason,
	}
	s.burstActive = false
	s.burstMethods = nil
	s.burstCount = 0
	s.burstMaxWait = 0
	s.burstCooldown = 0
	s.burstWave = 0
	s.burstPremium = false
	return sum
}

func (s *kindState) flushBurst(exhausted bool, reason string) {
	s.mu.Lock()
	sum := s.takeBurstLocked(exhausted, reason)
	s.mu.Unlock()
	logBurst(sum)
}

func (s *kindState) waitCooldown(ctx context.Context) error {
	for {
		s.mu.Lock()
		now := s.nowFn()
		wait := s.cooldownUntil.Sub(now)
		var sum *burstSummary
		if wait <= 0 && s.burstActive {
			sum = s.takeBurstLocked(false, "")
		}
		s.mu.Unlock()
		logBurst(sum)
		if wait <= 0 {
			return ctx.Err()
		}
		if err := s.sleepFn(ctx, wait); err != nil {
			s.flushBurst(false, "canceled")
			return err
		}
	}
}

func (s *kindState) onSuccess() {
	s.mu.Lock()
	s.consecutiveWaves = 0
	var sum *burstSummary
	if s.burstActive && !s.nowFn().Before(s.cooldownUntil) {
		sum = s.takeBurstLocked(false, "")
	}
	s.mu.Unlock()
	logBurst(sum)
}

func (s *kindState) recordFlood(sentEpoch uint64, method string, fw floodWaitInfo) (bool, string, *burstSummary) {
	now := s.nowFn()
	waitDur := time.Duration(fw.Seconds) * time.Second
	if waitDur < 0 {
		waitDur = 0
	}
	if s.maxWait > 0 && waitDur > s.maxWait {
		s.mu.Lock()
		s.recordBurstLocked(method, fw, waitDur)
		sum := s.takeBurstLocked(true, "max_wait_exceeded")
		s.mu.Unlock()
		return true, "max_wait_exceeded", sum
	}
	cooldown := waitDur + s.margin
	until := now.Add(cooldown)
	s.mu.Lock()
	if s.consecutiveWaves > 0 && !s.lastFloodAt.IsZero() && now.Sub(s.lastFloodAt) > s.maxWait && now.After(s.cooldownUntil) {
		s.consecutiveWaves = 0
	}
	s.lastFloodAt = now
	if until.After(s.cooldownUntil) {
		s.cooldownUntil = until
	}
	if sentEpoch == s.floodEpoch {
		s.floodEpoch++
		s.consecutiveWaves++
	}
	s.recordBurstLocked(method, fw, cooldown)
	var sum *burstSummary
	exhausted := false
	reason := ""
	if s.maxConsecutive > 0 && s.consecutiveWaves > s.maxConsecutive {
		exhausted = true
		reason = "consecutive_flood_limit"
		sum = s.takeBurstLocked(true, reason)
	}
	s.mu.Unlock()
	return exhausted, reason, sum
}

func (s *kindState) onFlood(sentEpoch uint64, method string, fw floodWaitInfo) (bool, string) {
	exhausted, reason, sum := s.recordFlood(sentEpoch, method, fw)
	logBurst(sum)
	return exhausted, reason
}

func (s *kindState) partBackoff(attempt int) time.Duration {
	if s.backoffBase <= 0 {
		return 0
	}
	shift := attempt - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 6 {
		shift = 6
	}
	d := s.backoffBase << shift
	if s.backoffMax > 0 && d > s.backoffMax {
		d = s.backoffMax
	}
	return d
}

func (s *kindState) invoke(ctx context.Context, method string, input bin.Encoder, output bin.Decoder, next tg.Invoker) error {
	partRetries := 0
	uploadPart := isUploadPartMethod(method)
	for {
		if err := s.waitCooldown(ctx); err != nil {
			return err
		}
		if s.limiter != nil {
			if err := s.limiter.wait(ctx); err != nil {
				return err
			}
			if err := s.waitCooldown(ctx); err != nil {
				return err
			}
		}
		if err := s.acquireSem(ctx); err != nil {
			return err
		}
		if s.cooldownActive() {
			s.releaseSem()
			continue
		}
		sentEpoch := s.snapshotEpoch()
		err := next.Invoke(ctx, input, output)
		if err == nil {
			s.releaseSem()
			s.onSuccess()
			return nil
		}
		if fw, ok := extractFloodWaitInfo(err); ok {
			if ctx.Err() != nil {
				s.releaseSem()
				return ctx.Err()
			}
			exhausted, _, sum := s.recordFlood(sentEpoch, method, fw)
			s.releaseSem()
			logBurst(sum)
			if exhausted {
				return &FloodError{Seconds: fw.Seconds, Premium: fw.Premium, Exhausted: true}
			}
			continue
		}
		s.releaseSem()
		if isTransportFlood(err) {
			slog.Warn("telegram mtproto transport flood (-429)", "kind", s.kind.String(), "method", method, "err", errString(err))
			return err
		}
		if dc, ok := extractFileMigrateDC(err); ok {
			slog.Warn("telegram mtproto file migrate", "kind", s.kind.String(), "method", method, "target_dc", dc, "err", errString(err))
			return err
		}
		if uploadPart && isRetryableUploadPartError(ctx, err) && partRetries < s.maxPartRetries {
			partRetries++
			delay := s.partBackoff(partRetries)
			slog.Warn("telegram upload part transient error; retrying",
				"method", method,
				"attempt", partRetries,
				"max_attempts", s.maxPartRetries,
				"backoff_ms", delay.Milliseconds(),
				"err", errString(err),
			)
			if serr := s.sleepFn(ctx, delay); serr != nil {
				return serr
			}
			continue
		}
		return err
	}
}

type guardedCDNProvider struct {
	client *telegram.Client
	guard  *rpcGuard
	open   func(ctx context.Context, dc int, max int64) (telegram.CloseInvoker, error)
}

func (p guardedCDNProvider) CDN(ctx context.Context, dc int, max int64) (downloader.CDN, io.Closer, error) {
	var (
		inv telegram.CloseInvoker
		err error
	)
	if p.open != nil {
		inv, err = p.open(ctx, dc, max)
	} else {
		inv, err = p.client.CDN(ctx, dc, max)
	}
	if err != nil {
		return nil, nil, err
	}
	if inv == nil {
		return nil, nil, errors.New("telegram CDN pool returned nil invoker")
	}
	if p.guard != nil {
		return tg.NewClient(p.guard.Wrap(inv)), inv, nil
	}
	return tg.NewClient(inv), inv, nil
}
