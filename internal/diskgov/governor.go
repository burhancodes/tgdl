package diskgov

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/burhanverse/tgdl/internal/fsutil"
	"github.com/burhanverse/tgdl/internal/status"
)

var (
	ErrFileTooLargeForDisk = errors.New("file exceeds available disk space")
	ErrDiskSpaceExhausted  = errors.New("free disk space below minimum limit")
	ErrPreflightFailed     = errors.New("insufficient disk space for job")
)

const (
	defaultReprobeInterval = 5 * time.Minute
	ewmaAlpha              = 0.35
)

type Gate interface {
	Wait(ctx context.Context) error
	ThrottleRate() int64
	CheckIncoming(size int64) error
	CheckPreflight(totalSize int64, isTorrent bool) error
	CheckHardFloor() error
	RecordDownloaded(n int64)
	Mode() Mode
	MaxPause(isSubproc bool) time.Duration
	IsWaitAll() bool
}

type JobSpec struct {
	ID           string
	Dest         string
	Extract      string
	WaitAll      bool
	OnDiskSample func(totalBytes int64, newestFile string)
	OnModeChange func(mode Mode, backlogBytes int64, throttleBps int64, reason string)
	OnHardFail   func(reason string)
}

type StatusSnapshot struct {
	Mode          Mode
	HeadroomBytes int64
	BacklogBytes  int64
	FreeBytes     int64
	FloorBytes    int64
	CapBytes      int64
	DownloadBps   float64
	UploadBps     float64
	Policy        Policy
}

type StatsSnapshot struct {
	MinFreeBytes       int64
	PauseEpisodes      int64
	TotalPauseDuration time.Duration
}

type Options struct {
	DownloadsDir     string
	FloorFunc        func() int64
	CapFunc          func() int64
	SpeedLimitFunc   func() int64
	ProbeFunc        func(string) (fsutil.DiskStats, error)
	NowFunc          func() time.Time
	FastTickOverride time.Duration
	WalkTickOverride time.Duration
	ReprobeInterval  time.Duration
}

type jobEntry struct {
	spec             JobSpec
	downloading      bool
	uploaderRunning  bool
	onDiskBytes      int64
	drainableBacklog int64
	fileCount        int
	mode             Mode
	throttleBps      int64
	hardFailed       bool
}

type Governor struct {
	opts Options

	mu                 sync.Mutex
	policy             Policy
	calibrated         bool
	globalMode         Mode
	freeBytes          int64
	backlogBytes       int64
	drainableBacklog   int64
	lastWalkBacklog    int64
	lastWalkFileCount  int
	dlSinceWalk        int64
	ulSinceWalk        int64
	dlRateBps          float64
	ulRateBps          float64
	dlRateInit         bool
	ulRateInit         bool
	lastRateAt         time.Time
	lastReprobeAt      time.Time
	minFreeBytes       int64
	hasMinFree         bool
	pauseEpisodes      int64
	totalPauseDuration time.Duration
	jobs               map[string]*jobEntry
	wakeCh             chan struct{}

	dlBytesTick atomic.Int64
	ulBytesTick atomic.Int64
	pokeCh      chan struct{}
}

func NewGovernor(opts Options) *Governor {
	if opts.ProbeFunc == nil {
		opts.ProbeFunc = fsutil.DiskSpace
	}
	if opts.NowFunc == nil {
		opts.NowFunc = time.Now
	}
	if opts.ReprobeInterval <= 0 {
		opts.ReprobeInterval = defaultReprobeInterval
	}
	return &Governor{
		opts:   opts,
		jobs:   make(map[string]*jobEntry),
		wakeCh: make(chan struct{}),
		pokeCh: make(chan struct{}, 1),
	}
}

func (g *Governor) floor() int64 {
	if g.opts.FloorFunc != nil {
		return max(int64(0), g.opts.FloorFunc())
	}
	return 0
}

func (g *Governor) capBytes() int64 {
	if g.opts.CapFunc != nil {
		return max(int64(0), g.opts.CapFunc())
	}
	return 0
}

