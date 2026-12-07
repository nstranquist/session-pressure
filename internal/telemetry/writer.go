// Package telemetry owns the standalone product's privacy-safe command and resident event stream.
// Factory-wrapped invocations are recorded by the factory, never a second time here.
package telemetry

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nstranquist/session-pressure/internal/filelock"
	"github.com/nstranquist/session-pressure/internal/jsonl"
	"github.com/nstranquist/session-pressure/internal/spdb"
	"golang.org/x/sys/unix"
)

const CLIInvocationSourceID = "cli-invocations"
const ProductSourceID = "session-pressure"
const ProductEventSpoolFilename = "events.sqlite"

var (
	productSpoolMu     sync.Mutex
	productSpoolCached struct {
		path string
		dev  uint64
		ino  uint64
		db   *sql.DB
	}
)

type Event struct {
	SchemaVersion int               `json:"schema_version"`
	Event         string            `json:"event"`
	TS            string            `json:"ts"`
	Source        string            `json:"source"`
	Surface       string            `json:"surface,omitempty"`
	Command       string            `json:"command,omitempty"`
	DurationUS    int64             `json:"duration_us,omitempty"`
	OK            *bool             `json:"ok,omitempty"`
	Privacy       string            `json:"privacy"`
	Attrs         map[string]any    `json:"attrs"`
	Correlation   map[string]string `json:"correlation,omitempty"`
}
type PrivacyViolation struct {
	Path string
	Kind string
}
type CLIWriterHealthReport struct {
	ObservedAt     time.Time        `json:"observed_at"`
	Known          bool             `json:"known"`
	UnknownReason  string           `json:"unknown_reason,omitempty"`
	Source         string           `json:"source"`
	CoverageSince  time.Time        `json:"coverage_since"`
	Attempted      int64            `json:"attempted"`
	Written        int64            `json:"written"`
	Failed         int64            `json:"failed"`
	Gaps           int64            `json:"gaps"`
	FailureClasses map[string]int64 `json:"failure_classes"`
	LatencyScope   string           `json:"latency_scope"`
	LatencySamples int64            `json:"latency_samples"`
	LatencyP95US   int64            `json:"latency_p95_us"`
	LatencyMaxUS   int64            `json:"latency_max_us"`
}
type bucket struct {
	Hour      time.Time `json:"hour"`
	Attempted int64     `json:"attempted"`
	Written   int64     `json:"written"`
	Failed    int64     `json:"failed"`
	LatencyUS []int64   `json:"latency_us"`
}
type writerState struct {
	SchemaVersion    int       `json:"schema_version"`
	StartedAt        time.Time `json:"started_at"`
	Buckets          []bucket  `json:"buckets"`
	MaintenanceError bool      `json:"maintenance_error,omitempty"`
	JournalDev       uint64    `json:"journal_dev,omitempty"`
	JournalIno       uint64    `json:"journal_ino,omitempty"`
	JournalOffset    int64     `json:"journal_offset,omitempty"`
}

const (
	journalCompactBytes int64 = 8 << 10
	journalLockTimeout        = 500 * time.Millisecond
)

func DefaultSourceTelemetryPathAt(source string, at time.Time) string {
	if at.IsZero() {
		at = time.Now()
	}
	home, _ := os.UserHomeDir()
	root := filepath.Join(home, ".nicos-dev", "telemetry", "sources")
	if override := os.Getenv("SESSION_PRESSURE_TELEMETRY_DIR"); override != "" {
		root = override
	}
	return filepath.Join(root, source, "events-"+at.UTC().Format("2006-01-02")+".jsonl")
}

var safeLabel = regexp.MustCompile(`^[a-zA-Z0-9_.:-]+(?: [a-zA-Z0-9_.:-]+)*$`)
var unsafeValue = regexp.MustCompile(`(?i)(/Users/|/home/|/private/|/var/folders/|https?://|bearer |sk-[a-z0-9]|password|api[_-]?key|auth[_-]?token|session[_-]?token|raw prompt|transcript|clipboard|stdout|stderr)`)

func safeFactoryMode(value string) bool {
	switch value {
	case "/perfect-world", "/perfect-world-challenge", "/perfect-world-compete",
		"/perfect-world-dryrun", "/perfect-world-gaps", "/perfect-world-ideas",
		"/perfect-world-implement", "/perfect-world-introspect", "/perfect-world-offboard",
		"/perfect-world-research", "/perfect-world-review", "/perfect-world-specs", "/pw-quick":
		return true
	}
	return false
}

