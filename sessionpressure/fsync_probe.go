package sessionpressure

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
)

// The fsync probe measures the wait that every SQLite store on the state
// volume sees when it commits. It rewrites 4 KiB at offset 0 of one private
// file and calls fsync(2), the call SQLite makes with its default
// synchronous settings. Go's File.Sync would issue F_FULLFSYNC on macOS,
// which measures the drive cache flush, not the wait the stores see.
//
// On 2026-11-30, while a fresh-file SQLite stress test ran, the slowest
// sync of a minute took 1 s or more in 70 of 101 minutes, up to 6.7 s, and
// stores with busy budgets under 5 s failed. A stall comes in bursts of 1 to
// 8 s, and the resident samples memory every 90 s when calm, so the probe
// runs on its own goroutine and wakes the resident when a sync crosses the
// stall limit.
const (
	FsyncProbeFileName = "fsync-probe.dat"
	fsyncProbeBytes    = 4096
	// One sync measured 3.9 to 5.4 KiB and about one device write, so one
	// sync every 2 s writes about 190 MB a day; 30 samples a minute is
	// enough for a p99 that moves within one resident wake.
	fsyncProbeInterval = 2 * time.Second
	// fsyncProbeWindow is the span the snapshot summarizes. A release needs
	// the whole window calm, so it is also the minimum calm time.
	fsyncProbeWindow = 60 * time.Second
	// fsyncProbeHourCap bounds the hourly sample buffer (1,800 at 2 s).
	fsyncProbeHourCap = 4096
)

// fsyncSample is one completed probe sync.
type fsyncSample struct {
	At       time.Time
	Duration time.Duration
}

// FsyncWindow summarizes the probe syncs of the last fsyncProbeWindow. A
// sync still in flight counts as one sample of its age so far, so a stall
// shows while it lasts, not only after it ends.
type FsyncWindow struct {
	Available bool
	Samples   int
	P50MS     float64
	P99MS     float64
	MaxMS     float64
	// SlowSamples counts samples at or over the stall limit.
	SlowSamples int
	InflightMS  float64
	// Span is how far back the oldest sample in the window reaches.
	Span time.Duration
}

// FsyncProbe owns the probe file and the recent samples. Run it on its own
// goroutine; Window and DrainHour are safe to call from the resident loop.
type FsyncProbe struct {
	Path     string
	Interval time.Duration
	// StallLimit is the slow-sample limit. A sync at or over it, or one in
	// flight for that long, wakes the resident.
	StallLimit time.Duration

	now  func() time.Time
	sync func(*os.File) error

	mu       sync.Mutex
	recent   []fsyncSample
	hour     []time.Duration
	hourFrom time.Time
	inflight time.Time
	failures int
	wake     chan struct{}
}

// NewFsyncProbe places the probe file in the session-pressure state
// directory, which is on the same volume as the agent stores.
func NewFsyncProbe(dir string, stallLimit time.Duration) *FsyncProbe {
	return &FsyncProbe{
		Path: filepath.Join(dir, FsyncProbeFileName), Interval: fsyncProbeInterval, StallLimit: stallLimit,
		now: time.Now, sync: fsyncFile, wake: make(chan struct{}, 1),
	}
}

func fsyncFile(file *os.File) error {
	return syscall.Fsync(int(file.Fd()))
}

// Wake is signalled when a sync reaches the stall limit. It never blocks the
// probe: one pending signal is enough to make the resident sample.
func (probe *FsyncProbe) Wake() <-chan struct{} {
	if probe == nil {
		return nil
	}
	return probe.wake
}

func (probe *FsyncProbe) signal() {
	select {
	case probe.wake <- struct{}{}:
	default:
	}
}

// Run probes until ctx ends. A failed open or sync is counted and retried on
// the next tick; a probe that cannot sync reports no window, so a derate can
// never rest on a broken probe.
func (probe *FsyncProbe) Run(ctx context.Context) error {
	if probe == nil {
		return nil
	}
	interval := probe.Interval
	if interval <= 0 {
		interval = fsyncProbeInterval
	}
	buf := make([]byte, fsyncProbeBytes)
	var file *os.File
	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if file == nil {
			opened, err := os.OpenFile(probe.Path, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				probe.fail()
				continue
			}
			file = opened
		}
		buf[0] = byte(n)
		if err := probe.once(file, buf); err != nil {
			probe.fail()
			_ = file.Close()
			file = nil
		}
	}
}

