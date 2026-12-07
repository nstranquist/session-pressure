package sessionpressure

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nstranquist/session-pressure/internal/jsonl"
	"github.com/nstranquist/session-pressure/internal/spdb"
)

const (
	maxDiskWriteHistoryRecordBytes = 2560
	diskWriteAlertStateFile        = "disk-write-alert-state.json"
	diskWriteCheckpointFile        = "disk-write-current.json"
)

type diskWriteAlertStateRecord struct {
	SchemaVersion int       `json:"schema_version"`
	ModelVersion  string    `json:"model_version"`
	Day           string    `json:"day"`
	Alerts        int       `json:"alerts"`
	IncidentOpen  bool      `json:"incident_open"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type diskHistogramBucket struct {
	Index int    `json:"index"`
	Count uint64 `json:"count"`
}

type diskHistogramRecord struct {
	Zero    uint64                `json:"zero,omitempty"`
	Buckets []diskHistogramBucket `json:"buckets,omitempty"`
	Count   uint64                `json:"count"`
	Sum     uint64                `json:"sum,omitempty"`
	FirstAt time.Time             `json:"first_at,omitempty,omitzero"`
	LastAt  time.Time             `json:"last_at,omitempty,omitzero"`
}

func (histogram diskHistogram) record() diskHistogramRecord {
	record := diskHistogramRecord{Zero: histogram.Zero, Count: histogram.Count, Sum: histogram.Sum, FirstAt: histogram.FirstAt, LastAt: histogram.LastAt}
	for index, count := range histogram.Buckets {
		if count > 0 {
			record.Buckets = append(record.Buckets, diskHistogramBucket{Index: index, Count: count})
		}
	}
	return record
}

func diskHistogramFromRecord(record diskHistogramRecord) diskHistogram {
	histogram := diskHistogram{}
	histogram.merge(record)
	return histogram
}

type diskExecutableHistory struct {
	Executable string              `json:"executable"`
	TotalBytes uint64              `json:"total_bytes,omitempty"`
	Histogram  diskHistogramRecord `json:"histogram"`
}

type diskWriteHistoryRecord struct {
	SchemaVersion    int                            `json:"schema_version"`
	ModelVersion     string                         `json:"model_version"`
	BaselineEpoch    int                            `json:"baseline_epoch,omitempty"`
	Hour             time.Time                      `json:"hour"`
	State            DiskWriteState                 `json:"state,omitempty"`
	BytesWritten     uint64                         `json:"bytes_written,omitempty"`
	SwapOutBytes     uint64                         `json:"swap_out_bytes,omitempty"`
	UnscoredGapBytes uint64                         `json:"unscored_gap_bytes,omitempty"`
	SampleCount      uint64                         `json:"sample_count,omitempty"`
	BaselineP99Bytes uint64                         `json:"baseline_p99_bytes,omitempty"`
	Contexts         map[string]diskHistogramRecord `json:"contexts"`
	Executables      []diskExecutableHistory        `json:"executables,omitempty"`
	// Writers is the hour's exact per-executable write total: the sum of
	// per-sample process deltas over every valid window, quiet or not.
	// Executables above holds baseline-training histograms only, so it
	// was empty in exactly the high hours, and its total_bytes summed a
	// rolling 15-minute window every sample (inflated about 60x).
	Writers []DiskWriteHistoryExecutable `json:"writers,omitempty"`
	// AttributedBytes is the hour's total of all process write deltas, so
	// readers can see how much of BytesWritten has a named writer.
	AttributedBytes uint64    `json:"attributed_bytes,omitempty"`
	LastSampleAt    time.Time `json:"last_sample_at,omitempty,omitzero"`
	DeviceIdentity  string    `json:"device_identity,omitempty"`
	DeviceBytes     uint64    `json:"device_bytes,omitempty"`
	DeviceCount     int       `json:"device_count,omitempty"`
	DeviceSource    string    `json:"device_source,omitempty"`

	executableHistograms map[string]*diskHistogram
	writerTotals         map[string]uint64
}

type DiskWriteHistoryExecutable struct {
	Executable string `json:"executable"`
	TotalBytes uint64 `json:"total_bytes,omitempty"`
}

type DiskWriteHistoryPoint struct {
	Hour             time.Time      `json:"hour"`
	State            DiskWriteState `json:"state,omitempty"`
	BytesWritten     uint64         `json:"bytes_written,omitempty"`
	SwapOutBytes     uint64         `json:"swap_out_bytes,omitempty"`
	UnscoredGapBytes uint64         `json:"unscored_gap_bytes,omitempty"`
	BaselineP99Bytes uint64         `json:"baseline_p99_bytes,omitempty"`
	SampleCount      uint64         `json:"sample_count"`
	// AttributedBytes is the part of BytesWritten with a named writer
	// (all-volume process counters, best effort). 0 for hours written
	// before writer attribution was recorded per hour.
	AttributedBytes uint64                       `json:"attributed_bytes,omitempty"`
	Executables     []DiskWriteHistoryExecutable `json:"executables,omitempty"`
}

type DiskWriteStore struct {
	Dir string
	Now func() time.Time
}

func NewDiskWriteStore(dir string) *DiskWriteStore {
	return &DiskWriteStore{Dir: dir, Now: time.Now}
}

func (store *DiskWriteStore) dayPath(at time.Time) string {
	return filepath.Join(store.Dir, "disk-writes-"+at.Local().Format("20060102")+".jsonl")
}

func (store *DiskWriteStore) sqlitePath() string {
	return filepath.Join(store.Dir, "disk-writes.sqlite")
}

func openDiskWriteSQLite(path string, readOnly bool) (*sql.DB, error) {
	if !readOnly {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		if err := spdb.PrivateFiles(path); err != nil {
			return nil, err
		}
	}
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	if readOnly {
		query.Set("mode", "ro")
	} else {
		query.Add("_pragma", "journal_mode(WAL)")
		query.Add("_pragma", "synchronous(NORMAL)")
	}
	db, err := spdb.Open((&url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if !readOnly {
		if _, err := db.Exec(`
			CREATE TABLE IF NOT EXISTS disk_write_records (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				hour_ns INTEGER NOT NULL,
				raw_json TEXT NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_disk_write_records_hour ON disk_write_records(hour_ns);
		`); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return db, nil
}

func (store *DiskWriteStore) alertStatePath() string {
	return filepath.Join(store.Dir, diskWriteAlertStateFile)
}

func (store *DiskWriteStore) checkpointPath() string {
	return filepath.Join(store.Dir, diskWriteCheckpointFile)
}

func (store *DiskWriteStore) loadAlertState() (diskWriteAlertStateRecord, bool, error) {
	if store == nil || strings.TrimSpace(store.Dir) == "" {
		return diskWriteAlertStateRecord{}, false, nil
	}
	body, err := os.ReadFile(store.alertStatePath())
	if errors.Is(err, os.ErrNotExist) {
		return diskWriteAlertStateRecord{}, false, nil
	}
	if err != nil {
		return diskWriteAlertStateRecord{}, false, err
	}
	var record diskWriteAlertStateRecord
	if err := json.Unmarshal(body, &record); err != nil {
		return diskWriteAlertStateRecord{}, true, fmt.Errorf("decode disk-write alert state: %w", err)
	}
	if record.SchemaVersion != 1 || record.ModelVersion != diskWriteModelVersion ||
		len(record.Day) != 8 || record.Alerts < 0 || record.Alerts > diskWriteAlertLimitPerDay {
		return diskWriteAlertStateRecord{}, true, errors.New("disk-write alert state is invalid")
	}
	return record, true, nil
}

func (store *DiskWriteStore) saveAlertState(record diskWriteAlertStateRecord) error {
	if store == nil || strings.TrimSpace(store.Dir) == "" {
		return nil
	}
	record.SchemaVersion = 1
	record.ModelVersion = diskWriteModelVersion
	if record.UpdatedAt.IsZero() {
		now := time.Now
		if store.Now != nil {
			now = store.Now
		}
		record.UpdatedAt = now().UTC()
	}
	body, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	return atomicWrite(store.alertStatePath(), body, 0o600)
}

func boundedDiskWriteHistoryRecord(record diskWriteHistoryRecord) (diskWriteHistoryRecord, []byte, error) {
	if record.SchemaVersion == 0 {
		record.SchemaVersion = 1
	}
	if record.ModelVersion == "" {
		record.ModelVersion = diskWriteModelVersion
	}
	if record.Hour.IsZero() {
		return record, nil, errors.New("disk-write history hour is required")
	}
	for {
		body, err := json.Marshal(record)
		if err != nil {
			return record, nil, err
		}
		if len(body) <= maxDiskWriteHistoryRecordBytes {
			return record, body, nil
		}
		if len(record.Executables) == 0 {
			// Writer attribution is the evidence an operator reads; it goes
			// last, after every training histogram.
			if len(record.Writers) > 0 {
				record.Writers = record.Writers[:len(record.Writers)-1]
				continue
			}
			return record, nil, fmt.Errorf("disk-write history record is %d bytes above %d-byte ceiling", len(body), maxDiskWriteHistoryRecordBytes)
		}
		record.Executables = record.Executables[:len(record.Executables)-1]
	}
}

func (store *DiskWriteStore) appendRecord(record diskWriteHistoryRecord) error {
	if store == nil || strings.TrimSpace(store.Dir) == "" {
		return errors.New("disk-write store directory is required")
	}
	record, body, err := boundedDiskWriteHistoryRecord(record)
	if err != nil {
		return err
	}
	db, err := openDiskWriteSQLite(store.sqlitePath(), false)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO disk_write_records (hour_ns, raw_json) VALUES (?, ?)`, record.Hour.UTC().UnixNano(), string(body))
	return err
}

