package safecastfetcher

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"safecast-new-map/pkg/database"
)

// Fixed-location devices on api.safecast.org post single measurements
// (measurement_import_id = null) instead of bGeigie logs. We mirror them into
// realtime_measurements so they appear as realtime markers with history graphs.

const (
	fixedAPIBase   = "https://api.safecast.org"
	fixedTransport = "safecast-api-single"
	fixedPageSize  = 1000
	fixedAssumedCP = "lnd_7317" // cpm -> µSv/h calibration when the API gives no tube
)

// FixedConfig configures the single-measurement mirror.
type FixedConfig struct {
	DB       *database.Database
	DBType   string
	UserIDs  []int64
	Interval time.Duration
	// StartDate limits history backfill (YYYY-MM-DD, empty = 365 days back).
	StartDate string
	Logf      func(string, ...any)
}

type apiMeasurement struct {
	ID         int64    `json:"id"`
	Value      *float64 `json:"value"`
	Unit       string   `json:"unit"`
	CapturedAt *string  `json:"captured_at"`
	Height     *float64 `json:"height"`
	DeviceID   any      `json:"device_id"`
	Latitude   *float64 `json:"latitude"`
	Longitude  *float64 `json:"longitude"`
}

type fixedMirror struct {
	cfg    FixedConfig
	http   *http.Client
	cutoff int64
}

// StartFixed launches the background mirror. Only pgx is supported.
func StartFixed(ctx context.Context, cfg FixedConfig) {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if strings.ToLower(cfg.DBType) != "pgx" {
		cfg.Logf("[safecast-fixed] requires -db-type pgx; disabled")
		return
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Minute
	}
	cutoff := time.Now().AddDate(-1, 0, 0).Unix()
	if t, err := time.Parse("2006-01-02", cfg.StartDate); err == nil {
		cutoff = t.Unix()
	}
	m := &fixedMirror{cfg: cfg, http: &http.Client{Timeout: 60 * time.Second}, cutoff: cutoff}
	go m.run(ctx)
}

func (m *fixedMirror) run(ctx context.Context) {
	m.cfg.Logf("[safecast-fixed] start: users=%d interval=%s since=%s", len(m.cfg.UserIDs), m.cfg.Interval, time.Unix(m.cutoff, 0).UTC().Format("2006-01-02"))
	// One goroutine per user so a huge backfill (millions of rows) does not
	// delay the small users.
	for _, uid := range m.cfg.UserIDs {
		go func(uid int64) {
			for {
				if err := m.syncUser(ctx, uid); err != nil && ctx.Err() == nil {
					m.cfg.Logf("[safecast-fixed] user %d: %v", uid, err)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(m.cfg.Interval):
				}
			}
		}(uid)
	}
}

func (m *fixedMirror) fetchPage(ctx context.Context, uid int64, page int) ([]apiMeasurement, error) {
	u := fmt.Sprintf("%s/measurements.json?user_id=%d&per_page=%d&page=%d", fixedAPIBase, uid, fixedPageSize, page)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("measurements page %d: status %d", page, resp.StatusCode)
	}
	var out []apiMeasurement
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *fixedMirror) userName(ctx context.Context, uid int64) string {
	c := &Client{baseURL: fixedAPIBase, httpClient: m.http}
	if u, err := c.FetchUser(ctx, uid); err == nil && u != nil && strings.TrimSpace(u.Name) != "" {
		return strings.TrimSpace(u.Name)
	}
	return fmt.Sprintf("Safecast user %d", uid)
}

// convert maps an API row to a realtime row; ok=false drops unusable rows.
func convertFixed(uid int64, name string, a apiMeasurement) (database.RealtimeMeasurement, bool) {
	if a.Value == nil || a.CapturedAt == nil || a.Latitude == nil || a.Longitude == nil || *a.Value <= 0 {
		return database.RealtimeMeasurement{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, *a.CapturedAt)
	if err != nil {
		return database.RealtimeMeasurement{}, false
	}
	if ts.Unix() > time.Now().Unix()+3600 {
		return database.RealtimeMeasurement{}, false // device clock in the future
	}
	unit := strings.ToLower(strings.TrimSpace(a.Unit))
	tube := ""
	switch {
	case strings.Contains(unit, "sv"):
		unit = "usv"
	default:
		// "cpm" and odd legacy unit strings (e.g. "211") are treated as CPM.
		unit = fixedAssumedCP
		tube = "unspecified (LND 7317 calibration assumed)"
	}
	return database.RealtimeMeasurement{
		DeviceID:   fmt.Sprintf("api:%d", uid),
		Transport:  fixedTransport,
		DeviceName: name,
		Tube:       tube,
		Value:      *a.Value,
		Unit:       unit,
		Lat:        *a.Latitude,
		Lon:        *a.Longitude,
		MeasuredAt: ts.Unix(),
		FetchedAt:  ts.Unix(),
	}, true
}

func (m *fixedMirror) store(uid int64, name string, rows []apiMeasurement) (oldest int64, err error) {
	batch := make([]database.RealtimeMeasurement, 0, len(rows))
	oldest = 1<<62 - 1
	for _, a := range rows {
		r, ok := convertFixed(uid, name, a)
		if !ok {
			continue
		}
		if r.MeasuredAt < oldest {
			oldest = r.MeasuredAt
		}
		batch = append(batch, r)
	}
	return oldest, m.cfg.DB.InsertRealtimeMeasurements(batch, m.cfg.DBType)
}

func (m *fixedMirror) syncUser(ctx context.Context, uid int64) error {
	dev := fmt.Sprintf("api:%d", uid)
	var count, newest, oldestDB int64
	if err := m.cfg.DB.DB.QueryRowContext(ctx,
		`SELECT count(*), COALESCE(max(measured_at),0), COALESCE(min(measured_at),0) FROM realtime_measurements WHERE device_id=$1`,
		dev).Scan(&count, &newest, &oldestDB); err != nil {
		return err
	}
	name := m.userName(ctx, uid)

	// Incremental: newest pages until we reach rows already stored.
	for page := 1; newest > 0 && page <= 50; page++ {
		rows, err := m.fetchPage(ctx, uid, page)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		oldest, err := m.store(uid, name, rows)
		if err != nil {
			return err
		}
		if oldest <= newest {
			break
		}
		if oldest <= m.cutoff || len(rows) < fixedPageSize {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}

	// Backfill: history older than what we hold, down to the cutoff. The page
	// to resume from is estimated from the stored row count (overlap tolerated).
	if oldestDB != 0 && oldestDB <= m.cutoff {
		return nil
	}
	page := int(count)/fixedPageSize + 1
	if page > 1 {
		page--
	}
	total := 0
	for ; page <= 5000; page++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rows, err := m.fetchPage(ctx, uid, page)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		oldest, err := m.store(uid, name, rows)
		if err != nil {
			return err
		}
		total += len(rows)
		if oldest <= m.cutoff || len(rows) < fixedPageSize {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	m.cfg.Logf("[safecast-fixed] user %d (%s): backfilled %d rows", uid, name, total)
	return nil
}
