package tiles

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"
)

// pgxPyramidMaxZoom is the finest zoom populated by a single-pass world
// Parallel Seq Scan on PostgreSQL. At z=6, one ~18s sequential scan replaces
// dozens of 30-45s continent GIST scans and populates all 0..6 tiles worldwide.
const pgxPyramidMaxZoom = 6

// PyramidZoom returns the maximum zoom covered by RenderPyramid for this
// backend, or -1 when per-tile queries should be used at every zoom.
func (a *Aggregate) PyramidZoom() int {
	if a == nil || !strings.EqualFold(a.DBType, "pgx") {
		return -1
	}
	return pgxPyramidMaxZoom
}

// RenderPyramid runs one PostgreSQL scan grouped at pgxPyramidMaxZoom cell
// resolution (2048x2048 global cells) and rolls the results up in memory to
// produce CellGrids for every zoom from pgxPyramidMaxZoom down to 0.
func (a *Aggregate) RenderPyramid(ctx context.Context, from, to int64, speed string) (map[TileID]*CellGrid, error) {
	if a == nil || a.DB == nil {
		return nil, fmt.Errorf("tiles: aggregate database is not configured")
	}
	if cleanSpeed(speed) == "none" {
		return RollupPyramid(nil, pgxPyramidMaxZoom), nil
	}

	start := time.Now()
	query, args, forceSeqScan := pyramidQueryPGX(pgxPyramidMaxZoom, from, to, speed)
	baseGrids := make(map[TileID]*CellGrid, 1024)
	maxCell := cellsPerAxis << uint(pgxPyramidMaxZoom)

	err := a.DB.WithWebRead(ctx, func(jobCtx context.Context, conn *sql.DB) error {
		tx, err := conn.BeginTx(jobCtx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return fmt.Errorf("tiles: begin pyramid tx: %w", err)
		}
		defer tx.Rollback()

		// Larger local work_mem keeps the 3-worker Parallel HashAggregate in
		// memory (Batches: 1) across all occupied z=6 cells worldwide.
		_, _ = tx.ExecContext(jobCtx, `SET LOCAL work_mem = '128MB'`)
		_, _ = tx.ExecContext(jobCtx, `SET LOCAL enable_sort = off`)
		if forceSeqScan {
			// A 3-worker Parallel Seq Scan reads the 39 GB heap sequentially
			// (~18s), whereas random index/bitmap scans over the whole table
			// time out at 45s.
			_, _ = tx.ExecContext(jobCtx, `SET LOCAL enable_indexscan = off`)
			_, _ = tx.ExecContext(jobCtx, `SET LOCAL enable_bitmapscan = off`)
		}

		rows, err := tx.QueryContext(jobCtx, query, args...)
		if err != nil {
			return fmt.Errorf("tiles: query pyramid: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var cx, cy, count int
			var dose float64
			if err := rows.Scan(&cx, &cy, &dose, &count); err != nil {
				return fmt.Errorf("tiles: scan pyramid cell: %w", err)
			}
			if cx < 0 || cy < 0 || cx >= maxCell || cy >= maxCell || count <= 0 {
				continue
			}
			id := TileID{Z: pgxPyramidMaxZoom, X: cx / cellsPerAxis, Y: cy / cellsPerAxis}
			g := baseGrids[id]
			if g == nil {
				g = NewCellGrid(32)
				baseGrids[id] = g
			}
			g.Set(cx%cellsPerAxis, cy%cellsPerAxis, dose, count)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("tiles: iterate pyramid: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	all := RollupPyramid(baseGrids, pgxPyramidMaxZoom)
	log.Printf("tiles: world pyramid z=0..%d speed=%s took=%s base_tiles=%d total_grids=%d",
		pgxPyramidMaxZoom, cleanSpeed(speed), time.Since(start).Round(time.Millisecond), len(baseGrids), len(all))
	return all, nil
}

// pyramidQueryPGX builds the single-pass global cell aggregation query for zoom z.
// forceSeqScan is true unless a narrow date window (<=7 days) or plane-only filter
// makes an index scan substantially cheaper than scanning the whole table.
func pyramidQueryPGX(z int, from, to int64, speed string) (query string, args []any, forceSeqScan bool) {
	cellsTotal := float64(uint(cellsPerAxis) << uint(z))
	cellsMax := cellsTotal - 1e-9
	args = []any{
		0,          // $1 zoom
		cellsMax,   // $2 max cell coord clamp
		cellsTotal, // $3 global cells per axis
	}
	ph := func() string {
		args = append(args, nil)
		return fmt.Sprintf("$%d", len(args))
	}

	q := fmt.Sprintf(`SELECT
  FLOOR(LEAST($2, GREATEST(0.0::float8, (lon + 180.0::float8) / 360.0::float8 * $3)))::int AS cx,
  FLOOR(LEAST($2, GREATEST(0.0::float8, %s * $3)))::int AS cy,
  MAX(doserate),
  COUNT(*)
FROM markers
WHERE zoom = $1
  AND doserate IS NOT NULL`, pgxWebYExpr)

	narrowDate := from > 0 && to > 0 && (to-from) <= 7*86400
	if from > 0 {
		p := ph()
		args[len(args)-1] = from
		if narrowDate {
			q += " AND date >= " + p
		} else {
			q += " AND (date + 0) >= " + p
		}
	}
	if to > 0 {
		p := ph()
		args[len(args)-1] = to
		if narrowDate {
			q += " AND date <= " + p
		} else {
			q += " AND (date + 0) <= " + p
		}
	}
	cleaned := cleanSpeed(speed)
	q = appendSpeed(q, cleaned, true, ph, &args)
	q += " GROUP BY 1, 2"
	forceSeqScan = !narrowDate && cleaned != "a"
	return q, args, forceSeqScan
}

// RollupPyramid rolls baseGrids at baseZoom upward to zoom 0 and ensures every
// non-empty parent at z=0..baseZoom-1 has all four of its z+1 children present
// (using empty CellGrids for ocean/unpopulated quadrants). That invariant lets
// surgical single-track invalidations refresh only the dirty branch without
// triggering a full world re-scan.
func RollupPyramid(baseGrids map[TileID]*CellGrid, baseZoom int) map[TileID]*CellGrid {
	out := make(map[TileID]*CellGrid, len(baseGrids)*3+16)
	level := make(map[TileID]*CellGrid, len(baseGrids))
	for id, g := range baseGrids {
		if id.Z == baseZoom && g != nil && !g.Empty() {
			level[id] = g
			out[id] = g
		}
	}

	emptyGrid := NewCellGrid(0)
	for z := baseZoom - 1; z >= 0; z-- {
		parents := make(map[TileID]struct{}, len(level))
		for id := range level {
			parents[TileID{Z: z, X: id.X >> 1, Y: id.Y >> 1}] = struct{}{}
		}
		nextLevel := make(map[TileID]*CellGrid, len(parents))
		for p := range parents {
			var children [4]*CellGrid
			for q := 0; q < 4; q++ {
				cid := TileID{Z: z + 1, X: p.X*2 + (q & 1), Y: p.Y*2 + (q >> 1)}
				cg := level[cid]
				if cg == nil {
					out[cid] = emptyGrid
				} else {
					children[q] = cg
				}
			}
			pg := RollupChildren(children)
			nextLevel[p] = pg
			out[p] = pg
		}
		level = nextLevel
	}

	// Always store 0/0/0 (even when completely empty) so DescendantEmpty can
	// short-circuit every z=1..13 tile for empty filters without querying DB.
	root := TileID{Z: 0, X: 0, Y: 0}
	if _, ok := out[root]; !ok {
		out[root] = emptyGrid
	}
	return out
}
