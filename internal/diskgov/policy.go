package diskgov

import "time"

type Mode uint8

const (
	ModeRun Mode = iota
	ModeThrottle
	ModePause
)

func (m Mode) String() string {
	switch m {
	case ModeRun:
		return "running"
	case ModeThrottle:
		return "throttled"
	case ModePause:
		return "paused"
	default:
		return "unknown"
	}
}

const (
	KiB int64 = 1 << 10
	MiB int64 = 1 << 20
	GiB int64 = 1 << 30

	PauseUsableFrac        = 0.08
	PauseMarginMin         = 512 * MiB
	PauseMarginMax         = 10 * GiB
	HysteresisUsableFrac   = 0.06
	HysteresisMin          = 256 * MiB
	HysteresisMax          = 8 * GiB
	TinyDiskUsableLimit    = 2 * GiB
	TinyPauseFrac          = 0.25
	TinyResumeFrac         = 0.40
	TinyThrottleBandFrac   = 0.25
	FallbackPauseMargin    = 1 * GiB
	FallbackResumeMargin   = 1536 * MiB
	FallbackThrottleBand   = 1 * GiB
	MinThrottleBps         = 256 * KiB
	DefaultRefSpeedBps     = 20 * MiB
	SmallDiskLimit         = 20 * GiB
	LargeDiskLimit         = 200 * GiB
	SmallDiskPollInterval  = 1 * time.Second
	MediumDiskPollInterval = 2 * time.Second
	LargeDiskPollInterval  = 3 * time.Second
	SmallDiskFastPoll      = 500 * time.Millisecond
	MediumDiskFastPoll     = 1 * time.Second
	LargeDiskFastPoll      = 2 * time.Second
	HighRateFastPollBps    = 20 * float64(MiB)
	MinPauseEpisode        = 30 * time.Second
	DefaultPauseEpisode    = 2 * time.Minute
	SmallDiskMaxPause      = 3 * time.Minute
	MediumDiskMaxPause     = 4 * time.Minute
	LargeDiskMaxPause      = 5 * time.Minute
	SubprocMaxPauseCeiling = 2 * time.Minute
	SafetyWindow           = 30 * time.Second
)

type DiskProbe struct {
	TotalBytes   int64
	FreeBytes    int64
	BacklogBytes int64
	Err          error
}