func ValidateEventPrivacy(e Event) []PrivacyViolation {
	var out []PrivacyViolation
	for path, v := range map[string]string{"event": e.Event, "source": e.Source, "command": e.Command, "surface": e.Surface} {
		if len(v) > 160 || (v != "" && !safeLabel.MatchString(v)) {
			out = append(out, PrivacyViolation{path, "unsafe_machine_label"})
		}
	}
	var check func(string, any, int)
	check = func(path string, v any, depth int) {
		if depth > 8 {
			out = append(out, PrivacyViolation{path, "excessive_depth"})
			return
		}
		switch value := v.(type) {
		case string:
			// The factory emits these closed command modes, not filesystem paths.
			if path == "attrs.pw_mode" && safeFactoryMode(value) {
				return
			}
			if len(value) > 300 || strings.ContainsAny(value, "\n\r\\") || unsafeValue.MatchString(value) || strings.HasPrefix(value, "/") || strings.HasPrefix(value, "~/") {
				out = append(out, PrivacyViolation{path, "unsafe_payload"})
			}
		case map[string]any:
			if len(value) > 64 {
				out = append(out, PrivacyViolation{path, "oversized_map"})
				return
			}
			for k, v := range value {
				if len(k) > 80 || !safeLabel.MatchString(k) {
					out = append(out, PrivacyViolation{path, "unsafe_key"})
				}
				check(path+"."+k, v, depth+1)
			}
		case []any:
			if len(value) > 64 {
				out = append(out, PrivacyViolation{path, "oversized_array"})
				return
			}
			for _, v := range value {
				check(path, v, depth+1)
			}
		case nil, bool, int, int64, float64:
		default:
			out = append(out, PrivacyViolation{path, "unsupported_value"})
		}
	}
	check("attrs", e.Attrs, 0)
	for k, v := range e.Correlation {
		check("correlation."+k, v, 0)
	}
	return out
}
func Disabled() bool {
	switch strings.ToLower(os.Getenv("NDEV_TELEMETRY")) {
	case "0", "false", "off", "no":
		return true
	}
	return false
}

// Spread concurrent calls across the bounded shard set, including calls from
// one process, to prevent lock contention on one shard.
var writerSequence atomic.Uint64

func RecordCommand(action string, started time.Time, exit int) error {
	return RecordCommandResult(action, started, exit, false)
}