func (store *DiskWriteStore) writeCheckpoint(record diskWriteHistoryRecord) error {
	if store == nil || strings.TrimSpace(store.Dir) == "" {
		return errors.New("disk-write store directory is required")
	}
	_, body, err := boundedDiskWriteHistoryRecord(record)
	if err != nil {
		return err
	}
	body = append(body, '\n')
	return atomicWrite(store.checkpointPath(), body, 0o600)
}

func (store *DiskWriteStore) loadCheckpoint(since time.Time) (diskWriteHistoryRecord, bool, error) {
	if store == nil || strings.TrimSpace(store.Dir) == "" {
		return diskWriteHistoryRecord{}, false, nil
	}
	body, err := os.ReadFile(store.checkpointPath())
	if errors.Is(err, os.ErrNotExist) {
		return diskWriteHistoryRecord{}, false, nil
	}
	if err != nil {
		return diskWriteHistoryRecord{}, false, err
	}
	if len(body) > maxDiskWriteHistoryRecordBytes+1 {
		return diskWriteHistoryRecord{}, true, fmt.Errorf("disk-write checkpoint is %d bytes above %d-byte ceiling", len(body), maxDiskWriteHistoryRecordBytes)
	}
	var record diskWriteHistoryRecord
	if err := json.Unmarshal(body, &record); err != nil {
		return diskWriteHistoryRecord{}, true, fmt.Errorf("decode disk-write checkpoint: %w", err)
	}
	if record.SchemaVersion != 1 || record.ModelVersion != diskWriteModelVersion || record.Hour.IsZero() || record.Hour.Before(since) {
		return diskWriteHistoryRecord{}, false, nil
	}
	return record, true, nil
}

