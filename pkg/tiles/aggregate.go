package tiles

import (
	"context"
	"database/sql"
	"fmt"
	"image/color"
	"math"
	"strings"
	"sync"
	"time"

	"safecast-new-map/pkg/database"
)

const (
	spanCacheTTL     = 60 * time.Second
	spanCacheMaxSize = 256
)

type spanCacheEntry struct {
	span    DateSpan
	expires time.Time
}

// Aggregate reduces the measurements in each Web Mercator cell to one value
// and paints that cell. The color is the reduced dose. The opacity is how
// many measurements fell in the cell, on a logarithmic scale, so a single
// reading does not look like a survey of the whole cell. Opacity is density,
// not a confidence interval. A cell with no measurement stays transparent.
type Aggregate struct {
	DB     *database.Database
	DBType string

	spanMu    sync.Mutex
	spanCache map[string]spanCacheEntry
}

// Name is the URL path segment for this processor.
func (a *Aggregate) Name() string { return "aggregate" }

// ContentType is the media type Render returns.
func (a *Aggregate) ContentType() string { return "image/png" }

// Version participates in the cache key. Bump it when the painted image changes
// so a cached stamp from an older renderer is not reused.
func (a *Aggregate) Version() string { return "4" }

// Render aggregates the tile into a 32x32 CellGrid and encodes a paletted PNG.
func (a *Aggregate) Render(ctx context.Context, req Request) (Result, error) {
	grid, err := a.RenderGrid(ctx, req)
	if err != nil {
		return Result{}, err
	}
	body, err := a.EncodeGrid(grid)
	if err != nil {
		return Result{}, err
	}
	return Result{Body: body, ContentType: a.ContentType()}, nil
}

// RenderGrid computes the compact 32x32 CellGrid for req. On PostgreSQL (pgx)
// it pushes spatial filtering (PostGIS GIST) and cell GROUP BY into SQL so at
// most 1,024 rows cross the wire. Other backends keep portable SQL + Go Bin.
func (a *Aggregate) RenderGrid(ctx context.Context, req Request) (*CellGrid, error) {
	if a == nil || a.DB == nil {
		return nil, fmt.Errorf("tiles: aggregate database is not configured")
	}
	bounds, ok := TileBounds(req.Tile)
	if !ok {
		return nil, fmt.Errorf("tiles: tile %d/%d/%d is outside the XYZ grid", req.Tile.Z, req.Tile.X, req.Tile.Y)
	}
	if cleanSpeed(req.Speed) == "none" {
		return NewCellGrid(0), nil
	}
	if strings.EqualFold(a.DBType, "pgx") {
		return a.loadGridPGX(ctx, req.Tile, bounds, req.From, req.To, req.Speed)
	}
	points, err := a.Load(ctx, bounds, req.From, req.To, req.Speed)
	if err != nil {
		return nil, err
	}
	return CellGridFromGrid(Bin(points, req.Tile)), nil
}

// EncodeGrid paints g into a paletted PNG.
func (a *Aggregate) EncodeGrid(g *CellGrid) ([]byte, error) {
	return EncodeCellGridPNG(g)
}

// ResetSpanCache drops cached viewport date spans after data changes.
func (a *Aggregate) ResetSpanCache() {
	if a == nil {
		return
	}
	a.spanMu.Lock()
	a.spanCache = nil
	a.spanMu.Unlock()
}

// Point is the narrow row the aggregate needs. The full marker payload stays
// in the database and is still available through the existing marker APIs.
type Point struct {
	ID          int64
	Lat         float64
	Lon         float64
	Dose        float64
	Date        int64
	TrackID     string
	HasSpectrum bool
}

// CellPixels is the screen width of one aggregation cell.
// It divides TileSize, so a cell lies on the global Web Mercator pixel grid
// and is never split by a tile edge. The geographic size is CellPixels
// world-pixels at that zoom, which halves each time the user zooms in.
const CellPixels = 8

const cellsPerAxis = TileSize / CellPixels

// Cell is one aggregation cell. Dose is the reduced value (the maximum for
// the default reducer). Count is the number of measurements and is what
// the painter turns into opacity. Tracks and Winner feed the click probe.
type Cell struct {
	Occupied bool
	Dose     float64
	Winner   Point
	Count    int
	Tracks   int
	Latest   int64
	reduce   Reducer
	trackIDs map[string]struct{}
}