func (g *Governor) maxSpeed() int64 {
	if g.opts.SpeedLimitFunc != nil {
		return max(int64(0), g.opts.SpeedLimitFunc())
	}
	return 0
}

func dirSizeWalk(root string) (total int64, drainable int64, count int, newest string) {
	if root == "" {
		return 0, 0, 0, ""
	}
	var newestTime time.Time
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if fsutil.ShouldIgnoreName(d.Name()) && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		sz := info.Size()
		if sz <= 0 {
			return nil
		}
		total += sz
		if !fsutil.ShouldIgnoreName(d.Name()) {
			drainable += sz
			count++
			mt := info.ModTime()
			if mt.After(newestTime) {
				newestTime = mt
				newest = d.Name()
			}
		}
		return nil
	})
	return total, drainable, count, newest
}

func (g *Governor) ProbeAndCalibrate() Policy {
	stats, err := g.opts.ProbeFunc(g.opts.DownloadsDir)
	initialBacklog, _, _, _ := dirSizeWalk(g.opts.DownloadsDir)
	probe := DiskProbe{
		TotalBytes:   int64(stats.Total),
		FreeBytes:    int64(stats.Free),
		BacklogBytes: initialBacklog,
		Err:          err,
	}
	floor := g.floor()
	capB := g.capBytes()
	pol := Calibrate(probe, floor, capB)
	now := g.opts.NowFunc()

	g.mu.Lock()
	g.policy = pol
	g.calibrated = true
	g.lastReprobeAt = now
	if err == nil {
		g.freeBytes = probe.FreeBytes
		if !g.hasMinFree || probe.FreeBytes < g.minFreeBytes {
			g.minFreeBytes = probe.FreeBytes
			g.hasMinFree = true
		}
	}
	g.backlogBytes = initialBacklog
	g.lastWalkBacklog = initialBacklog
	g.mu.Unlock()

	if pol.Fallback {
		slog.Warn("disk governor probe failed; using conservative fallback policy",
			"err", err,
			"floor", pol.FloorBytes,
			"pause_margin", pol.PauseMargin,
			"resume_margin", pol.ResumeMargin,
			"throttle_band", pol.ThrottleBand,
			"poll_interval", pol.PollInterval,
		)
	} else {
		if pol.DegradedTinyDisk {
			slog.Warn("disk governor detected tiny usable space; using degraded margins",
				"total", pol.TotalBytes,
				"usable", pol.UsableBytes,
				"floor", pol.FloorBytes,
			)
		}
		slog.Info("disk governor calibrated",
			"total", pol.TotalBytes,
			"free", probe.FreeBytes,
			"floor", pol.FloorBytes,
			"cap", pol.CapBytes,
			"initial_backlog", initialBacklog,
			"pause_margin", pol.PauseMargin,
			"resume_margin", pol.ResumeMargin,
			"throttle_band", pol.ThrottleBand,
			"poll_interval", pol.PollInterval,
		)
	}
	return pol
}

func (g *Governor) RecalibrateIfIdle() bool {
	g.mu.Lock()
	paused := g.globalMode == ModePause
	if !paused {
		for _, j := range g.jobs {
			if j.mode == ModePause {
				paused = true
				break
			}
		}
	}
	prevPol := g.policy
	calibrated := g.calibrated
	g.mu.Unlock()

	if paused {
		return false
	}

	stats, err := g.opts.ProbeFunc(g.opts.DownloadsDir)
	floor := g.floor()
	capB := g.capBytes()
	probe := DiskProbe{
		TotalBytes: int64(stats.Total),
		FreeBytes:  int64(stats.Free),
		Err:        err,
	}
	nextPol := Calibrate(probe, floor, capB)
	now := g.opts.NowFunc()

	g.mu.Lock()
	g.lastReprobeAt = now
	if err == nil {
		g.freeBytes = probe.FreeBytes
	}
	changed := !calibrated ||
		prevPol.TotalBytes != nextPol.TotalBytes ||
		prevPol.FloorBytes != nextPol.FloorBytes ||
		prevPol.CapBytes != nextPol.CapBytes
	if changed {
		g.policy = nextPol
		g.calibrated = true
	}
	g.mu.Unlock()

	if changed {
		slog.Info("disk governor recalibrated",
			"total", nextPol.TotalBytes,
			"free", probe.FreeBytes,
			"floor", nextPol.FloorBytes,
			"cap", nextPol.CapBytes,
			"pause_margin", nextPol.PauseMargin,
			"resume_margin", nextPol.ResumeMargin,
			"throttle_band", nextPol.ThrottleBand,
			"poll_interval", nextPol.PollInterval,
		)
	}
	return changed
}