func (store *DiskWriteStore) removeCheckpoint() error {
	if store == nil || strings.TrimSpace(store.Dir) == "" {
		return nil
	}
	err := os.Remove(store.checkpointPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func diskWriteCheckpointSuperseded(records []diskWriteHistoryRecord, checkpoint diskWriteHistoryRecord) bool {
	for _, record := range records {
		if !record.Hour.Equal(checkpoint.Hour) {
			continue
		}
		if (record.LastSampleAt.After(checkpoint.LastSampleAt) || record.LastSampleAt.Equal(checkpoint.LastSampleAt)) &&
			record.DeviceIdentity == checkpoint.DeviceIdentity &&
			record.DeviceBytes >= checkpoint.DeviceBytes {
			return true
		}
	}
	return false
}

func (store *DiskWriteStore) loadRecords(since time.Time) ([]diskWriteHistoryRecord, error) {
	if store == nil || strings.TrimSpace(store.Dir) == "" {
		return nil, nil
	}
	matches, err := filepath.Glob(filepath.Join(store.Dir, "disk-writes-*.jsonl"))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	records := make([]diskWriteHistoryRecord, 0, len(matches)*24)
	for _, path := range matches {
		file, openErr := os.Open(path)
		if openErr != nil {
			return nil, openErr
		}
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 4096), maxDiskWriteHistoryRecordBytes*2)
		for scanner.Scan() {
			var record diskWriteHistoryRecord
			if json.Unmarshal(scanner.Bytes(), &record) != nil || record.SchemaVersion != 1 || record.ModelVersion != diskWriteModelVersion || record.Hour.Before(since) {
				continue
			}
			records = append(records, record)
		}
		scanErr := scanner.Err()
		_ = file.Close()
		if scanErr != nil {
			return nil, scanErr
		}
	}
	if _, statErr := os.Stat(store.sqlitePath()); statErr == nil {
		db, openErr := openDiskWriteSQLite(store.sqlitePath(), true)
		if openErr != nil {
			return nil, openErr
		}
		rows, qErr := db.Query(`SELECT raw_json FROM disk_write_records WHERE hour_ns >= ? ORDER BY id ASC`, since.UTC().UnixNano())
		if qErr == nil {
			for rows.Next() {
				var raw string
				if rows.Scan(&raw) != nil {
					continue
				}
				var record diskWriteHistoryRecord
				if json.Unmarshal([]byte(raw), &record) != nil || record.SchemaVersion != 1 || record.ModelVersion != diskWriteModelVersion || record.Hour.Before(since) {
					continue
				}
				records = append(records, record)
			}
			_ = rows.Close()
		}
		_ = db.Close()
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Hour.Before(records[j].Hour) })
	return records, nil
}

