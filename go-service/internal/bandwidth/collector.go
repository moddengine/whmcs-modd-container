// Package bandwidth aggregates the Caddy access log into daily usage snapshots.
package bandwidth

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/moddengine/whmcs-container-controller/internal/model"
	_ "modernc.org/sqlite"
)

const (
	LoggerPrefix = "modd_bandwidth."
	interval     = time.Minute
	dayLayout    = "2006-01-02"
	monthLayout  = "2006-01"
)

var (
	ErrUnavailable = errors.New("bandwidth figures are stale or incomplete")
	rotationSuffix = regexp.MustCompile(`^-\d{4}-\d{2}-\d{2}T[\d.-]+(?:-(?:time|size))?(?:_\d+)?\.log$`)
)

type Collector struct {
	path  string
	db    *sql.DB
	zone  *time.Location
	start time.Time
}

type Totals struct {
	UploadBytes   int64 `json:"upload_bytes"`
	DownloadBytes int64 `json:"download_bytes"`
}

type Usage struct {
	Today       Totals `json:"today"`
	MonthToDate Totals `json:"month_to_date"`
}

type ServiceUsage struct {
	ID string `json:"service_id"`
	Usage
	Hostnames map[string]Usage `json:"hostnames"`
}

type Snapshot struct {
	Date              string         `json:"date"`
	Timezone          string         `json:"timezone"`
	CoverageStartedAt time.Time      `json:"coverage_started_at"`
	CollectedAt       time.Time      `json:"collected_at"`
	Services          []ServiceUsage `json:"services"`
}

const schema = `
CREATE TABLE IF NOT EXISTS daily_usage (
    day TEXT NOT NULL, service_id TEXT NOT NULL, hostname TEXT NOT NULL,
    upload_bytes INTEGER NOT NULL, download_bytes INTEGER NOT NULL,
    PRIMARY KEY (day, service_id, hostname)
);
CREATE TABLE IF NOT EXISTS log_offsets (
    file_id TEXT PRIMARY KEY, byte_offset INTEGER NOT NULL, archived_path TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS collection (
    id INTEGER PRIMARY KEY CHECK (id = 1), timezone TEXT NOT NULL, started_at TEXT NOT NULL,
    collected_at TEXT NOT NULL DEFAULT '', active_file TEXT NOT NULL DEFAULT '',
    incomplete_through TEXT NOT NULL DEFAULT ''
);`