// Reducer combines the points in one cell into the dose that is drawn.
// Count stays outside the reducer so a later mean or median can replace
// the maximum without changing the density scale.
type Reducer interface {
	Observe(Point)
	Dose() float64
	Winner() Point
}

type maxReducer struct {
	set    bool
	dose   float64
	winner Point
}

func newReducer() Reducer { return &maxReducer{} }

func (r *maxReducer) Observe(p Point) {
	if !r.set || hotter(p, r.winner) {
		r.set = true
		r.dose = p.Dose
		r.winner = p
	}
}

func (r *maxReducer) Dose() float64 { return r.dose }

func (r *maxReducer) Winner() Point { return r.winner }

func (c *Cell) observe(p Point) {
	if c.reduce == nil {
		c.reduce = newReducer()
	}
	c.reduce.Observe(p)
	c.Dose = c.reduce.Dose()
	c.Winner = c.reduce.Winner()
	c.Occupied = true
	c.Count++
	if c.trackIDs == nil {
		c.trackIDs = map[string]struct{}{}
	}
	if p.TrackID != "" {
		c.trackIDs[p.TrackID] = struct{}{}
	}
	c.Tracks = len(c.trackIDs)
	if p.Date > c.Latest {
		c.Latest = p.Date
	}
}

// Grid is the aggregation of one tile. Cells are indexed in global Web
// Mercator order, not by the viewport that requested the tile.
type Grid struct {
	Zoom    int
	OriginX int
	OriginY int
	Cells   [cellsPerAxis * cellsPerAxis]Cell
}

// CellIndex is the global cell that contains the point at zoom z.
// The same point returns the same index for every tile and every pan.
func CellIndex(lat, lon float64, z int) (x, y int, ok bool) {
	wx, wy, ok := worldPixel(lat, lon, z)
	if !ok {
		return 0, 0, false
	}
	return int(wx) / CellPixels, int(wy) / CellPixels, true
}

func worldPixel(lat, lon float64, z int) (x, y float64, ok bool) {
	if z < 0 || z > 22 || lat < -webMercatorLimit || lat > webMercatorLimit || lon < -180 || lon > 180 {
		return 0, 0, false
	}
	n := float64(uint(TileSize) << uint(z))
	x = (lon + 180) / 360 * n
	y = webY(lat) * n
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	if x >= n {
		x = n - 1
	}
	if y >= n {
		y = n - 1
	}
	return x, y, true
}

// At returns the cell in this tile for a global cell index.
func (g Grid) At(cx, cy int) (Cell, bool) {
	lx := cx - g.OriginX
	ly := cy - g.OriginY
	if lx < 0 || ly < 0 || lx >= cellsPerAxis || ly >= cellsPerAxis {
		return Cell{}, false
	}
	return g.Cells[ly*cellsPerAxis+lx], true
}

// Bin assigns each point to the global cell that contains it and reduces
// that cell. Points that belong to a neighboring tile are skipped, so a
// shared edge is owned by exactly one tile.
func Bin(points []Point, id TileID) Grid {
	g := Grid{
		Zoom:    id.Z,
		OriginX: id.X * cellsPerAxis,
		OriginY: id.Y * cellsPerAxis,
	}
	for _, p := range points {
		cx, cy, ok := CellIndex(p.Lat, p.Lon, id.Z)
		if !ok {
			continue
		}
		lx := cx - g.OriginX
		ly := cy - g.OriginY
		if lx < 0 || ly < 0 || lx >= cellsPerAxis || ly >= cellsPerAxis {
			continue
		}
		g.Cells[ly*cellsPerAxis+lx].observe(p)
	}
	return g
}

func hotter(p, prev Point) bool {
	if p.Dose != prev.Dose {
		return p.Dose > prev.Dose
	}
	if p.Date != prev.Date {
		return p.Date > prev.Date
	}
	return p.ID < prev.ID
}

// ProbeHit is the raw measurement a click resolves to.
type ProbeHit struct {
	Found       bool    `json:"found"`
	ID          int64   `json:"id,omitempty"`
	DoseRate    float64 `json:"doseRate,omitempty"`
	Date        int64   `json:"date,omitempty"`
	TrackID     string  `json:"trackID,omitempty"`
	HasSpectrum bool    `json:"hasSpectrum,omitempty"`
	Lat         float64 `json:"lat,omitempty"`
	Lon         float64 `json:"lon,omitempty"`
	Count       int     `json:"count,omitempty"`
	Tracks      int     `json:"tracks,omitempty"`
	Latest      int64   `json:"latest,omitempty"`
}