func (g *Governor) OnJobStart() {
	g.RecalibrateIfIdle()
}

func (g *Governor) CheckFreeBeforeDownload() error {
	floor := g.floor()
	if floor <= 0 {
		return nil
	}
	stats, err := g.opts.ProbeFunc(g.opts.DownloadsDir)
	if err != nil {
		return nil
	}
	if int64(stats.Free) < floor {
		return fmt.Errorf("insufficient free disk space before download: %s free, %s required",
			status.Size(float64(stats.Free)), status.Size(float64(floor)))
	}
	return nil
}

func (g *Governor) Start(ctx context.Context) {
	g.mu.Lock()
	calibrated := g.calibrated
	g.mu.Unlock()
	if !calibrated {
		g.ProbeAndCalibrate()
	}

	fastInt, walkInt := g.nextIntervals()
	fastTimer := time.NewTimer(fastInt)
	walkTimer := time.NewTimer(walkInt)
	defer fastTimer.Stop()
	defer walkTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			g.wakeAll()
			return
		case <-g.pokeCh:
			g.step(false)
		case <-fastTimer.C:
			g.step(false)
			fastInt, _ = g.nextIntervals()
			fastTimer.Reset(fastInt)
		case <-walkTimer.C:
			g.step(true)
			_, walkInt = g.nextIntervals()
			walkTimer.Reset(walkInt)
		}
	}
}

func (g *Governor) nextIntervals() (time.Duration, time.Duration) {
	g.mu.Lock()
	pol := g.policy
	dlRate := g.dlRateBps
	fc := g.lastWalkFileCount
	g.mu.Unlock()

	fast, walk := pol.EffectivePollIntervals(dlRate, fc)
	if g.opts.FastTickOverride > 0 {
		fast = g.opts.FastTickOverride
	}
	if g.opts.WalkTickOverride > 0 {
		walk = g.opts.WalkTickOverride
	}
	return fast, walk
}

func (g *Governor) poke() {
	select {
	case g.pokeCh <- struct{}{}:
	default:
	}
}

func (g *Governor) wakeAll() {
	g.mu.Lock()
	ch := g.wakeCh
	g.wakeCh = make(chan struct{})
	g.mu.Unlock()
	close(ch)
}

func (g *Governor) RegisterJob(spec JobSpec) Gate {
	g.mu.Lock()
	g.jobs[spec.ID] = &jobEntry{
		spec: spec,
		mode: ModeRun,
	}
	g.mu.Unlock()
	g.poke()
	return &jobGate{gov: g, id: spec.ID, waitAll: spec.WaitAll}
}

func (g *Governor) UnregisterJob(id string) {
	g.mu.Lock()
	delete(g.jobs, id)
	g.mu.Unlock()
	g.poke()
}

func (g *Governor) SetDownloading(id string, on bool) {
	g.mu.Lock()
	if j, ok := g.jobs[id]; ok {
		j.downloading = on
	}
	g.mu.Unlock()
	g.poke()
}

func (g *Governor) SetUploaderRunning(id string, on bool) {
	g.mu.Lock()
	if j, ok := g.jobs[id]; ok {
		j.uploaderRunning = on
	}
	g.mu.Unlock()
	g.poke()
}