// RecordCommandResult records a completed command. gateNotSatisfied must come
// from a completed detector report, never from its exit code alone. A failure
// to read or emit that report remains a command failure.
func RecordCommandResult(action string, started time.Time, exit int, gateNotSatisfied bool) error {
	if productTelemetryOff() || os.Getenv("NDEV_PRESSURE_WRAPPER") == "1" {
		return nil
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	outcome := "failure"
	switch {
	case exit == 0:
		outcome = "success"
	case exit == 2:
		outcome = "usage_error"
	case exit >= 11 && exit <= 15:
		outcome = "policy_denied"
	}
	ok := exit == 0
	class, reason := commandOutcome(exit, gateNotSatisfied)
	e := Event{SchemaVersion: 1, Event: "session.pressure.command", TS: started.UTC().Format(time.RFC3339Nano), Source: ProductSourceID, Surface: "session-pressure", Command: "session pressure", DurationUS: time.Since(started).Microseconds(), OK: &ok, Privacy: "local", Attrs: map[string]any{"action": action, "exit_code": exit, "outcome": outcome, "outcome_class": class, "reason_code": reason, "operation_id": "session.pressure", "invocation_id": hex.EncodeToString(id[:]), "duration_scope": commandDurationScope(action)}}
	if len(ValidateEventPrivacy(e)) > 0 {
		return fmt.Errorf("command event failed privacy validation")
	}
	return appendProductEvent(e)
}

// productTelemetryOff is true when NDEV_TELEMETRY turns telemetry off, and in
// a test binary that has not pointed SESSION_PRESSURE_TELEMETRY_DIR at a
// private directory, so tests never write the live source.
func productTelemetryOff() bool {
	return Disabled() || (strings.HasSuffix(os.Args[0], ".test") && os.Getenv("SESSION_PRESSURE_TELEMETRY_DIR") == "")
}

// Resident product events. Each carries numbers and closed-vocabulary labels
// only; ValidateEventPrivacy still checks every value before the append.
const (
	// FsyncStallEvent is one fsync stall latch transition (entered, released).
	FsyncStallEvent = "session.pressure.fsync_stall"
	// FsyncLatencyEvent is the hourly summary of the resident's fsync probe.
	FsyncLatencyEvent = "session.pressure.fsync_latency"
)

var residentEvents = map[string]bool{FsyncStallEvent: true, FsyncLatencyEvent: true}

// RecordResidentEvent appends one resident product event. at is when the
// observation was made; attrs must hold numbers, booleans and
// closed-vocabulary labels only.
func RecordResidentEvent(event string, at time.Time, attrs map[string]any) error {
	if productTelemetryOff() {
		return nil
	}
	if !residentEvents[event] {
		return fmt.Errorf("unknown resident event %q", event)
	}
	ok := true
	e := Event{SchemaVersion: 1, Event: event, TS: at.UTC().Format(time.RFC3339Nano), Source: ProductSourceID, Surface: "session-pressure-helper", OK: &ok, Privacy: "local", Attrs: attrs}
	if len(ValidateEventPrivacy(e)) > 0 {
		return fmt.Errorf("resident event failed privacy validation")
	}
	return appendProductEvent(e)
}

// TestTmpdirEvent is one test lease's TMPDIR placement, or one reclaim of
// the test volume, recorded by the work run.
const TestTmpdirEvent = "session.pressure.test_tmpdir"

// ArtifactRepairEvent is one restore of the installed guard helper's modes
// before a work run trusted it.
const ArtifactRepairEvent = "session.pressure.artifact_repair"

var workRunEvents = map[string]bool{TestTmpdirEvent: true, ArtifactRepairEvent: true}

// RecordWorkRunEvent appends one product event from a work run. Unlike the
// command event it is not a duplicate of what the ndev wrapper records, so
// the wrapper marker does not skip it. attrs must hold numbers, booleans and
// closed-vocabulary labels only.
func RecordWorkRunEvent(event string, at time.Time, attrs map[string]any) error {
	if productTelemetryOff() {
		return nil
	}
	if !workRunEvents[event] {
		return fmt.Errorf("unknown work run event %q", event)
	}
	ok := true
	e := Event{SchemaVersion: 1, Event: event, TS: at.UTC().Format(time.RFC3339Nano), Source: ProductSourceID, Surface: "session-pressure", OK: &ok, Privacy: "local", Attrs: attrs}
	if len(ValidateEventPrivacy(e)) > 0 {
		return fmt.Errorf("work run event failed privacy validation")
	}
	return appendProductEvent(e)
}

// ReleaseRepairEvent is one check or repair of the active CLI release
// against its release.json, recorded by session-pressure-release repair.
const ReleaseRepairEvent = "session.pressure.release_repair"

var releaseEvents = map[string]bool{ReleaseRepairEvent: true}

// RecordReleaseEvent appends one product event from the release tool.
// started is when the command began; ok is false for a refusal, a failure or
// a check that found files that differ. attrs must hold numbers, booleans
// and closed-vocabulary labels only.
func RecordReleaseEvent(event string, started time.Time, ok bool, attrs map[string]any) error {
	if productTelemetryOff() {
		return nil
	}
	if !releaseEvents[event] {
		return fmt.Errorf("unknown release event %q", event)
	}
	e := Event{SchemaVersion: 1, Event: event, TS: started.UTC().Format(time.RFC3339Nano), Source: ProductSourceID, Surface: "session-pressure-release", DurationUS: time.Since(started).Microseconds(), OK: &ok, Privacy: "local", Attrs: attrs}
	if len(ValidateEventPrivacy(e)) > 0 {
		return fmt.Errorf("release event failed privacy validation")
	}
	return appendProductEvent(e)
}

// appendProductEvent appends one validated event to a PID shard of the
// product source, with the shard's attempt journal around the write.
func appendProductEvent(e Event) error {
	now := time.Now().UTC()
	dir := filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, now))
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err = os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("telemetry directory must be private")
	}
	shard := fmt.Sprintf("-s%02d", (uint64(os.Getpid())+writerSequence.Add(1)-1)%64)
	health := filepath.Join(dir, ".writer-health"+shard+".json")
	logPath := filepath.Join(dir, ".writer-health"+shard+".log")
	begin := time.Now()
	journal, jfi, logCreated, err := openShardJournalShared(logPath, true, journalLockTimeout)
	if err != nil {
		// No attempt authority was acquired. Persist a bounded fault marker so
		// readers report unknown coverage rather than a false zero-loss result.
		faultErr := writeAuthorityFault(health, now)
		return errors.Join(err, faultErr)
	}
	nowUnix := now.Unix()
	var attemptBuf [32]byte
	attemptLine := append(strconv.AppendInt(append(attemptBuf[:0], 'a', ' '), nowUnix, 10), '\n')
	if _, err = journal.Write(attemptLine); err != nil {
		_ = journal.Close()
		return err
	}
	raw, _ := json.Marshal(e)
	err = appendProductEventSpool(filepath.Join(dir, ProductEventSpoolFilename), string(raw))
	latUS := time.Since(begin).Microseconds()
	if latUS < 0 {
		latUS = 0
	}
	kind := byte('w')
	if err != nil {
		kind = 'f'
	}
	var finishBuf [48]byte
	finishLine := append(finishBuf[:0], kind, ' ')
	finishLine = strconv.AppendInt(finishLine, nowUnix, 10)
	finishLine = append(finishLine, ' ')
	finishLine = strconv.AppendInt(finishLine, latUS, 10)
	finishLine = append(finishLine, '\n')
	_, finishErr := journal.Write(finishLine)
	closeJournalErr := journal.Close()
	if finishErr == nil {
		finishErr = closeJournalErr
	}
	if err != nil {
		return err
	}
	if finishErr != nil {
		return finishErr
	}
	logSize := jfi.Size() + int64(len(attemptLine)+len(finishLine))
	shouldCompact := logSize >= journalCompactBytes
	if !shouldCompact && logCreated {
		if _, statErr := os.Lstat(health); statErr == nil {
			shouldCompact = true
		}
	}
	if !shouldCompact && jfi.Size() > 0 && !jfi.ModTime().UTC().Truncate(time.Hour).Equal(now.Truncate(time.Hour)) {
		shouldCompact = true
	}
	if shouldCompact {
		return compactShard(dir, health, logPath, now)
	}
	return nil
}