func (store *DiskWriteStore) loadRecordsWithCheckpoint(since time.Time) ([]diskWriteHistoryRecord, *diskWriteHistoryRecord, error) {
	records, err := store.loadRecords(since)
	if err != nil {
		return nil, nil, err
	}
	checkpoint, found, checkpointErr := store.loadCheckpoint(since)
	if checkpointErr != nil {
		return nil, nil, checkpointErr
	}
	if !found || diskWriteCheckpointSuperseded(records, checkpoint) {
		return records, nil, nil
	}
	records = append(records, checkpoint)
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].Hour.Equal(records[j].Hour) {
			return records[i].LastSampleAt.Before(records[j].LastSampleAt)
		}
		return records[i].Hour.Before(records[j].Hour)
	})
	copy := checkpoint
	return records, &copy, nil
}

func (store *DiskWriteStore) ReadHistory(limit int, since time.Time) ([]DiskWriteHistoryPoint, int, error) {
	return store.readHistory(limit, since, 0)
}

func (store *DiskWriteStore) ReadHistoryWithExecutables(limit int, since time.Time, maxExecutables int) ([]DiskWriteHistoryPoint, int, error) {
	if maxExecutables <= 0 {
		maxExecutables = 8
	}
	return store.readHistory(limit, since, maxExecutables)
}

func summarizeHistoryExecutables(executables []diskExecutableHistory, maxExecutables int) []DiskWriteHistoryExecutable {
	if maxExecutables <= 0 || len(executables) == 0 {
		return nil
	}
	copied := append([]diskExecutableHistory(nil), executables...)
	sort.Slice(copied, func(i, j int) bool { return copied[i].TotalBytes > copied[j].TotalBytes })
	if len(copied) > maxExecutables {
		copied = copied[:maxExecutables]
	}
	out := make([]DiskWriteHistoryExecutable, 0, len(copied))
	for _, executable := range copied {
		name := strings.TrimSpace(executable.Executable)
		if name == "" {
			continue
		}
		out = append(out, DiskWriteHistoryExecutable{Executable: name, TotalBytes: executable.TotalBytes})
	}
	return out
}

// summarizeHistoryWriters returns the largest exact hourly writers.
func summarizeHistoryWriters(writers []DiskWriteHistoryExecutable, maxExecutables int) []DiskWriteHistoryExecutable {
	if maxExecutables <= 0 || len(writers) == 0 {
		return nil
	}
	copied := make([]DiskWriteHistoryExecutable, 0, len(writers))
	for _, writer := range writers {
		if name := strings.TrimSpace(writer.Executable); name != "" {
			copied = append(copied, DiskWriteHistoryExecutable{Executable: name, TotalBytes: writer.TotalBytes})
		}
	}
	sort.Slice(copied, func(i, j int) bool {
		if copied[i].TotalBytes != copied[j].TotalBytes {
			return copied[i].TotalBytes > copied[j].TotalBytes
		}
		return copied[i].Executable < copied[j].Executable
	})
	if len(copied) > maxExecutables {
		copied = copied[:maxExecutables]
	}
	return copied
}

