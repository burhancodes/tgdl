package diskgov

import (
	"sort"
	"time"
)

type DecideInput struct {
	Policy           Policy
	CurrentMode      Mode
	FreeBytes        int64
	BacklogBytes     int64
	DrainableBacklog int64
	UploaderActive   bool
	DownloadRateBps  float64
	UploadDrainBps   float64
	MaxSpeedBps      int64
	IncomingFileSize int64
}

type Decision struct {
	Mode         Mode
	ThrottleBps  int64
	HardFail     bool
	SkipIncoming bool
	Severe       bool
	Reason       string
}

type JobMetrics struct {
	ID               string
	BacklogBytes     int64
	DrainableBacklog int64
	Downloading      bool
	WaitAll          bool
	CurrentlyPaused  bool
}

type JobDecision struct {
	Mode        Mode
	ThrottleBps int64
	HardFail    bool
	Reason      string
}

type constraintResult struct {
	mode        Mode
	throttleBps int64
	severe      bool
	reason      string
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func evalConstraint(
	headroom int64,
	pauseMargin int64,
	resumeMargin int64,
	throttleBand int64,
	cur Mode,
	dlRate float64,
	ulRate float64,
	maxSpeed int64,
	safetyWindow time.Duration,
	label string,
) constraintResult {
	netFill := dlRate - ulRate
	if cur == ModePause {
		stayPaused := false
		if resumeMargin > 0 {
			stayPaused = headroom <= resumeMargin
		} else {
			stayPaused = headroom <= 0
		}
		if stayPaused {
			severe := headroom < pauseMargin/2 ||
				(netFill > 0 && safetyWindow > 0 && float64(headroom)/netFill < safetyWindow.Seconds()/2)
			return constraintResult{
				mode:   ModePause,
				severe: severe,
				reason: label + " below resume watermark",
			}
		}
	}

	if headroom < pauseMargin {
		severe := headroom < pauseMargin/2
		return constraintResult{
			mode:   ModePause,
			severe: severe,
			reason: label + " below pause margin",
		}
	}

	if netFill > 0 && safetyWindow > 0 && float64(headroom)/netFill < safetyWindow.Seconds() {
		severe := float64(headroom)/netFill < safetyWindow.Seconds()/2
		return constraintResult{
			mode:   ModePause,
			severe: severe,
			reason: label + " projected to fill within safety window",
		}
	}

	if throttleBand > 0 && headroom < pauseMargin+throttleBand {
		if ulRate > 0 && ulRate >= dlRate {
			return constraintResult{mode: ModeRun}
		}
		frac := clampFloat(float64(headroom-pauseMargin)/float64(throttleBand), 0.1, 1.0)
		ceilRate := maxSpeed
		if ceilRate <= 0 {
			ceilRate = int64(dlRate)
		}
		if ceilRate <= 0 {
			ceilRate = DefaultRefSpeedBps
		}
		floorRate := max(MinThrottleBps, int64(ulRate))
		var rate int64
		if floorRate >= ceilRate {
			rate = max(MinThrottleBps, int64(float64(ceilRate)*frac))
		} else {
			rate = floorRate + int64(float64(ceilRate-floorRate)*frac)
		}
		return constraintResult{
			mode:        ModeThrottle,
			throttleBps: rate,
			reason:      label + " in soft throttle band",
		}
	}

	return constraintResult{mode: ModeRun}
}

func combineConstraints(a, b constraintResult) constraintResult {
	out := constraintResult{severe: a.severe || b.severe}
	switch {
	case a.mode == ModePause && b.mode == ModePause:
		out.mode = ModePause
		out.reason = a.reason
	case a.mode == ModePause:
		out.mode = ModePause
		out.reason = a.reason
	case b.mode == ModePause:
		out.mode = ModePause
		out.reason = b.reason
	case a.mode == ModeThrottle && b.mode == ModeThrottle:
		out.mode = ModeThrottle
		out.throttleBps = min(a.throttleBps, b.throttleBps)
		if a.throttleBps <= b.throttleBps {
			out.reason = a.reason
		} else {
			out.reason = b.reason
		}
	case a.mode == ModeThrottle:
		out.mode = ModeThrottle
		out.throttleBps = a.throttleBps
		out.reason = a.reason
	case b.mode == ModeThrottle:
		out.mode = ModeThrottle
		out.throttleBps = b.throttleBps
		out.reason = b.reason
	default:
		out.mode = ModeRun
	}
	return out
}

func Decide(in DecideInput) Decision {
	p := in.Policy
	if p.FloorBytes > 0 && in.FreeBytes < p.FloorBytes {
		return Decision{
			Mode:     ModeRun,
			HardFail: true,
			Reason:   "free disk space below minimum limit",
		}
	}

	diskHeadroom := in.FreeBytes - p.FloorBytes
	if in.IncomingFileSize > 0 {
		maxDisk := diskHeadroom + max(int64(0), in.DrainableBacklog)
		if in.IncomingFileSize > maxDisk {
			return Decision{
				Mode:         in.CurrentMode,
				SkipIncoming: true,
				Reason:       "not enough disk for the next file",
			}
		}
		if p.CapBytes > 0 && in.IncomingFileSize > p.CapBytes {
			return Decision{
				Mode:         in.CurrentMode,
				SkipIncoming: true,
				Reason:       "file exceeds maximum download backlog cap",
			}
		}
	}

	res := evalConstraint(
		diskHeadroom,
		p.PauseMargin,
		p.ResumeMargin,
		p.ThrottleBand,
		in.CurrentMode,
		in.DownloadRateBps,
		in.UploadDrainBps,
		in.MaxSpeedBps,
		p.SafetyWindow,
		"disk headroom",
	)

	if p.CapBytes > 0 {
		capHeadroom := p.CapBytes - in.BacklogBytes
		capRes := evalConstraint(
			capHeadroom,
			p.CapPauseMargin,
			p.CapResumeMargin,
			p.CapThrottleBand,
			in.CurrentMode,
			in.DownloadRateBps,
			in.UploadDrainBps,
			in.MaxSpeedBps,
			p.SafetyWindow,
			"backlog cap headroom",
		)
		res = combineConstraints(res, capRes)
	}

	if res.mode == ModePause {
		canDrain := in.DrainableBacklog > 0 && in.UploaderActive
		if !canDrain {
			if diskHeadroom <= 0 || (p.CapBytes > 0 && in.BacklogBytes >= p.CapBytes) {
				return Decision{
					Mode:     ModeRun,
					HardFail: true,
					Reason:   "not enough disk for the next file",
				}
			}
			return Decision{
				Mode:   ModeRun,
				Reason: "cannot pause without active uploads to drain",
			}
		}
	}

	return Decision{
		Mode:        res.mode,
		ThrottleBps: res.throttleBps,
		Severe:      res.severe,
		Reason:      res.reason,
	}
}

func AssignJobModes(global Decision, in DecideInput, jobs []JobMetrics) map[string]JobDecision {
	out := make(map[string]JobDecision, len(jobs))
	if global.HardFail {
		for _, j := range jobs {
			if j.Downloading {
				out[j.ID] = JobDecision{Mode: ModeRun, HardFail: true, Reason: global.Reason}
			} else {
				out[j.ID] = JobDecision{Mode: ModeRun}
			}
		}
		return out
	}

	if global.Mode == ModeRun {
		for _, j := range jobs {
			out[j.ID] = JobDecision{Mode: ModeRun}
		}
		return out
	}

	var active []JobMetrics
	for _, j := range jobs {
		if !j.Downloading || j.WaitAll {
			out[j.ID] = JobDecision{Mode: ModeRun}
			continue
		}
		active = append(active, j)
	}

	if len(active) == 0 {
		return out
	}

	sort.SliceStable(active, func(i, j int) bool {
		if active[i].BacklogBytes != active[j].BacklogBytes {
			return active[i].BacklogBytes > active[j].BacklogBytes
		}
		return active[i].ID < active[j].ID
	})

	if global.Mode == ModeThrottle {
		perJob := max(MinThrottleBps, global.ThrottleBps/int64(len(active)))
		for _, j := range active {
			out[j.ID] = JobDecision{
				Mode:        ModeThrottle,
				ThrottleBps: perJob,
				Reason:      global.Reason,
			}
		}
		return out
	}

	if len(active) == 1 || global.Severe {
		for _, j := range active {
			out[j.ID] = JobDecision{
				Mode:   ModePause,
				Reason: global.Reason,
			}
		}
		return out
	}

	pauseCount := max(1, len(active)/2)
	paused := make(map[string]bool, pauseCount)
	for _, j := range active {
		if len(paused) >= pauseCount {
			break
		}
		if j.CurrentlyPaused && j.DrainableBacklog > 0 {
			paused[j.ID] = true
		}
	}
	for _, j := range active {
		if len(paused) >= pauseCount {
			break
		}
		if !paused[j.ID] {
			paused[j.ID] = true
		}
	}

	nonPausedRate := max(MinThrottleBps, int64(in.UploadDrainBps)/int64(len(active)))
	for _, j := range active {
		if paused[j.ID] {
			out[j.ID] = JobDecision{
				Mode:   ModePause,
				Reason: global.Reason,
			}
		} else {
			out[j.ID] = JobDecision{
				Mode:        ModeThrottle,
				ThrottleBps: nonPausedRate,
				Reason:      "throttled while larger job drains",
			}
		}
	}
	return out
}