func resetProductSpoolCacheLocked() {
	if productSpoolCached.db != nil {
		_ = productSpoolCached.db.Close()
		productSpoolCached.db = nil
	}
	productSpoolCached.path = ""
	productSpoolCached.dev = 0
	productSpoolCached.ino = 0
}

func openProductEventSpoolLocked(dbPath string) (*sql.DB, error) {
	var stat unix.Stat_t
	if st, err := os.Lstat(dbPath); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
			resetProductSpoolCacheLocked()
			return nil, fmt.Errorf("telemetry stream must be a private regular file")
		}
		if err := unix.Lstat(dbPath, &stat); err != nil {
			resetProductSpoolCacheLocked()
			return nil, err
		}
	} else if errors.Is(err, os.ErrNotExist) {
		resetProductSpoolCacheLocked()
		f, createErr := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
		if createErr != nil {
			return nil, createErr
		}
		fstatErr := unix.Fstat(int(f.Fd()), &stat)
		_ = f.Close()
		if fstatErr != nil {
			return nil, fstatErr
		}
	} else {
		resetProductSpoolCacheLocked()
		return nil, err
	}

	dev, ino := uint64(stat.Dev), uint64(stat.Ino)
	if productSpoolCached.db != nil && productSpoolCached.path == dbPath && productSpoolCached.dev == dev && productSpoolCached.ino == ino {
		return productSpoolCached.db, nil
	}
	resetProductSpoolCacheLocked()
	// The spool file is private by now; tighten -wal and -shm files that an
	// older writer left wider.
	if err := spdb.PrivateFiles(dbPath); err != nil {
		return nil, err
	}

	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", "synchronous(NORMAL)")
	dsn := (&url.URL{Scheme: "file", Path: dbPath, RawQuery: query.Encode()}).String()
	db, err := spdb.Open(dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS telemetry_spool_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			raw_json TEXT NOT NULL
		);
	`); err != nil {
		_ = db.Close()
		return nil, err
	}
	productSpoolCached.path = dbPath
	productSpoolCached.dev = dev
	productSpoolCached.ino = ino
	productSpoolCached.db = db
	return db, nil
}

func appendProductEventSpool(dbPath, rawJSON string) error {
	productSpoolMu.Lock()
	defer productSpoolMu.Unlock()

	var err error
	for attempt := 0; attempt < 8; attempt++ {
		var db *sql.DB
		db, err = openProductEventSpoolLocked(dbPath)
		if err == nil {
			_, err = db.Exec(`INSERT INTO telemetry_spool_events (raw_json) VALUES (?)`, rawJSON)
		}
		if err == nil {
			return nil
		}
		msg := err.Error()
		if !strings.Contains(msg, "SQLITE_BUSY") && !strings.Contains(msg, "database is locked") {
			resetProductSpoolCacheLocked()
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 15 * time.Millisecond)
	}
	return err
}

// ReadProductEventsRaw reads all raw JSON events from `<dir>/events.sqlite`
// (or a direct `.sqlite` spool path) in insertion order.
func ReadProductEventsRaw(pathOrDir string) ([][]byte, error) {
	dbPath := pathOrDir
	if !strings.HasSuffix(strings.ToLower(dbPath), ".sqlite") {
		dbPath = filepath.Join(pathOrDir, ProductEventSpoolFilename)
	}
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	query := url.Values{}
	query.Set("mode", "ro")
	query.Add("_pragma", "busy_timeout(5000)")
	dsn := (&url.URL{Scheme: "file", Path: dbPath, RawQuery: query.Encode()}).String()
	db, err := spdb.Open(dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT raw_json FROM telemetry_spool_events ORDER BY id ASC`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out [][]byte
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		out = append(out, []byte(raw))
	}
	return out, rows.Err()
}

