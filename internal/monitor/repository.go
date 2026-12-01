package monitor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kongshan4219/stackpier/internal/clock"
)

// Repository manages SQLite persistence for the metric_samples time-series table.
type Repository struct {
	db *sql.DB
}

// NewRepository constructs a metric Repository backed by db.
func NewRepository(db *sql.DB) *Repository {
	return &Repository{db: db}
}

const metricSampleSelectColumns = `
	id, server_id, collected_at, cpu_percent, load_1, load_5, load_15,
	mem_used_bytes, mem_total_bytes, disk_used_bytes, disk_total_bytes,
	disks_json, net_rx_bytes_per_sec, net_tx_bytes_per_sec, uptime_sec
`

// InsertSample persists a single host metric sample and returns its assigned auto-increment ID.
// CollectedAt is normalized to second-precision Asia/Shanghai (+08:00) RFC 3339, and nil/empty
// Disks slices are serialized as JSON '[]'.
func (r *Repository) InsertSample(ctx context.Context, sample MetricSample) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("monitor repository db must not be nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	collectedAtTime, err := parseRFC3339NanoShanghai(sample.CollectedAt)
	if err != nil {
		return 0, fmt.Errorf("invalid collected_at %q: %w", sample.CollectedAt, err)
	}
	collectedAtFloor := floorToSecond(collectedAtTime)
	if err := validateRFC3339Year(collectedAtFloor); err != nil {
		return 0, fmt.Errorf("invalid collected_at %q: %w", sample.CollectedAt, err)
	}
	collectedAt := clock.FormatRFC3339(collectedAtFloor)

	disks := sample.Disks
	if disks == nil {
		disks = make([]DiskMount, 0)
	}
	disksJSON, err := json.Marshal(disks)
	if err != nil {
		return 0, fmt.Errorf("marshal disks_json: %w", err)
	}

	res, err := r.db.ExecContext(ctx, `
		INSERT INTO metric_samples (
			server_id, collected_at, cpu_percent, load_1, load_5, load_15,
			mem_used_bytes, mem_total_bytes, disk_used_bytes, disk_total_bytes,
			disks_json, net_rx_bytes_per_sec, net_tx_bytes_per_sec, uptime_sec
		) VALUES (
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?
		)`,
		sample.ServerID,
		collectedAt,
		sample.CPUPercent,
		sample.Load1,
		sample.Load5,
		sample.Load15,
		sample.MemUsedBytes,
		sample.MemTotalBytes,
		sample.DiskUsedBytes,
		sample.DiskTotalBytes,
		string(disksJSON),
		sample.NetRxBytesPerSec,
		sample.NetTxBytesPerSec,
		sample.UptimeSec,
	)
	if err != nil {
		return 0, fmt.Errorf("insert metric sample: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("get inserted metric sample id: %w", err)
	}
	return id, nil
}

// GetLatest retrieves the most recent metric sample for serverID.
// When no samples exist for the server, it returns (nil, nil).
func (r *Repository) GetLatest(ctx context.Context, serverID string) (*MetricSample, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("monitor repository db must not be nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	row := r.db.QueryRowContext(
		ctx,
		`SELECT `+metricSampleSelectColumns+`
		FROM metric_samples
		WHERE server_id = ?
		ORDER BY collected_at DESC, id DESC
		LIMIT 1`,
		serverID,
	)
	sample, err := scanMetricSample(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query latest metric sample: %w", err)
	}
	return &sample, nil
}

// ListRange retrieves all metric samples for serverID within the inclusive [fromRFC3339, toRFC3339]
// interval, ordered by collected_at ASC, id ASC.
// Sub-second bounds are adjusted against second-precision stored timestamps (ceiling from,
// flooring to) so the closed interval semantics remain exact; if rounding yields an empty span,
// an empty non-nil slice is returned without error.
func (r *Repository) ListRange(ctx context.Context, serverID, fromRFC3339, toRFC3339 string) ([]MetricSample, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("monitor repository db must not be nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	fromTime, err := parseRFC3339NanoShanghai(fromRFC3339)
	if err != nil {
		return nil, fmt.Errorf("invalid from timestamp %q: %w", fromRFC3339, err)
	}
	toTime, err := parseRFC3339NanoShanghai(toRFC3339)
	if err != nil {
		return nil, fmt.Errorf("invalid to timestamp %q: %w", toRFC3339, err)
	}

	fromCeil := ceilToSecond(fromTime)
	if err := validateRFC3339Year(fromCeil); err != nil {
		return nil, fmt.Errorf("invalid from timestamp %q: %w", fromRFC3339, err)
	}
	toFloor := floorToSecond(toTime)
	if err := validateRFC3339Year(toFloor); err != nil {
		return nil, fmt.Errorf("invalid to timestamp %q: %w", toRFC3339, err)
	}
	if fromCeil.After(toFloor) {
		return make([]MetricSample, 0), nil
	}

	rows, err := r.db.QueryContext(
		ctx,
		`SELECT `+metricSampleSelectColumns+`
		FROM metric_samples
		WHERE server_id = ?
		  AND collected_at >= ?
		  AND collected_at <= ?
		ORDER BY collected_at ASC, id ASC`,
		serverID,
		clock.FormatRFC3339(fromCeil),
		clock.FormatRFC3339(toFloor),
	)
	if err != nil {
		return nil, fmt.Errorf("list metric samples: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	samples := make([]MetricSample, 0)
	for rows.Next() {
		sample, err := scanMetricSample(rows)
		if err != nil {
			return nil, fmt.Errorf("scan metric sample row: %w", err)
		}
		samples = append(samples, sample)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate metric sample rows: %w", err)
	}
	return samples, nil
}

// DeleteBefore deletes all metric samples strictly older than cutoffRFC3339 (collected_at < cutoff)
// across all servers and returns the number of deleted rows.
func (r *Repository) DeleteBefore(ctx context.Context, cutoffRFC3339 string) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("monitor repository db must not be nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	cutoffTime, err := parseRFC3339NanoShanghai(cutoffRFC3339)
	if err != nil {
		return 0, fmt.Errorf("invalid cutoff timestamp %q: %w", cutoffRFC3339, err)
	}
	// For strict inequality against second-precision collected_at, a cutoff with
	// sub-second nanoseconds deletes samples at that whole second as well.
	cutoffCeil := ceilToSecond(cutoffTime)
	if err := validateRFC3339Year(cutoffCeil); err != nil {
		return 0, fmt.Errorf("invalid cutoff timestamp %q: %w", cutoffRFC3339, err)
	}

	res, err := r.db.ExecContext(
		ctx,
		`DELETE FROM metric_samples WHERE collected_at < ?`,
		clock.FormatRFC3339(cutoffCeil),
	)
	if err != nil {
		return 0, fmt.Errorf("delete expired metric samples: %w", err)
	}

	deleted, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("check deleted metric sample count: %w", err)
	}
	return deleted, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMetricSample(scanner rowScanner) (MetricSample, error) {
	var (
		sample    MetricSample
		disksJSON string
	)

	err := scanner.Scan(
		&sample.ID,
		&sample.ServerID,
		&sample.CollectedAt,
		&sample.CPUPercent,
		&sample.Load1,
		&sample.Load5,
		&sample.Load15,
		&sample.MemUsedBytes,
		&sample.MemTotalBytes,
		&sample.DiskUsedBytes,
		&sample.DiskTotalBytes,
		&disksJSON,
		&sample.NetRxBytesPerSec,
		&sample.NetTxBytesPerSec,
		&sample.UptimeSec,
	)
	if err != nil {
		return MetricSample{}, err
	}

	sample.Disks = make([]DiskMount, 0)
	if trimmed := strings.TrimSpace(disksJSON); trimmed != "" && trimmed != "[]" && trimmed != "null" {
		if err := json.Unmarshal([]byte(trimmed), &sample.Disks); err != nil {
			return MetricSample{}, fmt.Errorf("unmarshal disks_json: %w", err)
		}
		if sample.Disks == nil {
			sample.Disks = make([]DiskMount, 0)
		}
	}

	return sample, nil
}