type Policy struct {
	TotalBytes       int64
	FloorBytes       int64
	CapBytes         int64
	UsableBytes      int64
	PauseMargin      int64
	ResumeMargin     int64
	ThrottleBand     int64
	CapPauseMargin   int64
	CapResumeMargin  int64
	CapThrottleBand  int64
	PollInterval     time.Duration
	FastPollInterval time.Duration
	MaxPause         time.Duration
	MinPauseEpisode  time.Duration
	SafetyWindow     time.Duration
	DegradedTinyDisk bool
	Fallback         bool
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func deriveMargins(budget int64) (pauseMargin, resumeMargin, throttleBand int64, tiny bool) {
	if budget <= 0 {
		return 0, 0, 0, true
	}
	if budget < TinyDiskUsableLimit {
		pauseMargin = max(int64(1), int64(float64(budget)*TinyPauseFrac))
		resumeMargin = min(budget, max(pauseMargin+1, int64(float64(budget)*TinyResumeFrac)))
		throttleBand = min(budget-pauseMargin, max(int64(1), int64(float64(budget)*TinyThrottleBandFrac)))
		return pauseMargin, resumeMargin, throttleBand, true
	}
	pauseMargin = clampInt64(int64(float64(budget)*PauseUsableFrac), PauseMarginMin, PauseMarginMax)
	hyst := clampInt64(int64(float64(budget)*HysteresisUsableFrac), HysteresisMin, HysteresisMax)
	resumeMargin = pauseMargin + hyst
	throttleBand = pauseMargin
	return pauseMargin, resumeMargin, throttleBand, false
}

func Calibrate(probe DiskProbe, floor int64, capBytes int64) Policy {
	if floor < 0 {
		floor = 0
	}
	if capBytes < 0 {
		capBytes = 0
	}
	if probe.Err != nil || probe.TotalBytes <= 0 {
		p := Policy{
			FloorBytes:       floor,
			CapBytes:         capBytes,
			PauseMargin:      FallbackPauseMargin,
			ResumeMargin:     FallbackResumeMargin,
			ThrottleBand:     FallbackThrottleBand,
			PollInterval:     MediumDiskPollInterval,
			FastPollInterval: SmallDiskFastPoll,
			MaxPause:         MediumDiskMaxPause,
			MinPauseEpisode:  MinPauseEpisode,
			SafetyWindow:     SafetyWindow,
			Fallback:         true,
		}
		if capBytes > 0 {
			p.CapPauseMargin, p.CapResumeMargin, p.CapThrottleBand, _ = deriveMargins(capBytes)
		}
		return p
	}

	usable := probe.TotalBytes - floor
	if usable < 0 {
		usable = 0
	}
	pauseM, resumeM, band, tiny := deriveMargins(usable)

	var pollInt, fastInt, maxPause time.Duration
	switch {
	case usable <= SmallDiskLimit:
		pollInt = SmallDiskPollInterval
		fastInt = SmallDiskFastPoll
		if tiny {
			maxPause = SmallDiskMaxPause
		} else {
			maxPause = MediumDiskMaxPause
		}
	case usable <= LargeDiskLimit:
		pollInt = MediumDiskPollInterval
		fastInt = MediumDiskFastPoll
		maxPause = MediumDiskMaxPause
	default:
		pollInt = LargeDiskPollInterval
		fastInt = LargeDiskFastPoll
		maxPause = LargeDiskMaxPause
	}

	p := Policy{
		TotalBytes:       probe.TotalBytes,
		FloorBytes:       floor,
		CapBytes:         capBytes,
		UsableBytes:      usable,
		PauseMargin:      pauseM,
		ResumeMargin:     resumeM,
		ThrottleBand:     band,
		PollInterval:     pollInt,
		FastPollInterval: fastInt,
		MaxPause:         maxPause,
		MinPauseEpisode:  MinPauseEpisode,
		SafetyWindow:     SafetyWindow,
		DegradedTinyDisk: tiny,
	}
	if capBytes > 0 {
		p.CapPauseMargin, p.CapResumeMargin, p.CapThrottleBand, _ = deriveMargins(capBytes)
	}
	return p
}

func (p Policy) AdaptiveMaxPause(backlog int64, drainRateBps float64, isSubproc bool) time.Duration {
	bytesToDrain := max(backlog, p.ResumeMargin-p.PauseMargin)
	var est time.Duration
	if drainRateBps > 0 && bytesToDrain > 0 {
		est = time.Duration(float64(bytesToDrain) / drainRateBps * float64(time.Second) * 1.5)
	} else {
		est = DefaultPauseEpisode
	}
	ceil := p.MaxPause
	if ceil <= 0 {
		ceil = MediumDiskMaxPause
	}
	if isSubproc && ceil > SubprocMaxPauseCeiling {
		ceil = SubprocMaxPauseCeiling
	}
	minEp := p.MinPauseEpisode
	if minEp <= 0 {
		minEp = MinPauseEpisode
	}
	if ceil < minEp {
		return ceil
	}
	if est < minEp {
		return minEp
	}
	if est > ceil {
		return ceil
	}
	return est
}

func (p Policy) EffectivePollIntervals(dlRateBps float64, fileCount int) (fast, walk time.Duration) {
	fast = p.FastPollInterval
	if fast <= 0 {
		fast = MediumDiskFastPoll
	}
	if dlRateBps >= HighRateFastPollBps && SmallDiskFastPoll < fast {
		fast = SmallDiskFastPoll
	}
	baseWalk := p.PollInterval
	if baseWalk <= 0 {
		baseWalk = MediumDiskPollInterval
	}
	if fileCount < 500 {
		walk = baseWalk
	} else if fileCount >= 5000 {
		walk = 10 * time.Second
	} else {
		frac := float64(fileCount-500) / 4500.0
		walk = baseWalk + time.Duration(frac*float64(10*time.Second-baseWalk))
	}
	return fast, walk
}

func EffectiveRate(configLimit, govThrottle int64) int64 {
	if govThrottle <= 0 {
		return configLimit
	}
	if configLimit <= 0 {
		return govThrottle
	}
	if govThrottle < configLimit {
		return govThrottle
	}
	return configLimit
}