func (g *Governor) RecordUploadDrained(id string, bytes int64) {
	if bytes > 0 {
		g.ulBytesTick.Add(bytes)
		g.mu.Lock()
		g.ulSinceWalk += bytes
		if j, ok := g.jobs[id]; ok {
			j.onDiskBytes = max(int64(0), j.onDiskBytes-bytes)
			j.drainableBacklog = max(int64(0), j.drainableBacklog-bytes)
		}
		g.mu.Unlock()
	}
	g.poke()
}

func (g *Governor) IsPaused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.globalMode == ModePause {
		return true
	}
	for _, j := range g.jobs {
		if j.mode == ModePause {
			return true
		}
	}
	return false
}

func (g *Governor) Status() StatusSnapshot {
	g.mu.Lock()
	defer g.mu.Unlock()
	headroom := g.freeBytes - g.policy.FloorBytes
	return StatusSnapshot{
		Mode:          g.globalMode,
		HeadroomBytes: headroom,
		BacklogBytes:  g.backlogBytes,
		FreeBytes:     g.freeBytes,
		FloorBytes:    g.policy.FloorBytes,
		CapBytes:      g.policy.CapBytes,
		DownloadBps:   g.dlRateBps,
		UploadBps:     g.ulRateBps,
		Policy:        g.policy,
	}
}

func (g *Governor) Stats() StatsSnapshot {
	g.mu.Lock()
	defer g.mu.Unlock()
	return StatsSnapshot{
		MinFreeBytes:       g.minFreeBytes,
		PauseEpisodes:      g.pauseEpisodes,
		TotalPauseDuration: g.totalPauseDuration,
	}
}