func Open(ctx context.Context, logPath, dbPath string, zone *time.Location, now time.Time) (*Collector, error) {
	file, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDONLY, 0600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: dbPath}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO collection (id, timezone, started_at) VALUES (1, ?, ?)`, zone.String(), now.UTC().Format(time.RFC3339Nano)); err != nil {
		_ = db.Close()
		return nil, err
	}
	var storedZone, startedAt string
	if err := db.QueryRowContext(ctx, `SELECT timezone, started_at FROM collection WHERE id = 1`).Scan(&storedZone, &startedAt); err != nil {
		_ = db.Close()
		return nil, err
	}
	if storedZone != zone.String() {
		_ = db.Close()
		return nil, fmt.Errorf("bandwidth database uses timezone %s, configured timezone is %s", storedZone, zone)
	}
	start, err := time.Parse(time.RFC3339Nano, startedAt)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Collector{path: logPath, db: db, zone: zone, start: start}, nil
}

func (c *Collector) Close() error { return c.db.Close() }

// MarkCoverageInterrupted is called before adding logging to already routed sites.
// The first activation starts new history, but a reactivation can have a gap.
func (c *Collector) MarkCoverageInterrupted(ctx context.Context, now time.Time) error {
	_, err := c.db.ExecContext(ctx, `UPDATE collection SET incomplete_through = ? WHERE id = 1 AND collected_at != ''`,
		now.In(c.zone).Format(monthLayout))
	return err
}

func (c *Collector) Run(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := c.Collect(ctx, time.Now()); err != nil && ctx.Err() == nil {
			logger.Warn("collect bandwidth", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type segment struct {
	file *os.File
	id   string
	size int64
}

func openSegment(path string) (segment, error) {
	file, err := os.Open(path)
	if err != nil {
		return segment{}, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return segment{}, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return segment{}, fmt.Errorf("invalid bandwidth log file %s", path)
	}
	stat := info.Sys().(*syscall.Stat_t)
	return segment{file: file, id: fmt.Sprintf("%d:%d%s", stat.Dev, stat.Ino, fileGeneration(file)), size: info.Size()}, nil
}

func (c *Collector) Collect(ctx context.Context, now time.Time) error {
	active, err := openSegment(c.path)
	if err != nil {
		return err
	}
	defer active.file.Close()
	entries, err := os.ReadDir(filepath.Dir(c.path))
	if err != nil {
		return err
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var previous, incomplete string
	if err := tx.QueryRowContext(ctx, `SELECT active_file, incomplete_through FROM collection WHERE id = 1`).Scan(&previous, &incomplete); err != nil {
		return err
	}
	foundPrevious := previous == "" || previous == active.id
	local := now.In(c.zone)
	cutoff := local.AddDate(0, 0, -365).Format(dayLayout)
	month := local.Format(monthLayout)
	var cleanup []archivedLog
	base := strings.TrimSuffix(filepath.Base(c.path), ".log")
	for _, entry := range entries {
		suffix, matches := strings.CutPrefix(entry.Name(), base)
		if !matches || !rotationSuffix.MatchString(suffix) || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(filepath.Dir(c.path), entry.Name())
		rolled, err := openSegment(path)
		if err != nil {
			return err
		}
		if rolled.id == active.id {
			_ = rolled.file.Close()
			continue
		}
		foundPrevious = foundPrevious || rolled.id == previous
		lost, err := c.consume(ctx, tx, rolled, path, cutoff)
		_ = rolled.file.Close()
		if err != nil {
			return err
		}
		if lost {
			incomplete = month
		}
		cleanup = append(cleanup, archivedLog{rolled.id, path})
	}
	lost, err := c.consume(ctx, tx, active, "", cutoff)
	if err != nil {
		return err
	}
	if lost || !foundPrevious {
		incomplete = month
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM daily_usage WHERE day < ?`, cutoff); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE collection SET collected_at = ?, active_file = ?, incomplete_through = ? WHERE id = 1`,
		now.UTC().Format(time.RFC3339Nano), active.id, incomplete); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := c.cleanup(ctx, cleanup); err != nil {
		return err
	}
	if incomplete >= month {
		return ErrUnavailable
	}
	return nil
}

type archivedLog struct {
	id   string
	path string
}

func (c *Collector) cleanup(ctx context.Context, consumed []archivedLog) error {
	for _, log := range consumed {
		current, err := openSegment(log.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		_ = current.file.Close()
		if current.id != log.id {
			continue
		}
		if err := os.Remove(log.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// After cleanup, only the active generation can still need a checkpoint.
	_, err := c.db.ExecContext(ctx, `DELETE FROM log_offsets WHERE file_id != (SELECT active_file FROM collection WHERE id = 1)`)
	return err
}

type dailyKey struct {
	day      string
	service  string
	hostname string
}

func (c *Collector) consume(ctx context.Context, tx *sql.Tx, log segment, archive, cutoff string) (bool, error) {
	var offset int64
	var processedArchive string
	if err := tx.QueryRowContext(ctx, `SELECT byte_offset, archived_path FROM log_offsets WHERE file_id = ?`, log.id).Scan(&offset, &processedArchive); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if archive != "" && processedArchive == archive {
		return false, nil
	}
	if processedArchive != "" {
		offset = 0 // An inode from a deleted archive has been reused.
	}
	lost := offset > log.size
	if lost {
		offset = 0
	}
	reader := bufio.NewReaderSize(io.NewSectionReader(log.file, offset, log.size-offset), 64<<10)
	daily := make(map[dailyKey]Totals)
	for {
		line, err := reader.ReadSlice('\n')
		if errors.Is(err, io.EOF) {
			lost = lost || (archive != "" && len(line) != 0)
			break
		}
		if err != nil {
			return false, fmt.Errorf("read bandwidth log %s: %w", log.file.Name(), err)
		}
		offset += int64(len(line))
		key, total, eligible, err := c.decode(line)
		if err != nil {
			lost = true
			continue
		}
		if eligible && key.day >= cutoff {
			daily[key] = daily[key].plus(total)
		}
	}
	for key, total := range daily {
		if _, err := tx.ExecContext(ctx, `INSERT INTO daily_usage VALUES (?, ?, ?, ?, ?)
ON CONFLICT (day, service_id, hostname) DO UPDATE SET
    upload_bytes = upload_bytes + excluded.upload_bytes,
    download_bytes = download_bytes + excluded.download_bytes`,
			key.day, key.service, key.hostname, total.UploadBytes, total.DownloadBytes); err != nil {
			return false, err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO log_offsets VALUES (?, ?, ?)
ON CONFLICT (file_id) DO UPDATE SET byte_offset = excluded.byte_offset, archived_path = excluded.archived_path`, log.id, offset, archive)
	return lost, err
}

