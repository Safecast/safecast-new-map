package tiles

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"
)

const (
	// DefaultWatchInterval is how often the background watcher probes for
	// external writes on a shared database.
	DefaultWatchInterval = 30 * time.Second

	// watcherProbeTimeout bounds metadata polls so a busy database never lets
	// background probes queue behind tile renders.
	watcherProbeTimeout = 5 * time.Second

	// maxSurgicalRowGap bounds how many newly inserted IDs the watcher inspects
	// for per-tile invalidation before falling back to a full cache clear.
	maxSurgicalRowGap = 500_000
)

// StartWatcher runs a lightweight background loop that keeps cached overview
// tiles fresh when external processes insert or delete rows in the shared
// database. It performs only O(1) metadata probes when idle and never
// backfills the table or wipes existing warm tiles on startup.
func (s *Service) StartWatcher(ctx context.Context, interval time.Duration) {
	if s == nil || s.agg == nil || s.agg.DB == nil || s.cache == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if interval <= 0 {
		interval = DefaultWatchInterval
	}
	go func() {
		// Delay the first tick briefly so initial page-load tiles get the
		// database connection pool uncontended.
		initTimer := time.NewTimer(3 * time.Second)
		select {
		case <-ctx.Done():
			initTimer.Stop()
			return
		case <-initTimer.C:
		}
		if err := s.SyncOnce(ctx); err != nil && ctx.Err() == nil {
			log.Printf("tiles: initial watermark sync: %v", err)
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.SyncOnce(ctx); err != nil && ctx.Err() == nil {
					log.Printf("tiles: watermark sync: %v", err)
				}
			}
		}
	}()
}

// SyncOnce checks the database watermark once and invalidates only the tiles
// affected by external inserts (or clears the cache on external deletes).
func (s *Service) SyncOnce(ctx context.Context) error {
	if s == nil || s.agg == nil || s.agg.DB == nil || s.cache == nil {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, watcherProbeTimeout)
	defer cancel()

	cur, err := s.readWatermark(probeCtx)
	if err != nil {
		return err
	}
	prev, hasPrev := s.cache.LoadWatermark()
	if !hasPrev {
		// Record the baseline without wiping existing warm disk tiles.
		return s.cache.SaveWatermark(cur)
	}
	if cur.MaxID == prev.MaxID && cur.Deletes == prev.Deletes && cur.Tracks == prev.Tracks {
		return nil
	}

	// Ignore n_tup_upd: live PostgreSQL servers run millions of metadata updates
	// (such as country backfill and has_spectrum flags) that do not change
	// overview dose colors or counts.
	deleted := cur.Deletes > prev.Deletes ||
		cur.MaxID < prev.MaxID ||
		cur.Tracks < prev.Tracks
	if deleted {
		if err := s.InvalidateAll(); err != nil {
			return err
		}
		return s.cache.SaveWatermark(cur)
	}

	if cur.MaxID > prev.MaxID {
		if cur.MaxID-prev.MaxID > maxSurgicalRowGap {
			if err := s.InvalidateAll(); err != nil {
				return err
			}
			return s.cache.SaveWatermark(cur)
		}
		touched, err := s.touchedTiles(ctx, prev.MaxID, cur.MaxID)
		if err != nil {
			return err
		}
		if len(touched) > 0 {
			if err := s.InvalidateTiles(touched); err != nil {
				return err
			}
		}
	}
	return s.cache.SaveWatermark(cur)
}

func (s *Service) readWatermark(ctx context.Context) (Watermark, error) {
	var w Watermark
	isPGX := strings.EqualFold(s.agg.DBType, "pgx")
	err := s.agg.DB.WithWebRead(ctx, func(jobCtx context.Context, conn *sql.DB) error {
		if err := conn.QueryRowContext(jobCtx, `SELECT COALESCE(MAX(id), 0) FROM markers`).Scan(&w.MaxID); err != nil {
			return fmt.Errorf("tiles: read max marker id: %w", err)
		}
		if isPGX {
			var dels int64
			err := conn.QueryRowContext(jobCtx,
				`SELECT COALESCE(n_tup_del, 0) FROM pg_stat_user_tables WHERE relname = 'markers'`,
			).Scan(&dels)
			if err == nil {
				w.Deletes = dels
				return nil
			}
		}
		// Fallback for non-PostgreSQL backends or restricted pg_stat access:
		// track deletions also remove their row from the small tracks table.
		var tracks int64
		if err := conn.QueryRowContext(jobCtx, `SELECT COUNT(*) FROM tracks`).Scan(&tracks); err == nil {
			w.Tracks = tracks
		}
		return nil
	})
	if err != nil {
		return Watermark{}, err
	}
	return w, nil
}

func (s *Service) touchedTiles(ctx context.Context, afterID, upToID int64) ([]TileID, error) {
	isPGX := strings.EqualFold(s.agg.DBType, "pgx")
	var out []TileID
	err := s.agg.DB.WithWebRead(ctx, func(jobCtx context.Context, conn *sql.DB) error {
		if isPGX {
			n := float64(uint(1) << uint(MaxOverviewZoom))
			q := fmt.Sprintf(`SELECT DISTINCT
  FLOOR(LEAST($3, GREATEST(0.0::float8, (lon + 180.0::float8) / 360.0::float8 * $4)))::int AS tx,
  FLOOR(LEAST($3, GREATEST(0.0::float8, %s * $4)))::int AS ty
FROM markers
WHERE id > $1 AND id <= $2 AND zoom = 0
  AND lat IS NOT NULL AND lon IS NOT NULL`, pgxWebYExpr)
			rows, err := conn.QueryContext(jobCtx, q, afterID, upToID, n-1, n)
			if err != nil {
				return fmt.Errorf("tiles: query touched tiles: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var tx, ty int
				if err := rows.Scan(&tx, &ty); err != nil {
					return fmt.Errorf("tiles: scan touched tile: %w", err)
				}
				out = append(out, TileID{Z: MaxOverviewZoom, X: tx, Y: ty})
			}
			return rows.Err()
		}

		rows, err := conn.QueryContext(jobCtx,
			`SELECT lat, lon FROM markers WHERE id > ? AND id <= ? AND zoom = 0 AND lat IS NOT NULL AND lon IS NOT NULL`,
			afterID, upToID,
		)
		if err != nil {
			return fmt.Errorf("tiles: query new marker coords: %w", err)
		}
		defer rows.Close()
		seen := map[TileID]struct{}{}
		for rows.Next() {
			var lat, lon float64
			if err := rows.Scan(&lat, &lon); err != nil {
				return fmt.Errorf("tiles: scan new marker coord: %w", err)
			}
			id, ok := TileAt(lat, lon, MaxOverviewZoom)
			if !ok {
				continue
			}
			if _, exists := seen[id]; !exists {
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