func tryFlock(f *os.File, how int) error {
	for {
		err := unix.Flock(int(f.Fd()), how)
		if err != unix.EINTR {
			return err
		}
	}
}

func fileIdentity(f *os.File) (uint64, uint64, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return 0, 0, err
	}
	return uint64(st.Dev), uint64(st.Ino), nil
}

// openShardJournalShared acquires a shared flock on the live shard journal
// inode. Concurrent writers share LOCK_SH and rely on atomic O_APPEND writes
// (<64 bytes), eliminating directory-mutating lockfiles and double renames from
// the hot path while preserving process-crash Attempted gap accounting.
func openShardJournalShared(logPath string, create bool, timeout time.Duration) (*os.File, os.FileInfo, bool, error) {
	deadline := time.Now().Add(timeout)
	retry := time.Millisecond
	for {
		var (
			f       *os.File
			err     error
			created bool
		)
		if create {
			f, err = os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND|unix.O_NOFOLLOW, 0600)
			if errors.Is(err, os.ErrNotExist) {
				f, err = os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND|unix.O_NOFOLLOW, 0600)
				created = err == nil
			}
		} else {
			f, err = os.OpenFile(logPath, os.O_RDONLY|unix.O_NOFOLLOW, 0)
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil, false, nil
			}
		}
		if err != nil {
			return nil, nil, false, err
		}
		fi, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return nil, nil, false, statErr
		}
		if !fi.Mode().IsRegular() || fi.Mode().Perm()&0077 != 0 {
			_ = f.Close()
			return nil, nil, false, fmt.Errorf("writer journal is not a private regular file")
		}
		if err := tryFlock(f, unix.LOCK_SH|unix.LOCK_NB); err != nil {
			_ = f.Close()
			if err != unix.EWOULDBLOCK && err != unix.EAGAIN {
				return nil, nil, false, err
			}
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return nil, nil, false, fmt.Errorf("writer authority lock timed out after %s", timeout)
			}
			time.Sleep(min(retry, remaining))
			retry = min(retry*2, 20*time.Millisecond)
			continue
		}
		lfi, lstatErr := os.Lstat(logPath)
		if lstatErr != nil || !os.SameFile(fi, lfi) {
			_ = f.Close()
			if time.Now().After(deadline) {
				return nil, nil, false, fmt.Errorf("writer authority rotation timed out after %s", timeout)
			}
			continue
		}
		return f, fi, created, nil
	}
}

func pruneBuckets(state *writerState, now time.Time) {
	hour := now.UTC().Truncate(time.Hour)
	dayCutoff := hour.Add(-35 * 24 * time.Hour)
	latencyCutoff := hour.Add(-48 * time.Hour)
	retained := state.Buckets[:0]
	for _, b := range state.Buckets {
		if !b.Hour.Before(dayCutoff) {
			// Retain Attempted/Written/Failed counts across the full 35-day window,
			// but drop per-call latency samples older than 48h so shard JSON files
			// stay compact on every marshal/unmarshal cycle.
			if b.Hour.Before(latencyCutoff) {
				b.LatencyUS = nil
			}
			retained = append(retained, b)
		}
	}
	state.Buckets = retained
}