func (g *Governor) step(doWalk bool) {
	now := g.opts.NowFunc()

	g.mu.Lock()
	needReprobe := !g.lastReprobeAt.IsZero() && now.Sub(g.lastReprobeAt) >= g.opts.ReprobeInterval
	g.mu.Unlock()
	if needReprobe {
		g.RecalibrateIfIdle()
	}

	type diskSample struct {
		id         string
		totalBytes int64
		newest     string
		cb         func(int64, string)
	}
	var samples []diskSample

	if doWalk {
		g.mu.Lock()
		specs := make([]JobSpec, 0, len(g.jobs))
		for _, j := range g.jobs {
			specs = append(specs, j.spec)
		}
		g.mu.Unlock()

		sort.Slice(specs, func(i, j int) bool { return specs[i].ID < specs[j].ID })

		activeTopDirs := make(map[string]bool, len(specs)*3)
		perJob := make(map[string]struct {
			total     int64
			drainable int64
			count     int
			newest    string
		}, len(specs))

		var sumTotal, sumDrainable int64
		var sumCount int
		for _, sp := range specs {
			t1, d1, c1, newest := dirSizeWalk(sp.Dest)
			t2, d2, c2, _ := dirSizeWalk(sp.Extract)
			tot := t1 + t2
			dr := d1 + d2
			cnt := c1 + c2
			perJob[sp.ID] = struct {
				total     int64
				drainable int64
				count     int
				newest    string
			}{total: tot, drainable: dr, count: cnt, newest: newest}
			sumTotal += tot
			sumDrainable += dr
			sumCount += cnt
			if sp.Dest != "" {
				activeTopDirs[filepath.Base(sp.Dest)] = true
				activeTopDirs[filepath.Base(sp.Dest)+"_pd_temp"] = true
			}
			if sp.Extract != "" {
				activeTopDirs[filepath.Base(sp.Extract)] = true
			}
		}

		var orphanBytes int64
		if g.opts.DownloadsDir != "" {
			if entries, err := os.ReadDir(g.opts.DownloadsDir); err == nil {
				for _, e := range entries {
					if activeTopDirs[e.Name()] {
						continue
					}
					p := filepath.Join(g.opts.DownloadsDir, e.Name())
					if e.IsDir() {
						sz, _, _, _ := dirSizeWalk(p)
						orphanBytes += sz
					} else if info, ierr := e.Info(); ierr == nil {
						orphanBytes += info.Size()
					}
				}
			}
		}

		g.mu.Lock()
		for id, j := range g.jobs {
			if res, ok := perJob[id]; ok {
				j.onDiskBytes = res.total
				j.drainableBacklog = res.drainable
				j.fileCount = res.count
				if j.spec.OnDiskSample != nil {
					samples = append(samples, diskSample{
						id:         id,
						totalBytes: res.total,
						newest:     res.newest,
						cb:         j.spec.OnDiskSample,
					})
				}
			}
		}
		g.lastWalkBacklog = sumTotal + orphanBytes
		g.lastWalkFileCount = sumCount
		g.drainableBacklog = sumDrainable
		g.dlSinceWalk = 0
		g.ulSinceWalk = 0
		g.mu.Unlock()
	}

	for _, s := range samples {
		s.cb(s.totalBytes, s.newest)
	}

	stats, probeErr := g.opts.ProbeFunc(g.opts.DownloadsDir)
	dlDelta := g.dlBytesTick.Swap(0)
	ulDelta := g.ulBytesTick.Swap(0)

	g.mu.Lock()
	if probeErr == nil {
		g.freeBytes = int64(stats.Free)
		if !g.hasMinFree || g.freeBytes < g.minFreeBytes {
			g.minFreeBytes = g.freeBytes
			g.hasMinFree = true
		}
	}
	if !g.lastRateAt.IsZero() {
		dt := now.Sub(g.lastRateAt).Seconds()
		if dt >= 0.05 {
			instDL := float64(dlDelta) / dt
			instUL := float64(ulDelta) / dt
			if g.dlRateInit {
				g.dlRateBps = ewmaAlpha*instDL + (1-ewmaAlpha)*g.dlRateBps
			} else {
				g.dlRateBps = instDL
				g.dlRateInit = true
			}
			if g.ulRateInit {
				g.ulRateBps = ewmaAlpha*instUL + (1-ewmaAlpha)*g.ulRateBps
			} else {
				g.ulRateBps = instUL
				g.ulRateInit = true
			}
			g.lastRateAt = now
		}
	} else {
		g.lastRateAt = now
	}

	estBacklog := g.lastWalkBacklog + g.dlSinceWalk - g.ulSinceWalk
	if estBacklog < 0 {
		estBacklog = 0
	}
	g.backlogBytes = estBacklog

	uploaderActive := false
	jobMetrics := make([]JobMetrics, 0, len(g.jobs))
	for _, j := range g.jobs {
		if j.uploaderRunning && j.drainableBacklog > 0 {
			uploaderActive = true
		}
		jobMetrics = append(jobMetrics, JobMetrics{
			ID:               j.spec.ID,
			BacklogBytes:     j.onDiskBytes,
			DrainableBacklog: j.drainableBacklog,
			Downloading:      j.downloading,
			WaitAll:          j.spec.WaitAll,
			CurrentlyPaused:  j.mode == ModePause,
		})
	}

	in := DecideInput{
		Policy:           g.policy,
		CurrentMode:      g.globalMode,
		FreeBytes:        g.freeBytes,
		BacklogBytes:     g.backlogBytes,
		DrainableBacklog: g.drainableBacklog,
		UploaderActive:   uploaderActive,
		DownloadRateBps:  g.dlRateBps,
		UploadDrainBps:   g.ulRateBps,
		MaxSpeedBps:      g.maxSpeed(),
	}

	globalDec := Decide(in)
	prevGlobal := g.globalMode
	g.globalMode = globalDec.Mode
	pol := g.policy
	perJobDec := AssignJobModes(globalDec, in, jobMetrics)

	type modeEvent struct {
		cb       func(Mode, int64, int64, string)
		mode     Mode
		backlog  int64
		throttle int64
		reason   string
	}
	type failEvent struct {
		cb     func(string)
		reason string
	}
	var modeEvents []modeEvent
	var failEvents []failEvent
	needWake := false

	for id, jd := range perJobDec {
		j, ok := g.jobs[id]
		if !ok {
			continue
		}
		if jd.HardFail && !j.hardFailed {
			j.hardFailed = true
			if j.spec.OnHardFail != nil {
				failEvents = append(failEvents, failEvent{cb: j.spec.OnHardFail, reason: jd.Reason})
			}
			continue
		}
		if j.mode == ModePause && jd.Mode != ModePause {
			needWake = true
		}
		if j.mode != jd.Mode || (jd.Mode == ModeThrottle && j.throttleBps != jd.ThrottleBps) {
			j.mode = jd.Mode
			j.throttleBps = jd.ThrottleBps
			if j.spec.OnModeChange != nil {
				modeEvents = append(modeEvents, modeEvent{
					cb:       j.spec.OnModeChange,
					mode:     jd.Mode,
					backlog:  g.backlogBytes,
					throttle: jd.ThrottleBps,
					reason:   jd.Reason,
				})
			}
		}
	}

	var wakeCh chan struct{}
	if needWake {
		wakeCh = g.wakeCh
		g.wakeCh = make(chan struct{})
	}
	freeNow := g.freeBytes
	backlogNow := g.backlogBytes
	dlRateNow := g.dlRateBps
	ulRateNow := g.ulRateBps
	g.mu.Unlock()

	if wakeCh != nil {
		close(wakeCh)
	}

	if prevGlobal != globalDec.Mode {
		slog.Debug("disk governor mode changed",
			"from", prevGlobal.String(),
			"to", globalDec.Mode.String(),
			"reason", globalDec.Reason,
			"free_bytes", freeNow,
			"headroom_bytes", freeNow-pol.FloorBytes,
			"backlog_bytes", backlogNow,
			"dl_bps", int64(dlRateNow),
			"ul_bps", int64(ulRateNow),
			"throttle_bps", globalDec.ThrottleBps,
			"policy_pause_margin", pol.PauseMargin,
			"policy_resume_margin", pol.ResumeMargin,
			"policy_throttle_band", pol.ThrottleBand,
			"policy_poll_interval", pol.PollInterval,
			"policy_max_pause", pol.MaxPause,
		)
	}

	for _, ev := range modeEvents {
		ev.cb(ev.mode, ev.backlog, ev.throttle, ev.reason)
	}
	for _, ev := range failEvents {
		ev.cb(ev.reason)
	}
}