func (store *DiskWriteStore) readHistory(limit int, since time.Time, maxExecutables int) ([]DiskWriteHistoryPoint, int, error) {
	records, _, err := store.loadRecordsWithCheckpoint(since)
	if err != nil {
		return nil, 0, err
	}
	byHour := make(map[time.Time]*DiskWriteHistoryPoint, len(records))
	latestByHour := make(map[time.Time]diskWriteHistoryRecord, len(records))
	hours := make([]time.Time, 0, len(records))
	for _, record := range records {
		hour := record.Hour.UTC()
		point := byHour[hour]
		if point == nil {
			point = &DiskWriteHistoryPoint{Hour: hour}
			byHour[hour] = point
			hours = append(hours, hour)
		}
		if latest, ok := latestByHour[hour]; !ok || diskWriteHistoryRecordNewer(record, latest) {
			point.State = record.State
			point.BaselineP99Bytes = record.BaselineP99Bytes
			latestByHour[hour] = record
			if maxExecutables > 0 {
				if len(record.Writers) > 0 {
					point.Executables = summarizeHistoryWriters(record.Writers, maxExecutables)
				} else {
					point.Executables = summarizeHistoryExecutables(record.Executables, maxExecutables)
				}
			}
		}
		point.BytesWritten = saturatingAddUint64(point.BytesWritten, record.BytesWritten)
		point.AttributedBytes = saturatingAddUint64(point.AttributedBytes, record.AttributedBytes)
		point.SwapOutBytes = saturatingAddUint64(point.SwapOutBytes, record.SwapOutBytes)
		point.UnscoredGapBytes = saturatingAddUint64(point.UnscoredGapBytes, record.UnscoredGapBytes)
		count := record.SampleCount
		if count == 0 {
			for _, histogram := range record.Contexts {
				count += histogram.Count
			}
		}
		point.SampleCount = saturatingAddUint64(point.SampleCount, count)
	}
	sort.Slice(hours, func(i, j int) bool { return hours[i].Before(hours[j]) })
	available := len(hours)
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	if len(hours) > limit {
		hours = hours[len(hours)-limit:]
	}
	points := make([]DiskWriteHistoryPoint, 0, len(hours))
	for index := len(hours) - 1; index >= 0; index-- {
		points = append(points, *byHour[hours[index]])
	}
	return points, available, nil
}

func diskWriteHistoryRecordNewer(candidate, current diskWriteHistoryRecord) bool {
	candidateAt := candidate.LastSampleAt
	if candidateAt.IsZero() {
		candidateAt = candidate.Hour
	}
	currentAt := current.LastSampleAt
	if currentAt.IsZero() {
		currentAt = current.Hour
	}
	if !candidateAt.Equal(currentAt) {
		return candidateAt.After(currentAt)
	}
	if candidate.DeviceBytes != current.DeviceBytes {
		return candidate.DeviceBytes > current.DeviceBytes
	}
	if candidate.SampleCount != current.SampleCount {
		return candidate.SampleCount > current.SampleCount
	}
	if candidate.BytesWritten != current.BytesWritten {
		return candidate.BytesWritten > current.BytesWritten
	}
	if candidate.UnscoredGapBytes != current.UnscoredGapBytes {
		return candidate.UnscoredGapBytes > current.UnscoredGapBytes
	}
	if candidate.State != current.State {
		return candidate.State > current.State
	}
	return candidate.BaselineP99Bytes > current.BaselineP99Bytes
}

func saturatingAddUint64(left, right uint64) uint64 {
	if left > ^uint64(0)-right {
		return ^uint64(0)
	}
	return left + right
}

func (store *DiskWriteStore) Prune(retentionDays int) error {
	if store == nil || retentionDays < 1 {
		return nil
	}
	now := time.Now
	if store.Now != nil {
		now = store.Now
	}
	cutoff := now().AddDate(0, 0, -retentionDays)
	cutoffDay := time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, time.Local)
	matches, err := filepath.Glob(filepath.Join(store.Dir, "disk-writes-*.jsonl"))
	if err != nil {
		return err
	}
	for _, path := range matches {
		dateText := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "disk-writes-"), ".jsonl")
		day, parseErr := time.ParseInLocation("20060102", dateText, time.Local)
		if parseErr != nil || !day.Before(cutoffDay) {
			continue
		}
		// History is never deleted: archive the aged day file (verified gzip).
		if _, archiveErr := jsonl.ArchiveFile(path); archiveErr != nil && !errors.Is(archiveErr, os.ErrNotExist) {
			return archiveErr
		}
	}
	return nil
}