// CellBounds returns the geographic rectangle covered by global cell (cx, cy) at zoom z.
func CellBounds(cx, cy, z int) (Bounds, bool) {
	if z < 0 || z > 22 {
		return Bounds{}, false
	}
	maxCells := cellsPerAxis << uint(z)
	if cx < 0 || cy < 0 || cx >= maxCells || cy >= maxCells {
		return Bounds{}, false
	}
	n := float64(uint(TileSize) << uint(z))
	west := float64(cx*CellPixels)/n*360 - 180
	east := float64((cx+1)*CellPixels)/n*360 - 180
	north := latFromWebY(float64(cy*CellPixels) / n)
	south := latFromWebY(float64((cy+1)*CellPixels) / n)
	return Bounds{MinLat: south, MaxLat: north, MinLon: west, MaxLon: east}, true
}

// sqlWebY mirrors the single-evaluation Web Mercator SQL expression used on
// PostgreSQL so unit tests can assert parity with webY across all latitudes.
func sqlWebY(lat float64) float64 {
	if lat > webMercatorLimit {
		lat = webMercatorLimit
	}
	if lat < -webMercatorLimit {
		lat = -webMercatorLimit
	}
	return 0.5 - math.Log(math.Tan(0.7853981633974483+lat*0.008726646259971648))*0.15915494309189535
}

// Probe returns the winning raw point in the aggregation cell that contains lat, lon.
// speed uses the same bands as the map checkboxes; see Request.Speed.
func (a *Aggregate) Probe(ctx context.Context, lat, lon float64, z int, from, to int64, speed string) (ProbeHit, error) {
	id, ok := TileAt(lat, lon, z)
	if !ok {
		return ProbeHit{}, fmt.Errorf("tiles: probe location is outside the map")
	}
	cx, cy, ok := CellIndex(lat, lon, id.Z)
	if !ok {
		return ProbeHit{}, nil
	}
	cellBounds, ok := CellBounds(cx, cy, id.Z)
	if !ok {
		return ProbeHit{}, fmt.Errorf("tiles: probe cell is invalid")
	}
	if cleanSpeed(speed) == "none" {
		return ProbeHit{}, nil
	}
	// Expand by ~0.1 mm so points right on a Web Mercator cell edge are never
	// lost to float round-trip; exact CellIndex filtering still owns the boundary.
	const eps = 1e-9
	padded := Bounds{
		MinLat: math.Max(-90, cellBounds.MinLat-eps),
		MaxLat: math.Min(90, cellBounds.MaxLat+eps),
		MinLon: math.Max(-180, cellBounds.MinLon-eps),
		MaxLon: math.Min(180, cellBounds.MaxLon+eps),
	}
	if strings.EqualFold(a.DBType, "pgx") {
		return a.probePGX(ctx, id.Z, cx, cy, padded, from, to, speed)
	}
	points, err := a.Load(ctx, padded, from, to, speed)
	if err != nil {
		return ProbeHit{}, err
	}
	grid := Bin(points, id)
	cell, ok := grid.At(cx, cy)
	if !ok || !cell.Occupied {
		return ProbeHit{}, nil
	}
	return ProbeHit{
		Found:       true,
		ID:          cell.Winner.ID,
		DoseRate:    cell.Winner.Dose,
		Date:        cell.Winner.Date,
		TrackID:     cell.Winner.TrackID,
		HasSpectrum: cell.Winner.HasSpectrum,
		Lat:         cell.Winner.Lat,
		Lon:         cell.Winner.Lon,
		Count:       cell.Count,
		Tracks:      cell.Tracks,
		Latest:      cell.Latest,
	}, nil
}

// DateSpan is the earliest and latest stored measurement inside bounds.
// Live sensors use a negative speed and are excluded, which is the same
// set the map's date slider measures while it is drawing markers.
type DateSpan struct {
	Min int64 `json:"min"`
	Max int64 `json:"max"`
	OK  bool  `json:"ok"`
}

func spanCacheKey(b Bounds) string {
	return fmt.Sprintf("%.2f:%.2f:%.2f:%.2f", b.MinLat, b.MinLon, b.MaxLat, b.MaxLon)
}