type jobGate struct {
	gov     *Governor
	id      string
	waitAll bool
}

func (g *jobGate) IsWaitAll() bool {
	return g.waitAll
}

func (g *jobGate) Mode() Mode {
	g.gov.mu.Lock()
	defer g.gov.mu.Unlock()
	if j, ok := g.gov.jobs[g.id]; ok {
		return j.mode
	}
	return g.gov.globalMode
}

func (g *jobGate) ThrottleRate() int64 {
	g.gov.mu.Lock()
	defer g.gov.mu.Unlock()
	if j, ok := g.gov.jobs[g.id]; ok && j.mode == ModeThrottle {
		return j.throttleBps
	}
	return 0
}

func (g *jobGate) MaxPause(isSubproc bool) time.Duration {
	g.gov.mu.Lock()
	pol := g.gov.policy
	backlog := g.gov.backlogBytes
	ulRate := g.gov.ulRateBps
	g.gov.mu.Unlock()
	return pol.AdaptiveMaxPause(backlog, ulRate, isSubproc)
}

func (g *jobGate) RecordDownloaded(n int64) {
	if n <= 0 {
		return
	}
	g.gov.dlBytesTick.Add(n)
	g.gov.mu.Lock()
	g.gov.dlSinceWalk += n
	if j, ok := g.gov.jobs[g.id]; ok {
		j.onDiskBytes += n
	}
	g.gov.mu.Unlock()
}

func (g *jobGate) CheckHardFloor() error {
	stats, err := g.gov.opts.ProbeFunc(g.gov.opts.DownloadsDir)
	if err != nil {
		return nil
	}
	floor := g.gov.floor()
	if floor > 0 && int64(stats.Free) < floor {
		return fmt.Errorf("%w: %s free < %s required",
			ErrDiskSpaceExhausted, status.Size(float64(stats.Free)), status.Size(float64(floor)))
	}
	return nil
}