func (probe *FsyncProbe) once(file *os.File, buf []byte) error {
	started := probe.now()
	if _, err := file.WriteAt(buf, 0); err != nil {
		return err
	}
	probe.mu.Lock()
	probe.inflight = started
	probe.mu.Unlock()
	var alarm *time.Timer
	if probe.StallLimit > 0 {
		alarm = time.AfterFunc(probe.StallLimit, probe.signal)
	}
	err := probe.sync(file)
	if alarm != nil {
		alarm.Stop()
	}
	took := probe.now().Sub(started)
	probe.mu.Lock()
	probe.inflight = time.Time{}
	if err == nil {
		probe.record(fsyncSample{At: started, Duration: took})
	}
	probe.mu.Unlock()
	if err == nil && probe.StallLimit > 0 && took >= probe.StallLimit {
		probe.signal()
	}
	return err
}

func (probe *FsyncProbe) fail() {
	probe.mu.Lock()
	probe.failures++
	probe.mu.Unlock()
}

// record appends one sample under the lock and trims the recent list to the
// window. The hour buffer keeps every sample since the last drain.
func (probe *FsyncProbe) record(sample fsyncSample) {
	probe.recent = append(probe.recent, sample)
	cutoff := sample.At.Add(-fsyncProbeWindow)
	drop := 0
	for drop < len(probe.recent) && probe.recent[drop].At.Before(cutoff) {
		drop++
	}
	if drop > 0 {
		probe.recent = append(probe.recent[:0], probe.recent[drop:]...)
	}
	if probe.hourFrom.IsZero() {
		probe.hourFrom = sample.At
	}
	if len(probe.hour) < fsyncProbeHourCap {
		probe.hour = append(probe.hour, sample.Duration)
	}
}

// Window summarizes the samples of the last fsyncProbeWindow before now.
func (probe *FsyncProbe) Window(now time.Time) FsyncWindow {
	if probe == nil {
		return FsyncWindow{}
	}
	probe.mu.Lock()
	durations := make([]time.Duration, 0, len(probe.recent)+1)
	oldest := time.Time{}
	for _, sample := range probe.recent {
		if sample.At.Before(now.Add(-fsyncProbeWindow)) || sample.At.After(now) {
			continue
		}
		if oldest.IsZero() {
			oldest = sample.At
		}
		durations = append(durations, sample.Duration)
	}
	inflight := probe.inflight
	probe.mu.Unlock()
	window := FsyncWindow{}
	if !inflight.IsZero() && !inflight.After(now) {
		age := now.Sub(inflight)
		window.InflightMS = roundTenth(float64(age.Microseconds()) / 1000)
		// A sync shorter than the interval is routine; only one that has run
		// past the stall limit is evidence the window must carry now.
		if probe.StallLimit > 0 && age >= probe.StallLimit {
			durations = append(durations, age)
			if oldest.IsZero() {
				oldest = inflight
			}
		}
	}
	if len(durations) == 0 {
		return window
	}
	window.Available = true
	window.Samples = len(durations)
	window.Span = now.Sub(oldest)
	slices.Sort(durations)
	window.P50MS = durationMS(nearestRank(durations, 50))
	window.P99MS = durationMS(nearestRank(durations, 99))
	window.MaxMS = durationMS(durations[len(durations)-1])
	if probe.StallLimit > 0 {
		for _, d := range durations {
			if d >= probe.StallLimit {
				window.SlowSamples++
			}
		}
	}
	return window
}

// FsyncHour is the summary of every sample since the previous drain.
type FsyncHour struct {
	From        time.Time
	Samples     int
	Failures    int
	P50MS       float64
	P99MS       float64
	MaxMS       float64
	SlowSamples int
}

// DrainHour returns the samples since the last drain and starts a new
// period. ok is false when there was nothing to report.
func (probe *FsyncProbe) DrainHour() (FsyncHour, bool) {
	if probe == nil {
		return FsyncHour{}, false
	}
	probe.mu.Lock()
	durations, from, failures := probe.hour, probe.hourFrom, probe.failures
	probe.hour, probe.hourFrom, probe.failures = nil, time.Time{}, 0
	probe.mu.Unlock()
	if len(durations) == 0 && failures == 0 {
		return FsyncHour{}, false
	}
	hour := FsyncHour{From: from, Samples: len(durations), Failures: failures}
	if len(durations) == 0 {
		return hour, true
	}
	slices.Sort(durations)
	hour.P50MS = durationMS(nearestRank(durations, 50))
	hour.P99MS = durationMS(nearestRank(durations, 99))
	hour.MaxMS = durationMS(durations[len(durations)-1])
	if probe.StallLimit > 0 {
		for _, d := range durations {
			if d >= probe.StallLimit {
				hour.SlowSamples++
			}
		}
	}
	return hour, true
}

// nearestRank is the nearest-rank percentile of sorted values.
func nearestRank(sorted []time.Duration, percent int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(float64(percent) / 100 * float64(len(sorted))))
	return sorted[min(max(rank, 1), len(sorted))-1]
}

func durationMS(d time.Duration) float64 {
	return roundTenth(float64(d.Microseconds()) / 1000)
}
