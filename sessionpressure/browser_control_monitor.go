package sessionpressure

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Waiting work needs fresh recovery evidence even when memory pressure is
// normal. The normal two-minute sampler cadence otherwise keeps CPU held.
func recoverySampleDelay(ctx context.Context, dir string, policy Policy, normal time.Duration) time.Duration {
	if normal <= 5*time.Second {
		return normal
	}
	control, err := browserControlSamplingSnapshot(ctx, dir)
	// A manual pause cannot recover from CPU samples. Keep the normal cadence
	// until work actually waits; otherwise an idle paused host samples forever
	// at five seconds despite its two-minute normal policy.
	if err == nil && control.Mode == "auto" {
		if control.Blocked {
			return 5 * time.Second
		}
		if normal > 15*time.Second {
			normal = 15 * time.Second
		}
	}
	// This only selects a sampling deadline. It must not reconcile ownership,
	// contend with admission mutations, or write the ledger on every wakeup.
	// A stale hold can only request an extra sample; admission still validates
	// the live state at its own authority boundary.
	status, err := NewWorkCoordinator(dir, policy.WorkLimits).StatusSnapshot(ctx)
	if err == nil && (status.AdmissionHoldCount > 0 || (status.AdmissionLatch != nil && status.AdmissionLatch.Latched)) {
		return 5 * time.Second
	}
	return normal
}

// Scheduling is diagnostic. Do not advance recovery, decode the full host
// snapshot, or contend with operator mutations on each five-second wakeup.
// EnforceBrowserControl and actual admission still reconcile authoritative
// evidence. An atomic stale control record can only request an extra sample.
func browserControlSamplingSnapshot(ctx context.Context, dir string) (BrowserControl, error) {
	if err := ctx.Err(); err != nil {
		return BrowserControl{}, err
	}
	f, err := os.Open(filepath.Join(dir, "browser-control.json"))
	if errors.Is(err, os.ErrNotExist) {
		return BrowserControl{}, nil
	}
	if err != nil {
		return BrowserControl{}, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, 16<<10+1))
	if err != nil {
		return BrowserControl{}, err
	}
	if len(body) > 16<<10 {
		return BrowserControl{}, errors.New("oversized browser sampling control")
	}
	var control BrowserControl
	if err := json.Unmarshal(body, &control); err != nil {
		return BrowserControl{}, err
	}
	if control.Mode != "auto" && control.Mode != "paused" {
		return BrowserControl{}, errors.New("invalid browser sampling mode")
	}
	return control, nil
}

// Recheck demand without taking a full host sample. An operator can enable
// automatic recovery, or work can start waiting, during a normal two-minute
// sleep. Both must receive fresh evidence without waiting for that sleep to end.
// wake ends the wait at once: the fsync probe signals it when a sync crosses
// the stall limit, so a stall is judged within seconds, not at the next calm
// sample 90 s later. A nil wake never fires.
func waitForResidentSample(ctx context.Context, dir string, policy Policy, delay time.Duration, wake <-chan struct{}) bool {
	deadline := time.Now().Add(delay)
	timer := time.NewTimer(min(delay, 5*time.Second))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-wake:
			return true
		case <-timer.C:
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return true
			}
			probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			demand := recoverySampleDelay(probeCtx, dir, policy, delay)
			cancel()
			if demand < delay {
				return true
			}
			timer.Reset(min(time.Until(deadline), 5*time.Second))
		}
	}
}