func (g *jobGate) CheckPreflight(totalSize int64, isTorrent bool) error {
	if totalSize <= 0 {
		return nil
	}
	stats, err := g.gov.opts.ProbeFunc(g.gov.opts.DownloadsDir)
	g.gov.mu.Lock()
	free := g.gov.freeBytes
	pol := g.gov.policy
	backlog := g.gov.backlogBytes
	g.gov.mu.Unlock()
	if err == nil {
		free = int64(stats.Free)
	}
	headroom := free - pol.FloorBytes
	if totalSize > headroom {
		hint := ""
		if isTorrent {
			hint = " (use --select to pick specific files)"
		}
		return fmt.Errorf("%w: needs %s, only %s usable headroom available (%s free, %s floor)%s",
			ErrPreflightFailed,
			status.Size(float64(totalSize)),
			status.Size(float64(max(int64(0), headroom))),
			status.Size(float64(free)),
			status.Size(float64(pol.FloorBytes)),
			hint,
		)
	}
	if pol.CapBytes > 0 && backlog+totalSize > pol.CapBytes {
		hint := ""
		if isTorrent {
			hint = " (use --select to pick specific files)"
		}
		return fmt.Errorf("%w: needs %s + %s current backlog, exceeds MAX_TOTAL_DOWNLOADS_BYTES (%s)%s",
			ErrPreflightFailed,
			status.Size(float64(totalSize)),
			status.Size(float64(backlog)),
			status.Size(float64(pol.CapBytes)),
			hint,
		)
	}
	return nil
}

func (g *jobGate) CheckIncoming(size int64) error {
	if size <= 0 {
		return nil
	}
	stats, err := g.gov.opts.ProbeFunc(g.gov.opts.DownloadsDir)
	g.gov.mu.Lock()
	free := g.gov.freeBytes
	if err == nil {
		free = int64(stats.Free)
	}
	in := DecideInput{
		Policy:           g.gov.policy,
		CurrentMode:      g.gov.globalMode,
		FreeBytes:        free,
		BacklogBytes:     g.gov.backlogBytes,
		DrainableBacklog: g.gov.drainableBacklog,
		DownloadRateBps:  g.gov.dlRateBps,
		UploadDrainBps:   g.gov.ulRateBps,
		MaxSpeedBps:      g.gov.maxSpeed(),
		IncomingFileSize: size,
	}
	g.gov.mu.Unlock()

	dec := Decide(in)
	if dec.SkipIncoming {
		return fmt.Errorf("%w: %s", ErrFileTooLargeForDisk, dec.Reason)
	}
	return nil
}

func (g *jobGate) Wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	g.gov.mu.Lock()
	j, ok := g.gov.jobs[g.id]
	paused := ok && j.mode == ModePause && !g.waitAll
	if !paused {
		g.gov.mu.Unlock()
		return nil
	}
	g.gov.pauseEpisodes++
	started := g.gov.opts.NowFunc()
	maxPause := g.gov.policy.AdaptiveMaxPause(g.gov.backlogBytes, g.gov.ulRateBps, false)
	wakeCh := g.gov.wakeCh
	g.gov.mu.Unlock()

	defer func() {
		elapsed := g.gov.opts.NowFunc().Sub(started)
		if elapsed > 0 {
			g.gov.mu.Lock()
			g.gov.totalPauseDuration += elapsed
			g.gov.mu.Unlock()
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if g.gov.opts.NowFunc().Sub(started) >= maxPause {
			if herr := g.CheckHardFloor(); herr != nil {
				return herr
			}
			slog.Warn("disk governor pause episode exceeded max duration; resuming download",
				"job", g.id,
				"max_pause", maxPause,
			)
			return nil
		}
		t := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-wakeCh:
			t.Stop()
		case <-t.C:
		}

		g.gov.mu.Lock()
		j, ok = g.gov.jobs[g.id]
		if !ok || j.mode != ModePause {
			g.gov.mu.Unlock()
			return nil
		}
		wakeCh = g.gov.wakeCh
		g.gov.mu.Unlock()
	}
}
