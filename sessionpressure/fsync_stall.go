package sessionpressure

import (
	"time"
)

const (
	// defaultFsyncStallMS is a quarter of the smallest store busy budget
	// (2 s): derating at 500 ms leaves room before a stall fails a store.
	defaultFsyncStallMS = 500
	// defaultFsyncReleaseMS is half the stall limit, so a host that sits
	// near the limit cannot flap the latch.
	defaultFsyncReleaseMS = 250
	// fsyncStallEnterSlowSamples slow syncs inside one window enter the
	// latch. One slow sync is a blip; two inside a minute is a stall.
	fsyncStallEnterSlowSamples = 2
	// fsyncStallReleaseSpan is how much of the window must be calm to
	// release: the whole window less two probe intervals of jitter.
	fsyncStallReleaseSpan = fsyncProbeWindow - 2*fsyncProbeInterval
	// fsyncStallResumeMaxAge bounds how stale a predecessor's verdict may be
	// when a resident restarts mid-stall.
	fsyncStallResumeMaxAge = 3 * time.Minute
	// fsyncStallLatchedSampleInterval is the longest resident sample interval
	// while latched, so admission reads a fresh verdict and the release is
	// seen soon after the window turns calm.
	fsyncStallLatchedSampleInterval = 15 * time.Second
)

// FsyncStallTransitionEvent is the resident telemetry event for latch entry
// and release. Two per episode keep stall length and its worst sync in
// history at negligible bytes.
const FsyncStallTransitionEvent = "fsync_stall_transition"

const (
	FsyncStallEntered  = "entered"
	FsyncStallReleased = "released"
)

type FsyncStallTransition struct {
	State string `json:"state"`
	// Resumed marks an entry that continues an episode across a resident
	// restart; Since is the original latch entry.
	Resumed        bool      `json:"resumed,omitempty"`
	Since          time.Time `json:"since,omitzero"`
	EpisodeSeconds float64   `json:"episode_seconds,omitempty"`
	P99MS          float64   `json:"fsync_p99_ms"`
	MaxMS          float64   `json:"fsync_max_ms"`
	SlowSamples    int       `json:"fsync_slow_samples"`
	Samples        int       `json:"fsync_samples"`
	// WorstMS is the slowest sync the resident saw during the episode.
	WorstMS           float64 `json:"worst_ms,omitempty"`
	CoordinatedLeases int     `json:"coordinated_leases"`
}

// fsyncStallLatch is resident-only state. Entry needs two slow syncs in one
// window; release needs a whole window under the release limit.
type fsyncStallLatch struct {
	latched bool
	since   time.Time
	worstMS float64
	resumed bool
}

// applyFsyncWindow copies the probe window into the snapshot.
func applyFsyncWindow(snapshot *Snapshot, window FsyncWindow) {
	if snapshot == nil {
		return
	}
	snapshot.FsyncProbeAvailable = window.Available
	snapshot.FsyncSamples = window.Samples
	snapshot.FsyncP50MS = window.P50MS
	snapshot.FsyncP99MS = window.P99MS
	snapshot.FsyncMaxMS = window.MaxMS
	snapshot.FsyncSlowSamples = window.SlowSamples
	snapshot.FsyncWindowSeconds = roundTenth(window.Span.Seconds())
}

// resume carries a latched episode across a resident restart from the last
// published snapshot, so a restart mid-stall does not lift the derate until
// two new slow syncs arrive.
func (latch *fsyncStallLatch) resume(latest Snapshot, now time.Time) {
	if latch == nil || !latest.FsyncStallLatched {
		return
	}
	if age := now.Sub(latest.Timestamp); age < -5*time.Second || age > fsyncStallResumeMaxAge {
		return
	}
	*latch = fsyncStallLatch{latched: true, since: latest.FsyncStallSince, worstMS: latest.FsyncMaxMS, resumed: true}
	if latch.since.IsZero() {
		latch.since = latest.Timestamp
	}
}

// advance runs the latch on a snapshot that already carries the probe
// window. It returns a transition on entry, on release, and on the first
// sample after a resumed entry.
func (latch *fsyncStallLatch) advance(snapshot *Snapshot, thresholds Thresholds) (FsyncStallTransition, bool) {
	if latch == nil || snapshot == nil {
		return FsyncStallTransition{}, false
	}
	now := snapshot.Timestamp
	stall, release := thresholds.FsyncStallMS, thresholds.FsyncReleaseMS
	wasLatched := latch.latched
	switch {
	case !snapshot.FsyncProbeAvailable || stall <= 0 || release <= 0:
		// A derate must never outlive its evidence: a probe that cannot sync
		// fails open. The episode still ends in history.
		latch.latched = false
	case !latch.latched && snapshot.FsyncSlowSamples >= fsyncStallEnterSlowSamples && snapshot.FsyncMaxMS >= stall:
		latch.latched = true
	case latch.latched && snapshot.FsyncMaxMS < release && snapshot.FsyncWindowSeconds >= fsyncStallReleaseSpan.Seconds():
		latch.latched = false
	}
	if latch.latched {
		latch.worstMS = max(latch.worstMS, snapshot.FsyncMaxMS)
	}
	switch {
	case !wasLatched && latch.latched:
		latch.since, latch.worstMS, latch.resumed = now, snapshot.FsyncMaxMS, false
		snapshot.FsyncStallLatched, snapshot.FsyncStallSince = true, now
		return latch.transition(FsyncStallEntered, snapshot), true
	case wasLatched && !latch.latched:
		transition := latch.transition(FsyncStallReleased, snapshot)
		transition.EpisodeSeconds = max(0, now.Sub(latch.since).Seconds())
		transition.WorstMS = latch.worstMS
		*latch = fsyncStallLatch{}
		snapshot.FsyncStallLatched, snapshot.FsyncStallSince = false, time.Time{}
		return transition, true
	case latch.latched:
		snapshot.FsyncStallLatched, snapshot.FsyncStallSince = true, latch.since
		if latch.resumed {
			latch.resumed = false
			transition := latch.transition(FsyncStallEntered, snapshot)
			transition.Resumed = true
			return transition, true
		}
	default:
		snapshot.FsyncStallLatched, snapshot.FsyncStallSince = false, time.Time{}
	}
	return FsyncStallTransition{}, false
}

func (latch *fsyncStallLatch) transition(state string, snapshot *Snapshot) FsyncStallTransition {
	transition := FsyncStallTransition{
		State: state, Since: latch.since,
		P99MS: snapshot.FsyncP99MS, MaxMS: snapshot.FsyncMaxMS,
		SlowSamples: snapshot.FsyncSlowSamples, Samples: snapshot.FsyncSamples,
	}
	if snapshot.CoordinatedWork.Available {
		transition.CoordinatedLeases = snapshot.CoordinatedWork.LeaseCount
	}
	return transition
}
