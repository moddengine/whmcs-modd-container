package bandwidth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCollectAcrossRotationRestartAndMonthBoundary(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	logPath, dbPath := filepath.Join(dir, "access.log"), filepath.Join(dir, "usage.sqlite")
	zone, err := time.LoadLocation("Australia/Melbourne")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 30, 23, 58, 0, 0, zone)
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	entry := func(at time.Time, host string, download int) string {
		return fmt.Sprintf("{\"ts\":%q,\"logger\":\"http.log.access.modd_bandwidth.whmcs-123\",\"request\":{\"host\":%q},\"bytes_read\":3,\"size\":%d}\n", at.Format(time.RFC3339Nano), host, download)
	}
	old := entry(start, "Example.com:443", 900)
	partial := entry(start.Add(time.Minute), "www.example.com", 100)
	write(logPath, old+partial[:len(partial)-1])
	collector, err := Open(ctx, logPath, dbPath, zone, start)
	if err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(ctx, start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	snapshot, err := collector.Snapshot(ctx, start.Add(time.Minute), nil)
	if err != nil || len(snapshot.Services) != 1 || snapshot.Services[0].Today.DownloadBytes != 900 {
		t.Fatalf("partial line was counted or complete line was lost: %+v, %v", snapshot, err)
	}
	if err := collector.Close(); err != nil {
		t.Fatal(err)
	}
	write(logPath, old+partial)
	rotated := filepath.Join(dir, "access-2026-11-30T12-59-59.000-time_1.log")
	if err := os.Rename(logPath, rotated); err != nil {
		t.Fatal(err)
	}
	december := start.Add(3 * time.Minute)
	write(logPath, entry(december, "stage.example.com", 17))
	collector, err = Open(ctx, logPath, dbPath, zone, december)
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	if err := collector.Collect(ctx, december); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(ctx, december.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	snapshot, err = collector.Snapshot(ctx, december.Add(time.Minute), map[string][]string{"whmcs-123": {"example.com", "www.example.com", "stage.example.com"}})
	if err != nil || len(snapshot.Services) != 1 {
		t.Fatalf("December snapshot: %+v, %v", snapshot, err)
	}
	service := snapshot.Services[0]
	if service.Today != (Totals{UploadBytes: 3, DownloadBytes: 17}) || service.MonthToDate != service.Today || len(service.Hostnames) != 3 {
		t.Fatalf("unexpected December usage: %+v", service)
	}
	if _, err := os.Stat(rotated); !os.IsNotExist(err) {
		t.Fatalf("processed log still exists: %v", err)
	}
}

func TestLostRotationWithholdsSnapshotUntilNextMonth(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	start := time.Date(2026, 11, 30, 23, 50, 0, 0, time.UTC)
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	collector, err := Open(ctx, path, filepath.Join(dir, "usage.sqlite"), time.UTC, start)
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	if err := collector.Collect(ctx, start); err != nil {
		t.Fatal(err)
	}
	if _, err := collector.Snapshot(ctx, start.Add(6*time.Minute), nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("stale snapshot error = %v", err)
	}
	newLog := filepath.Join(dir, "next.log")
	if err := os.WriteFile(newLog, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(newLog, path); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(ctx, start.Add(time.Minute)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing file error = %v", err)
	}
	if _, err := collector.Snapshot(ctx, start.Add(time.Minute), nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("incomplete snapshot error = %v", err)
	}
	nextMonth := start.Add(11 * time.Minute)
	if err := collector.Collect(ctx, nextMonth); err != nil {
		t.Fatal(err)
	}
	snapshot, err := collector.Snapshot(ctx, nextMonth, map[string][]string{"whmcs-123": {"example.com"}})
	if err != nil || len(snapshot.Services) != 1 || snapshot.Services[0].MonthToDate != (Totals{}) {
		t.Fatalf("new month snapshot = %+v, %v", snapshot, err)
	}
}

func TestCommittedRollSurvivesCleanupFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("ordinary directory permissions are needed to simulate cleanup failure")
	}
	ctx := t.Context()
	dir := t.TempDir()
	logs := filepath.Join(dir, "logs")
	if err := os.Mkdir(logs, 0700); err != nil {
		t.Fatal(err)
	}
	path, dbPath := filepath.Join(logs, "access.log"), filepath.Join(dir, "usage.sqlite")
	stamp := time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)
	entry := `{"ts":"2026-12-03T11:00:00Z","logger":"http.log.access.modd_bandwidth.whmcs-123","request":{"host":"example.com"},"bytes_read":0,"size":3145728}` + "\n"
	archive := filepath.Join(logs, "access-2026-12-03T11-00-00.123-size.log")
	if err := os.WriteFile(archive, []byte(entry), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	collector, err := Open(ctx, path, dbPath, time.UTC, stamp)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(logs, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(logs, 0700) })
	if err := collector.Collect(ctx, stamp); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("simulated cleanup failure = %v", err)
	}
	if err := collector.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(logs, 0700); err != nil {
		t.Fatal(err)
	}
	collector, err = Open(ctx, path, dbPath, time.UTC, stamp.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	if err := collector.Collect(ctx, stamp.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	snapshot, err := collector.Snapshot(ctx, stamp.Add(time.Minute), nil)
	if err != nil || len(snapshot.Services) != 1 || snapshot.Services[0].MonthToDate.DownloadBytes != 3145728 {
		t.Fatalf("restart counted an already committed archive again: %+v, %v", snapshot, err)
	}
}

func TestKeepsTodayAnd365CompletedDays(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	today := time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)
	start := today.AddDate(0, 0, -366)
	var log string
	for _, stamp := range []time.Time{start, start.AddDate(0, 0, 1), today} {
		log += fmt.Sprintf("{\"ts\":%q,\"logger\":\"http.log.access.modd_bandwidth.whmcs-123\",\"request\":{\"host\":\"example.com\"},\"bytes_read\":0,\"size\":1}\n", stamp.Format(time.RFC3339))
	}
	if err := os.WriteFile(path, []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	collector, err := Open(ctx, path, filepath.Join(dir, "usage.sqlite"), time.UTC, start)
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	if err := collector.Collect(ctx, today.AddDate(0, 0, -1)); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(ctx, today); err != nil {
		t.Fatal(err)
	}
	var oldest string
	var days int
	if err := collector.db.QueryRowContext(ctx, `SELECT MIN(day), COUNT(*) FROM daily_usage`).Scan(&oldest, &days); err != nil {
		t.Fatal(err)
	}
	if oldest != "2025-12-03" || days != 2 {
		t.Fatalf("retained %d daily rows starting on %s", days, oldest)
	}
}

func TestReactivatedLoggingWithholdsIncompleteMonth(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "access.log")
	if err := os.WriteFile(logPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)
	collector, err := Open(ctx, logPath, filepath.Join(dir, "usage.sqlite"), time.UTC, now)
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	if err := collector.MarkCoverageInterrupted(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(ctx, now); err != nil {
		t.Fatalf("first activation: %v", err)
	}
	resumed := now.Add(time.Hour)
	if err := collector.MarkCoverageInterrupted(ctx, resumed); err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(ctx, resumed); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("reactivated collection = %v", err)
	}
	if _, err := collector.Snapshot(ctx, resumed, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("reactivated snapshot = %v", err)
	}
}