// wideDateSpanAreaDeg2 is the bounding-box area (in square degrees) above which
// PostgreSQL uses the 0.3 ms GIST-EXISTS + idx_markers_zoom_date fast path
// instead of scanning millions of heap rows across a continent just to position
// the date slider. Roughly corresponds to zoom <= 8.
const wideDateSpanAreaDeg2 = 4.0

func wideViewport(b Bounds) bool {
	return (b.MaxLat-b.MinLat)*(b.MaxLon-b.MinLon) > wideDateSpanAreaDeg2
}

// DateSpan returns the date slider range for a viewport. It ignores any
// date the user has already picked: on the marker map that range is taken
// from every stored measurement in view, and the chosen filter is applied
// afterwards.
func (a *Aggregate) DateSpan(ctx context.Context, bounds Bounds) (DateSpan, error) {
	if a == nil || a.DB == nil {
		return DateSpan{}, fmt.Errorf("tiles: aggregate database is not configured")
	}
	key := spanCacheKey(bounds)
	now := time.Now()
	a.spanMu.Lock()
	if entry, ok := a.spanCache[key]; ok && now.Before(entry.expires) {
		a.spanMu.Unlock()
		return entry.span, nil
	}
	a.spanMu.Unlock()

	var span DateSpan
	if strings.EqualFold(a.DBType, "pgx") && wideViewport(bounds) {
		query, args := dateSpanWidePGXQuery(bounds)
		err := a.DB.WithWebRead(ctx, func(jobCtx context.Context, conn *sql.DB) error {
			var exists bool
			var min, max sql.NullInt64
			if err := conn.QueryRowContext(jobCtx, query, args...).Scan(&exists, &min, &max); err != nil {
				return fmt.Errorf("tiles: date span: %w", err)
			}
			if exists && min.Valid && max.Valid {
				span.Min = min.Int64
				span.Max = max.Int64
				span.OK = true
			}
			return nil
		})
		if err != nil {
			return DateSpan{}, err
		}
	} else {
		query, args := dateSpanQuery(a.DBType, bounds)
		err := a.DB.WithWebRead(ctx, func(jobCtx context.Context, conn *sql.DB) error {
			var min, max sql.NullInt64
			if err := conn.QueryRowContext(jobCtx, query, args...).Scan(&min, &max); err != nil {
				return fmt.Errorf("tiles: date span: %w", err)
			}
			if min.Valid && max.Valid {
				span.Min = min.Int64
				span.Max = max.Int64
				span.OK = true
			}
			return nil
		})
		if err != nil {
			return DateSpan{}, err
		}
	}

	a.spanMu.Lock()
	if a.spanCache == nil || len(a.spanCache) >= spanCacheMaxSize {
		a.spanCache = make(map[string]spanCacheEntry, 32)
	}
	a.spanCache[key] = spanCacheEntry{span: span, expires: time.Now().Add(spanCacheTTL)}
	a.spanMu.Unlock()
	return span, nil
}

// pgxWebYExpr computes Web Mercator normalized Y in [0, 1] with a single TAN/LN
// per row using explicit float8 constants so PostgreSQL avoids per-row numeric
// coercions. Matches webY(lat) in xyz.go to float64 precision.
const pgxWebYExpr = `(0.5::float8 - LN(TAN(0.7853981633974483::float8 + LEAST(85.0511287798066::float8, GREATEST(-85.0511287798066::float8, lat)) * 0.008726646259971648::float8)) * 0.15915494309189535::float8)`