func (c *Collector) decode(line []byte) (dailyKey, Totals, bool, error) {
	var entry struct {
		Timestamp time.Time `json:"ts"`
		Logger    string    `json:"logger"`
		Request   struct {
			Host string `json:"host"`
		} `json:"request"`
		Upload   *int64 `json:"bytes_read"`
		Download *int64 `json:"size"`
	}
	if err := json.Unmarshal(line, &entry); err != nil {
		return dailyKey{}, Totals{}, false, err
	}
	id, matched := strings.CutPrefix(entry.Logger, "http.log.access."+LoggerPrefix)
	host := entry.Request.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if !matched || model.ValidateServiceID(id) != nil || host == "" || entry.Timestamp.IsZero() ||
		entry.Upload == nil || entry.Download == nil || *entry.Upload < 0 || *entry.Download < 0 {
		return dailyKey{}, Totals{}, false, errors.New("invalid bandwidth log entry")
	}
	key := dailyKey{entry.Timestamp.In(c.zone).Format(dayLayout), id, host}
	return key, Totals{UploadBytes: *entry.Upload, DownloadBytes: *entry.Download}, !entry.Timestamp.Before(c.start), nil
}

func (t Totals) plus(other Totals) Totals {
	return Totals{UploadBytes: t.UploadBytes + other.UploadBytes, DownloadBytes: t.DownloadBytes + other.DownloadBytes}
}

// Snapshot includes zero usage for hosts whose current routes have bandwidth logging.
func (c *Collector) Snapshot(ctx context.Context, now time.Time, metered map[string][]string) (Snapshot, error) {
	tx, err := c.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Snapshot{}, err
	}
	defer tx.Rollback()
	var collectedAt, incomplete string
	if err := tx.QueryRowContext(ctx, `SELECT collected_at, incomplete_through FROM collection WHERE id = 1`).Scan(&collectedAt, &incomplete); err != nil {
		return Snapshot{}, err
	}
	local := now.In(c.zone)
	day, month := local.Format(dayLayout), local.Format(monthLayout)
	collected, err := time.Parse(time.RFC3339Nano, collectedAt)
	if err != nil || incomplete >= month || now.Sub(collected) > 5*interval ||
		collected.In(c.zone).Format(dayLayout) != day {
		return Snapshot{}, ErrUnavailable
	}
	rows, err := tx.QueryContext(ctx, `SELECT service_id, hostname,
    SUM(CASE WHEN day = ? THEN upload_bytes ELSE 0 END),
    SUM(CASE WHEN day = ? THEN download_bytes ELSE 0 END),
    SUM(upload_bytes), SUM(download_bytes)
FROM daily_usage WHERE day BETWEEN ? AND ? GROUP BY service_id, hostname`, day, day, month+"-01", day)
	if err != nil {
		return Snapshot{}, err
	}
	defer rows.Close()
	hosts := make(map[string]map[string]Usage, len(metered))
	for id, names := range metered {
		hosts[id] = make(map[string]Usage, len(names))
		for _, name := range names {
			hosts[id][name] = Usage{}
		}
	}
	for rows.Next() {
		var id, host string
		var usage Usage
		if err := rows.Scan(&id, &host, &usage.Today.UploadBytes, &usage.Today.DownloadBytes,
			&usage.MonthToDate.UploadBytes, &usage.MonthToDate.DownloadBytes); err != nil {
			return Snapshot{}, err
		}
		if hosts[id] == nil {
			hosts[id] = make(map[string]Usage)
		}
		hosts[id][host] = usage
	}
	if err := rows.Err(); err != nil {
		return Snapshot{}, err
	}
	snapshot := Snapshot{Date: day, Timezone: c.zone.String(), CoverageStartedAt: c.start, CollectedAt: collected,
		Services: make([]ServiceUsage, 0, len(hosts))}
	for _, id := range slices.Sorted(maps.Keys(hosts)) {
		service := ServiceUsage{ID: id, Hostnames: hosts[id]}
		for _, usage := range service.Hostnames {
			service.Today = service.Today.plus(usage.Today)
			service.MonthToDate = service.MonthToDate.plus(usage.MonthToDate)
		}
		snapshot.Services = append(snapshot.Services, service)
	}
	return snapshot, nil
}