func foldJournal(r io.Reader, state *writerState) (int, error) {
	indexByHour := make(map[time.Time]int, len(state.Buckets)+2)
	for i, b := range state.Buckets {
		indexByHour[b.Hour] = i
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), 64<<10)
	records := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		fields := bytes.Fields(line)
		if len(fields) < 2 || len(fields[0]) != 1 {
			return records, fmt.Errorf("invalid writer journal record")
		}
		sec, err := strconv.ParseInt(string(fields[1]), 10, 64)
		if err != nil || sec <= 0 {
			return records, fmt.Errorf("invalid writer journal timestamp")
		}
		ts := time.Unix(sec, 0).UTC()
		hour := ts.Truncate(time.Hour)
		if state.SchemaVersion == 0 {
			state.SchemaVersion = 1
		}
		if state.StartedAt.IsZero() {
			state.StartedAt = ts
		}
		idx, ok := indexByHour[hour]
		if !ok {
			idx = len(state.Buckets)
			state.Buckets = append(state.Buckets, bucket{Hour: hour})
			indexByHour[hour] = idx
		}
		b := &state.Buckets[idx]
		switch fields[0][0] {
		case 'a':
			if len(fields) != 2 {
				return records, fmt.Errorf("invalid writer journal attempt record")
			}
			b.Attempted++
		case 'w', 'f':
			if len(fields) != 3 {
				return records, fmt.Errorf("invalid writer journal result record")
			}
			lat, err := strconv.ParseInt(string(fields[2]), 10, 64)
			if err != nil || lat < 0 {
				return records, fmt.Errorf("invalid writer journal latency")
			}
			if fields[0][0] == 'w' {
				b.Written++
			} else {
				b.Failed++
			}
			b.LatencyUS = append(b.LatencyUS, lat)
			if len(b.LatencyUS) > 256 {
				b.LatencyUS = b.LatencyUS[len(b.LatencyUS)-256:]
			}
		default:
			return records, fmt.Errorf("unknown writer journal record")
		}
		records++
	}
	if err := scanner.Err(); err != nil {
		return records, err
	}
	return records, nil
}

// compactShard folds a shard's append-only journal into its JSON snapshot and
// rotates the journal to a fresh inode. It uses a non-blocking LOCK_EX so
// compaction never stalls hot-path writers. Recording (JournalDev, JournalIno,
// JournalOffset) in the snapshot makes a crash between snapshot rename and
// journal rotation idempotent (zero double-counting).
func compactShard(dir, health, logPath string, now time.Time) error {
	f, err := os.OpenFile(logPath, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("writer journal is not a private regular file")
	}
	if err := tryFlock(f, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if err == unix.EWOULDBLOCK || err == unix.EAGAIN {
			return nil
		}
		return err
	}
	lfi, err := os.Lstat(logPath)
	if err != nil || !os.SameFile(fi, lfi) {
		return nil
	}
	// Coordinate with any n-1 binary still holding a filelock on the JSON
	// snapshot during rolling upgrade; skip cleanly if busy.
	release, err := filelock.AcquireContext(context.Background(), health, 50*time.Millisecond)
	if err != nil {
		if errors.Is(err, filelock.ErrTimeout) {
			return nil
		}
		return err
	}
	defer release()

	state := writerState{SchemaVersion: 1, StartedAt: now}
	hasHealth := false
	if raw, err := readBounded(health, 4<<20); err == nil {
		if err = json.Unmarshal(raw, &state); err != nil || !validWriterState(state) {
			return fmt.Errorf("invalid writer authority")
		}
		hasHealth = true
	} else if !os.IsNotExist(err) {
		return err
	}

	dev, ino, err := fileIdentity(f)
	if err != nil {
		return err
	}
	var startOffset int64
	if state.JournalDev == dev && state.JournalIno == ino {
		startOffset = state.JournalOffset
		if fi.Size() < startOffset {
			return fmt.Errorf("writer journal truncated below compacted offset")
		}
	}
	if startOffset > 0 {
		if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
			return err
		}
	}
	endOffset := fi.Size()
	if !hasHealth {
		state.StartedAt = time.Time{}
	}
	hadCurrentHour := false
	currentHour := now.UTC().Truncate(time.Hour)
	for _, b := range state.Buckets {
		if b.Hour.Equal(currentHour) {
			hadCurrentHour = true
			break
		}
	}
	records, err := foldJournal(io.LimitReader(f, 4<<20), &state)
	if err != nil {
		return err
	}
	if !hasHealth && records == 0 {
		return nil
	}
	if state.StartedAt.IsZero() {
		state.StartedAt = now
	}
	pruneBuckets(&state, now)
	var maintenanceErr error
	if !hadCurrentHour || state.MaintenanceError {
		maintenanceErr = pruneCommandStreams(dir, now.Add(-35*24*time.Hour))
		state.MaintenanceError = maintenanceErr != nil
	}
	state.JournalDev = dev
	state.JournalIno = ino
	state.JournalOffset = endOffset
	if err := writeState(health, state); err != nil {
		return err
	}
	newLog := logPath + ".new"
	nf, err := os.OpenFile(newLog, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	closeErr := nf.Close()
	if closeErr != nil {
		_ = os.Remove(newLog)
		return closeErr
	}
	if err := os.Rename(newLog, logPath); err != nil {
		_ = os.Remove(newLog)
		return err
	}
	return maintenanceErr
}