// loadGridPGX pushes spatial lookup (PostGIS GIST) and 32x32 cell aggregation
// into PostgreSQL so at most 1,024 rows cross the wire per tile.
// It runs inside a read-only transaction with higher local work_mem and
// enable_sort=off so dense PostGIS bitmaps stay exact (avoiding lossy heap-page
// rechecks) and GROUP BY always uses a small in-memory HashAggregate instead of
// spilling an external disk sort when row estimates are low.
func (a *Aggregate) loadGridPGX(ctx context.Context, id TileID, bounds Bounds, from, to int64, speed string) (*CellGrid, error) {
	query, args := gridQueryPGX(id, bounds, from, to, speed)
	grid := NewCellGrid(64)
	err := a.DB.WithWebRead(ctx, func(jobCtx context.Context, conn *sql.DB) error {
		tx, err := conn.BeginTx(jobCtx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return fmt.Errorf("tiles: begin grid tx: %w", err)
		}
		defer tx.Rollback()

		// Best-effort per-transaction planner tuning; both GUCs are USERSET in
		// PostgreSQL and reset automatically on rollback/commit.
		_, _ = tx.ExecContext(jobCtx, `SET LOCAL work_mem = '64MB'`)
		_, _ = tx.ExecContext(jobCtx, `SET LOCAL enable_sort = off`)

		rows, err := tx.QueryContext(jobCtx, query, args...)
		if err != nil {
			return fmt.Errorf("tiles: query grid: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var lx, ly, count int
			var dose float64
			if err := rows.Scan(&lx, &ly, &dose, &count); err != nil {
				return fmt.Errorf("tiles: scan grid cell: %w", err)
			}
			// Skip boundary points that belong to an adjacent tile.
			if lx < 0 || ly < 0 || lx >= cellsPerAxis || ly >= cellsPerAxis || count <= 0 {
				continue
			}
			grid.Set(lx, ly, dose, count)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("tiles: iterate grid: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return grid, nil
}

// appendDateFilterPGX adds optional date bounds for PostGIS spatial queries.
// Wrapping date as (date + 0) keeps PostgreSQL from planning a catastrophic
// BitmapAnd(idx_markers_geom_gist, idx_markers_date) across tens of millions
// of index entries under wide or generic-plan date ranges, while still allowing
// idx_markers_date on narrow (<=7 day) continent-scale queries.
func appendDateFilterPGX(q string, z int, from, to int64, ph func() string, args *[]any) string {
	allowDateIndex := z <= 4 && from > 0 && to > 0 && (to-from) <= 7*86400
	col := "(date + 0)"
	if allowDateIndex {
		col = "date"
	}
	if from > 0 {
		p := ph()
		(*args)[len(*args)-1] = from
		q += " AND " + col + " >= " + p
	}
	if to > 0 {
		p := ph()
		(*args)[len(*args)-1] = to
		q += " AND " + col + " <= " + p
	}
	return q
}

func gridQueryPGX(id TileID, b Bounds, from, to int64, speed string) (string, []any) {
	// Multiply directly into global cell coordinates (cellsTotal = 32 << z)
	// so PostgreSQL avoids an extra integer division per row.
	cellsTotal := float64(uint(cellsPerAxis) << uint(id.Z))
	cellsMax := cellsTotal - 1e-9
	originX := id.X * cellsPerAxis
	originY := id.Y * cellsPerAxis

	args := []any{
		0,          // $1 zoom
		b.MinLon,   // $2 minLon
		b.MinLat,   // $3 minLat
		b.MaxLon,   // $4 maxLon
		b.MaxLat,   // $5 maxLat
		cellsMax,   // $6 max cell coord clamp
		cellsTotal, // $7 global cells per axis
		originX,    // $8 tile origin cell X
		originY,    // $9 tile origin cell Y
	}
	ph := func() string {
		args = append(args, nil)
		return fmt.Sprintf("$%d", len(args))
	}

	// Use ONLY geom && ST_MakeEnvelope(...) for spatial filtering — adding
	// lat/lon range predicates alongside geom && causes PostgreSQL to plan a
	// costly BitmapAnd across both idx_markers_geom_gist and idx_markers_zoom_bounds.
	// PostGIS float4 bbox rounds outward, and Go skips any out-of-tile (lx, ly).
	q := fmt.Sprintf(`SELECT
  FLOOR(LEAST($6, GREATEST(0.0::float8, (lon + 180.0::float8) / 360.0::float8 * $7)))::int - $8 AS lx,
  FLOOR(LEAST($6, GREATEST(0.0::float8, %s * $7)))::int - $9 AS ly,
  MAX(doserate),
  COUNT(*)
FROM markers
WHERE zoom = $1
  AND geom && ST_MakeEnvelope($2, $3, $4, $5, 4326)
  AND doserate IS NOT NULL`, pgxWebYExpr)

	q = appendDateFilterPGX(q, id.Z, from, to, ph, &args)
	q = appendSpeed(q, cleanSpeed(speed), true, ph, &args)
	q += " GROUP BY 1, 2"
	return q, args
}

func (a *Aggregate) probePGX(ctx context.Context, z, cx, cy int, b Bounds, from, to int64, speed string) (ProbeHit, error) {
	winnerQ, statsQ, args := probeQueriesPGX(z, cx, cy, b, from, to, speed)
	var hit ProbeHit
	err := a.DB.WithWebRead(ctx, func(jobCtx context.Context, conn *sql.DB) error {
		var has any
		err := conn.QueryRowContext(jobCtx, winnerQ, args...).Scan(
			&hit.ID, &hit.Lat, &hit.Lon, &hit.DoseRate, &hit.Date, &hit.TrackID, &has,
		)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return fmt.Errorf("tiles: probe winner: %w", err)
		}
		hit.Found = true
		hit.HasSpectrum = asBool(has)
		var count, tracks int
		var latest sql.NullInt64
		if err := conn.QueryRowContext(jobCtx, statsQ, args...).Scan(&count, &tracks, &latest); err != nil {
			return fmt.Errorf("tiles: probe stats: %w", err)
		}
		hit.Count = count
		hit.Tracks = tracks
		if latest.Valid {
			hit.Latest = latest.Int64
		}
		return nil
	})
	if err != nil {
		return ProbeHit{}, err
	}
	return hit, nil
}

func probeQueriesPGX(z, cx, cy int, b Bounds, from, to int64, speed string) (winnerQ, statsQ string, args []any) {
	cellsTotal := float64(uint(cellsPerAxis) << uint(z))
	cellsMax := cellsTotal - 1e-9
	args = []any{
		0,          // $1 zoom
		b.MinLon,   // $2 minLon
		b.MinLat,   // $3 minLat
		b.MaxLon,   // $4 maxLon
		b.MaxLat,   // $5 maxLat
		cellsMax,   // $6 max cell coord clamp
		cellsTotal, // $7 global cells per axis
		cx,         // $8 global cell X
		cy,         // $9 global cell Y
	}
	ph := func() string {
		args = append(args, nil)
		return fmt.Sprintf("$%d", len(args))
	}
	where := fmt.Sprintf(`WHERE zoom = $1
  AND geom && ST_MakeEnvelope($2, $3, $4, $5, 4326)
  AND doserate IS NOT NULL
  AND FLOOR(LEAST($6, GREATEST(0.0::float8, (lon + 180.0::float8) / 360.0::float8 * $7)))::int = $8
  AND FLOOR(LEAST($6, GREATEST(0.0::float8, %s * $7)))::int = $9`, pgxWebYExpr)
	where = appendDateFilterPGX(where, z, from, to, ph, &args)
	where = appendSpeed(where, cleanSpeed(speed), true, ph, &args)
	winnerQ = `SELECT id, lat, lon, doserate, date, COALESCE(trackid, ''), COALESCE(has_spectrum, FALSE) FROM markers ` +
		where + ` ORDER BY doserate DESC, date DESC, id ASC LIMIT 1`
	statsQ = `SELECT COUNT(*), COUNT(DISTINCT NULLIF(trackid, '')), MAX(date) FROM markers ` + where
	return winnerQ, statsQ, args
}

// Load reads zoom=0 points inside bounds through the web-read lane.
// On PostgreSQL it uses the PostGIS GIST spatial index; on other engines it
// uses the (zoom, lat, lon) btree. Date bounds and the speed band are optional.
func (a *Aggregate) Load(ctx context.Context, bounds Bounds, from, to int64, speed string) ([]Point, error) {
	query, args := pointQuery(a.DBType, bounds, from, to, speed)
	var points []Point
	err := a.DB.WithWebRead(ctx, func(jobCtx context.Context, conn *sql.DB) error {
		rows, err := conn.QueryContext(jobCtx, query, args...)
		if err != nil {
			return fmt.Errorf("tiles: query points: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var p Point
			var has any
			if err := rows.Scan(&p.ID, &p.Lat, &p.Lon, &p.Dose, &p.Date, &p.TrackID, &has); err != nil {
				return fmt.Errorf("tiles: scan point: %w", err)
			}
			p.HasSpectrum = asBool(has)
			points = append(points, p)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("tiles: iterate points: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return points, nil
}

func pointQuery(dbType string, b Bounds, from, to int64, speed string) (string, []any) {
	pgx := strings.EqualFold(dbType, "pgx")
	dose, track, spectrum := "doseRate", "trackID", "COALESCE(has_spectrum, 0)"
	if pgx {
		dose, track, spectrum = "doserate", "trackid", "COALESCE(has_spectrum, FALSE)"
	} else if strings.EqualFold(dbType, "duckdb") {
		spectrum = "COALESCE(has_spectrum, FALSE)"
	}
	var args []any
	ph := func() string {
		args = append(args, nil)
		if pgx {
			return fmt.Sprintf("$%d", len(args))
		}
		return "?"
	}
	var q string
	if pgx {
		zoom, minLon, minLat, maxLon, maxLat := ph(), ph(), ph(), ph(), ph()
		args[0] = 0
		args[1] = b.MinLon
		args[2] = b.MinLat
		args[3] = b.MaxLon
		args[4] = b.MaxLat
		q = fmt.Sprintf(`SELECT id, lat, lon, %s, date, COALESCE(%s, ''), %s
FROM markers
WHERE zoom = %s AND geom && ST_MakeEnvelope(%s, %s, %s, %s, 4326)`,
			dose, track, spectrum, zoom, minLon, minLat, maxLon, maxLat)
	} else {
		zoom := ph()
		minLat, maxLat, minLon, maxLon := ph(), ph(), ph(), ph()
		args[0] = 0
		args[1] = b.MinLat
		args[2] = b.MaxLat
		args[3] = b.MinLon
		args[4] = b.MaxLon
		q = fmt.Sprintf(`SELECT id, lat, lon, %s, date, COALESCE(%s, ''), %s
FROM markers
WHERE zoom = %s AND lat BETWEEN %s AND %s AND lon BETWEEN %s AND %s`,
			dose, track, spectrum, zoom, minLat, maxLat, minLon, maxLon)
	}
	if pgx {
		q = appendDateFilterPGX(q, 13, from, to, ph, &args)
	} else {
		if from > 0 {
			p := ph()
			args[len(args)-1] = from
			q += " AND date >= " + p
		}
		if to > 0 {
			p := ph()
			args[len(args)-1] = to
			q += " AND date <= " + p
		}
	}
	q = appendSpeed(q, cleanSpeed(speed), pgx, ph, &args)
	return q, args
}

// dateSpanWidePGXQuery answers DateSpan for large viewports in <1 ms by
// checking whether any qualifying point exists in the viewport via the GIST
// index and reading global min/max dates from idx_markers_zoom_date.
func dateSpanWidePGXQuery(b Bounds) (string, []any) {
	args := []any{b.MinLon, b.MinLat, b.MaxLon, b.MaxLat}
	q := `SELECT
  EXISTS (
    SELECT 1 FROM markers
    WHERE zoom = 0
      AND geom && ST_MakeEnvelope($1, $2, $3, $4, 4326)
      AND date IS NOT NULL AND (speed >= 0 OR speed IS NULL)
  ),
  (SELECT date FROM markers WHERE zoom = 0 AND date IS NOT NULL AND (speed >= 0 OR speed IS NULL) ORDER BY date ASC LIMIT 1),
  (SELECT date FROM markers WHERE zoom = 0 AND date IS NOT NULL AND (speed >= 0 OR speed IS NULL) ORDER BY date DESC LIMIT 1)`
	return q, args
}

// dateSpanQuery matches the rows observeMarkerDateRange accepts: zoom 0,
// inside the viewport, with a date, and not a live sensor.
func dateSpanQuery(dbType string, b Bounds) (string, []any) {
	if strings.EqualFold(dbType, "pgx") {
		args := []any{0, b.MinLon, b.MinLat, b.MaxLon, b.MaxLat}
		q := `SELECT MIN(date), MAX(date) FROM markers
WHERE zoom = $1 AND geom && ST_MakeEnvelope($2, $3, $4, $5, 4326)
AND date IS NOT NULL AND (speed >= 0 OR speed IS NULL)`
		return q, args
	}
	args := []any{0, b.MinLat, b.MaxLat, b.MinLon, b.MaxLon}
	q := `SELECT MIN(date), MAX(date) FROM markers
WHERE zoom = ? AND lat BETWEEN ? AND ? AND lon BETWEEN ? AND ?
AND date IS NOT NULL AND (speed >= 0 OR speed IS NULL)`
	return q, args
}

// Speeds match shouldDisplayBySpeed in map.html. The column is metres per second.
const (
	speedWalkMax  = 1.94  // 7 km/h
	speedPlaneMin = 55.56 // 200 km/h
)

// appendSpeed keeps the rows the map's speed checkboxes would draw, merging
// contiguous bands so the planner evaluates a single range instead of nested
// COALESCE OR clauses. A missing speed counts as walking; negative speeds are
// realtime sensors and stay excluded. On PostgreSQL, non-plane range clauses
// wrap speed as (speed + 0.0) to avoid BitmapAnd with idx_markers_speed.
func appendSpeed(q, token string, pgx bool, ph func() string, args *[]any) string {
	speedCol := "speed"
	if pgx {
		speedCol = "(speed + 0.0::float8)"
	}
	switch token {
	case "all":
		return q
	case "none":
		return q + " AND 0 = 1"
	case "acw":
		return q + " AND (speed >= 0 OR speed IS NULL)"
	}

	// markers.airborne overrides the speed rule where set (see pkg/airborne).
	const ground = "(airborne IS NULL OR airborne = FALSE)"
	bind := func(v float64) string {
		p := ph()
		(*args)[len(*args)-1] = v
		return p
	}
	plane := func() string {
		return fmt.Sprintf("(airborne = TRUE OR (airborne IS NULL AND speed >= %s))", bind(speedPlaneMin))
	}
	slow := func() string {
		return fmt.Sprintf("(airborne = FALSE OR (airborne IS NULL AND (speed < %s OR speed IS NULL)))", bind(speedPlaneMin))
	}
	walk := func() string {
		return fmt.Sprintf("((speed >= 0 AND speed < %s) OR speed IS NULL) AND %s", bind(speedWalkMax), ground)
	}

	switch token {
	case "cw":
		return q + " AND (speed >= 0 OR speed IS NULL) AND " + slow()
	case "ac":
		return q + fmt.Sprintf(" AND (%s >= %s OR airborne = TRUE)", speedCol, bind(speedWalkMax))
	case "w":
		return q + " AND " + walk()
	case "c":
		lo := bind(speedWalkMax)
		return q + fmt.Sprintf(" AND %s >= %s AND %s", speedCol, lo, slow())
	case "a":
		return q + " AND " + plane()
	case "aw":
		w := walk()
		return q + " AND ((" + w + ") OR " + plane() + ")"
	default:
		return q + " AND 0 = 1"
	}
}

func asBool(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case int64:
		return t != 0
	case int:
		return t != 0
	case []byte:
		s := string(t)
		return s == "1" || s == "t" || s == "true"
	case string:
		return t == "1" || t == "t" || t == "true"
	default:
		return false
	}
}

// alphaCountCap is the observation count at which a cell becomes fully opaque.
// Counts beyond it do not get darker, so a dense road cannot use up the scale.
const alphaCountCap = 32

// alphaSingle is the opacity of a cell that contains one measurement.
// It stays well below opaque: one reading is not a survey of the cell.
const alphaSingle = 64

// alphaForCount maps an observation count to an opacity in 0..255.
// Zero stays invisible. From one observation up to alphaCountCap the scale
// is logarithmic. The result is density, not a confidence interval.
func alphaForCount(n int) uint8 {
	if n <= 0 {
		return 0
	}
	if n >= alphaCountCap {
		return 255
	}
	t := math.Log(float64(n)) / math.Log(float64(alphaCountCap))
	a := float64(alphaSingle) + (255-float64(alphaSingle))*t
	return uint8(math.Round(a))
}

// quantizeAlpha collapses opacity onto 16-step palette entries so a tile
// with many doses still fits in a 256-color PNG.
func quantizeAlpha(a uint8) uint8 {
	if a == 0 {
		return 0
	}
	const step = 16
	q := (int(a) + step/2) / step * step
	if q > 255 {
		q = 255
	}
	if q == 0 {
		q = step
	}
	return uint8(q)
}

// EncodePNG paints each occupied cell as one solid square. Empty cells stay
// fully transparent. Color comes from the reduced dose and opacity from the
// observation count; the two are not mixed.
func EncodePNG(g Grid) ([]byte, error) {
	return EncodeCellGridPNG(CellGridFromGrid(g))
}

func nearest(pal color.Palette, r, g, b, a uint8) uint8 {
	best := uint8(1)
	bestD := 1 << 30
	for i := 1; i < len(pal); i++ {
		cr, cg, cb, ca := pal[i].RGBA()
		dr := int(cr>>8) - int(r)
		dg := int(cg>>8) - int(g)
		db := int(cb>>8) - int(b)
		da := int(ca>>8) - int(a)
		d := dr*dr + dg*dg + db*db + da*da
		if d < bestD {
			bestD = d
			best = uint8(i)
		}
	}
	return best
}