func readShardState(health, logPath string) (writerState, bool, error) {
	journal, jfi, _, err := openShardJournalShared(logPath, false, journalLockTimeout)
	if err != nil {
		return writerState{}, false, err
	}
	if journal != nil {
		defer journal.Close()
	}
	var state writerState
	hasHealth := false
	if raw, err := readBounded(health, 4<<20); err == nil {
		if err = json.Unmarshal(raw, &state); err != nil || !validWriterState(state) {
			return writerState{}, false, fmt.Errorf("invalid writer authority")
		}
		hasHealth = true
	} else if !os.IsNotExist(err) {
		return writerState{}, false, err
	}
	records := 0
	if journal != nil {
		dev, ino, err := fileIdentity(journal)
		if err != nil {
			return writerState{}, false, err
		}
		var startOffset int64
		if state.JournalDev == dev && state.JournalIno == ino {
			startOffset = state.JournalOffset
			if jfi.Size() < startOffset {
				return writerState{}, false, fmt.Errorf("writer journal truncated below compacted offset")
			}
		}
		if startOffset > 0 {
			if _, err := journal.Seek(startOffset, io.SeekStart); err != nil {
				return writerState{}, false, err
			}
		}
		records, err = foldJournal(io.LimitReader(journal, 4<<20), &state)
		if err != nil {
			return writerState{}, false, err
		}
	}
	if !hasHealth && records == 0 {
		return writerState{}, false, nil
	}
	if !validWriterState(state) {
		return writerState{}, false, fmt.Errorf("invalid merged writer authority")
	}
	return state, true, nil
}

// A marker has a fixed name per shard, so repeated failures cannot grow files.
// It remains visible for the retention window; later successful writes cannot
// retroactively prove the missing denominator.
func writeAuthorityFault(health string, at time.Time) error {
	raw, _ := json.Marshal(struct {
		At time.Time `json:"at"`
	}{at})
	f, err := os.CreateTemp(filepath.Dir(health), ".fault-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), strings.TrimSuffix(health, ".json")+".fault")
}

func writeState(path string, state writerState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmp)
		}
	}()
	_, err = f.Write(raw)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	// Atomic write + rename preserves process-crash gap accounting without
	// paying per-invocation APFS fsync barriers or post-rename ENOENT unlinks.
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	renamed = true
	return nil
}
func ReadProductWriterHealthSince(since time.Time) CLIWriterHealthReport {
	// The source field states the exact authority. Absence or corruption is
	// unknown, never a zero-failure claim about the factory writer.
	result := CLIWriterHealthReport{ObservedAt: time.Now().UTC(), Source: ProductSourceID + "-writer-v1", CoverageSince: since.UTC().Truncate(time.Hour), LatencyScope: "lock_queue_through_primary_append; last 256 observations per hour", FailureClasses: map[string]int64{}}
	dir := filepath.Dir(DefaultSourceTelemetryPathAt(ProductSourceID, time.Now()))
	jsonPaths, err := filepath.Glob(filepath.Join(dir, ".writer-health-s*.json"))
	logPaths, logErr := filepath.Glob(filepath.Join(dir, ".writer-health-s*.log"))
	faults, faultErr := filepath.Glob(filepath.Join(dir, ".writer-health-s*.fault"))
	authorityFault := faultErr != nil
	for _, path := range faults {
		raw, e := readBounded(path, 1024)
		var fault struct {
			At time.Time `json:"at"`
		}
		if e != nil || json.Unmarshal(raw, &fault) != nil || fault.At.IsZero() || !fault.At.Before(since.UTC().Truncate(time.Hour)) {
			authorityFault = true
			result.FailureClasses["authority_unavailable"]++
		}
	}
	if authorityFault {
		result.UnknownReason = "authority_unavailable"
	}
	if err != nil || logErr != nil {
		return result
	}
	shardSet := map[string]struct{}{}
	for _, p := range jsonPaths {
		name := filepath.Base(p)
		if suffix, ok := strings.CutPrefix(name, ".writer-health-"); ok {
			if suffix, ok = strings.CutSuffix(suffix, ".json"); ok && suffix != "" {
				shardSet[suffix] = struct{}{}
			}
		}
	}
	for _, p := range logPaths {
		name := filepath.Base(p)
		if suffix, ok := strings.CutPrefix(name, ".writer-health-"); ok {
			if suffix, ok = strings.CutSuffix(suffix, ".log"); ok && suffix != "" {
				shardSet[suffix] = struct{}{}
			}
		}
	}
	if len(shardSet) == 0 {
		return result
	}
	shards := make([]string, 0, len(shardSet))
	for s := range shardSet {
		shards = append(shards, s)
	}
	sort.Strings(shards)
	var latency []int64
	result.Known = true
	seenAny := false
	for _, suffix := range shards {
		health := filepath.Join(dir, ".writer-health-"+suffix+".json")
		logPath := filepath.Join(dir, ".writer-health-"+suffix+".log")
		state, hasState, readErr := readShardState(health, logPath)
		if readErr != nil {
			result.Known = false
			continue
		}
		if !hasState {
			continue
		}
		seenAny = true
		if state.MaintenanceError {
			result.FailureClasses["retention_io"]++
		}
		if state.StartedAt.After(result.CoverageSince) {
			result.CoverageSince = state.StartedAt
		}
		for _, b := range state.Buckets {
			if b.Hour.Before(since.UTC().Truncate(time.Hour)) {
				continue
			}
			result.Attempted += b.Attempted
			result.Written += b.Written
			result.Failed += b.Failed
			latency = append(latency, b.LatencyUS...)
		}
	}
	if !seenAny || authorityFault {
		result.Known = false
	}
	result.Gaps = result.Attempted - result.Written - result.Failed
	if result.Failed > 0 {
		result.FailureClasses["write_io"] = result.Failed
	}
	sort.Slice(latency, func(i, j int) bool { return latency[i] < latency[j] })
	result.LatencySamples = int64(len(latency))
	if len(latency) > 0 {
		result.LatencyMaxUS = latency[len(latency)-1]
		result.LatencyP95US = latency[(len(latency)-1)*95/100]
	}
	return result
}

func readBounded(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("writer authority is not a private regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("writer authority changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("writer authority exceeds limit")
	}
	return raw, nil
}
func validWriterState(s writerState) bool {
	if s.SchemaVersion != 1 || s.JournalOffset < 0 || len(s.Buckets) > 900 || s.StartedAt.IsZero() || s.StartedAt.After(time.Now().Add(5*time.Minute)) {
		return false
	}
	seen := map[time.Time]bool{}
	for _, b := range s.Buckets {
		if b.Hour.IsZero() || !b.Hour.Equal(b.Hour.UTC().Truncate(time.Hour)) || b.Hour.After(time.Now().Add(5*time.Minute)) || seen[b.Hour] || b.Attempted < 0 || b.Written < 0 || b.Failed < 0 || b.Written > b.Attempted-b.Failed || len(b.LatencyUS) > 256 {
			return false
		}
		seen[b.Hour] = true
		for _, n := range b.LatencyUS {
			if n < 0 {
				return false
			}
		}
	}
	return true
}
func pruneCommandStreams(dir string, cutoff time.Time) error {
	paths, err := filepath.Glob(filepath.Join(dir, "events-*.jsonl"))
	if err != nil {
		return err
	}
	for _, path := range paths {
		name := filepath.Base(path)
		if len(name) != len("events-2006-01-02-s00.jsonl") || name[17:19] != "-s" || name[19] < '0' || name[19] > '9' || name[20] < '0' || name[20] > '9' {
			continue
		}
		day, err := time.Parse("2006-01-02", name[7:17])
		if err != nil || !day.Before(cutoff.UTC().Truncate(24*time.Hour)) {
			continue
		}
		// History is never deleted: the aged shard moves to a verified gzip
		// archive beside it. ndev telemetry prune may move it on to its archive.
		if _, err := jsonl.ArchiveFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("command telemetry retention failed: %w", err)
		}
	}
	return nil
}

func commandDurationScope(action string) string {
	if action == "work.run" || action == "work.batch" {
		return "wait_and_child_runtime"
	}
	return "command_runtime"
}

// Use the factory's closed invocation vocabulary without importing the factory.
// These are product dispatcher exits; successfully exec'd work helpers own
// their lifecycle telemetry and do not return child exits through this path.
func commandOutcome(exit int, gateNotSatisfied bool) (string, string) {
	switch {
	case exit == 0:
		return "success", "none"
	case exit == 1 && gateNotSatisfied:
		return "expected_negative", "gate_not_satisfied"
	case exit == 2:
		return "user_input", "invalid_input"
	case exit >= 11 && exit <= 15:
		return "policy_block", "policy_denied"
	case exit == 124:
		return "timeout", "deadline_exceeded"
	case exit == 126 || exit == 127:
		return "dependency_unavailable", "dependency_launch"
	case exit == 129 || exit == 130 || exit == 143:
		return "cancelled", "interrupted"
	default:
		return "command_failure", "nonzero_exit"
	}
}
