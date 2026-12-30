// Package airborne flags measurements taken high above the terrain, so the map's
// airplane filter can use real height instead of travel speed alone.
//
// A track can mix flights and ground travel, so each stretch is judged by its
// median height over a few minutes. markers.airborne is set only where that
// disagrees with the speed rule; NULL means "decide by speed" (including when
// no altitude was recorded).
package airborne

import (
	"context"
	"database/sql"
	"fmt"
	"image/png"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"
)

const (
	MinHeight  = 100.0 // median metres above ground that counts as flying
	peakHeight = 500.0 // and a flying stretch must get this high somewhere
	halfWindow = 150   // seconds either side of a point
	minSamples = 3     // altitude readings needed in a window
	PlaneSpeed = 55.56 // m/s, matches map.html and pkg/tiles
	zoom       = 11    // ~60 m per pixel
	tileURL    = "https://s3.amazonaws.com/elevation-tiles-prod/terrarium/%d/%d/%d.png"
	maxTiles   = 1024 // 128 MiB of cached terrain
	batchIDs   = 100000
	downloads  = 16 // tiles fetched at once

	// Above noTerrain a reading is in the air wherever it was taken, so no tile
	// is needed: highGround is taken as the ground there. This spares the
	// thousands of tiles under a long flight's cruise.
	noTerrain  = 7000.0
	highGround = 5500.0

	// GPS altitude can stay wrong from one loss of signal to the next; see distrust.
	shortGap   = 10     // seconds without a reading that count as lost signal
	longGap    = 120    // seconds after which altitude starts afresh
	jumpMetres = 100.0  // altitude change across a short gap that is not believed
	onGround   = 50.0   // metres from the terrain that count as on the ground
	sureFlight = 1000.0 // a stretch this high is a real flight and is kept
	trainSpeed = 100.0  // m/s; above any train (the Shinkansen reaches 89)
)

type key struct{ x, y int }

// Terrain looks up ground elevation from the public terrarium tiles.
type Terrain struct {
	mu     sync.Mutex
	tiles  map[key][]int16
	client http.Client
}

func NewTerrain() *Terrain {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = downloads
	return &Terrain{tiles: map[key][]int16{}, client: http.Client{Timeout: 30 * time.Second, Transport: tr}}
}

func locate(lat, lon float64) (key, int) {
	n := float64(int(1) << zoom)
	lat = math.Max(-85, math.Min(85, lat))
	x := (lon + 180) / 360 * n
	y := (1 - math.Asinh(math.Tan(lat*math.Pi/180))/math.Pi) / 2 * n
	x = math.Max(0, math.Min(n-1e-9, x))
	y = math.Max(0, math.Min(n-1e-9, y))
	k := key{int(x), int(y)}
	return k, int((y-float64(k.y))*256)*256 + int((x-float64(k.x))*256)
}

// Ground returns the surface elevation in metres; the sea floor counts as sea level.
func (t *Terrain) Ground(ctx context.Context, lat, lon float64) (float64, error) {
	k, i := locate(lat, lon)
	t.mu.Lock()
	defer t.mu.Unlock()
	tile, ok := t.tiles[k]
	if !ok {
		var err error
		if tile, err = t.fetchRetry(ctx, k); err != nil {
			return 0, err
		}
		t.store(k, tile)
	}
	return math.Max(0, float64(tile[i])), nil
}

// Load downloads, several at once, the tiles the given places still need. It
// only warms the cache: a tile that fails here is tried again by Ground.
func (t *Terrain) Load(ctx context.Context, places [][2]float64) {
	t.mu.Lock()
	want := map[key]bool{}
	for _, p := range places {
		if k, _ := locate(p[0], p[1]); t.tiles[k] == nil && len(want) < maxTiles {
			want[k] = true
		}
	}
	t.mu.Unlock()

	var wg sync.WaitGroup
	slots := make(chan struct{}, downloads)
	for k := range want {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			if tile, err := t.fetchRetry(ctx, k); err == nil {
				t.mu.Lock()
				t.store(k, tile)
				t.mu.Unlock()
			}
		}()
	}
	wg.Wait()
}

// store caches a tile; the caller holds t.mu.
func (t *Terrain) store(k key, tile []int16) {
	if len(t.tiles) >= maxTiles {
		for old := range t.tiles {
			delete(t.tiles, old)
			break
		}
	}
	t.tiles[k] = tile
}

// fetchRetry keeps one slow download from aborting a run that takes hours.
func (t *Terrain) fetchRetry(ctx context.Context, k key) (tile []int16, err error) {
	for attempt := 1; ; attempt++ {
		if tile, err = t.fetch(ctx, k); err == nil || attempt == 4 || ctx.Err() != nil {
			return tile, err
		}
		time.Sleep(time.Duration(attempt) * 2 * time.Second)
	}
}

func (t *Terrain) fetch(ctx context.Context, k key) ([]int16, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf(tileURL, zoom, k.x, k.y), nil)
	if err != nil {
		return nil, err
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("terrain tile %v: %s", k, resp.Status)
	}
	img, err := png.Decode(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("terrain tile %v: %w", k, err)
	}
	if b := img.Bounds(); b.Dx() != 256 || b.Dy() != 256 {
		return nil, fmt.Errorf("terrain tile %v: unexpected size %v", k, b)
	}
	out := make([]int16, 256*256)
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			r, g, _, _ := img.At(x, y).RGBA()
			out[y*256+x] = int16(int(r>>8)*256 + int(g>>8) - 32768)
		}
	}
	return out, nil
}

// Options narrows a classification run. With a BBox (minLat, minLon, maxLat,
// maxLon) the saved progress is neither read nor written.
type Options struct {
	BBox *[4]float64
	Logf func(string, ...any)
}

// Run classifies every track that gained markers since the previous run.
// Such a track is judged again as a whole, stretch by stretch.
func Run(ctx context.Context, db *sql.DB, t *Terrain, o Options) (changed int64, err error) {
	if _, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS airborne_progress (last_id BIGINT NOT NULL)`); err != nil {
		return 0, err
	}
	var last, max int64
	if o.BBox == nil {
		if err = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(last_id), 0) FROM airborne_progress`).Scan(&last); err != nil {
			return 0, err
		}
	}
	if err = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM markers`).Scan(&max); err != nil {
		return 0, err
	}
	done := map[string]bool{}
	for last < max {
		next := min(last+batchIDs, max)
		tracks, err := candidates(ctx, db, last, next, o.BBox)
		if err != nil {
			return changed, err
		}
		for _, id := range tracks {
			if done[id] {
				continue
			}
			done[id] = true
			n, err := classify(ctx, db, t, id)
			if err != nil {
				return changed, fmt.Errorf("track %s: %w", id, err)
			}
			changed += n
		}
		last = next
		if o.BBox == nil {
			if _, err := db.ExecContext(ctx, `WITH d AS (DELETE FROM airborne_progress) INSERT INTO airborne_progress VALUES ($1)`, last); err != nil {
				return changed, err
			}
		}
		if o.Logf != nil && (last%(100*batchIDs) == 0 || last == max) {
			o.Logf("airborne: id %d/%d, %d tracks checked, %d points flagged", last, max, len(done), changed)
		}
	}
	return changed, nil
}

// candidates lists the tracks whose class can differ from the speed rule: they
// have a fast point, or a point high enough to be in the air.
func candidates(ctx context.Context, db *sql.DB, from, to int64, bbox *[4]float64) ([]string, error) {
	// The "+ 0" keep the planner on the primary key; other indexes rescan the
	// whole table for every batch.
	q := `SELECT DISTINCT trackid FROM markers
WHERE id > $1 AND id <= $2 AND zoom + 0 = 0 AND trackid IS NOT NULL
  AND (speed >= $3 OR altitude > $4)`
	args := []any{from, to, PlaneSpeed, MinHeight}
	if bbox != nil {
		q += ` AND lat + 0 BETWEEN $5 AND $7 AND lon + 0 BETWEEN $6 AND $8`
		args = append(args, bbox[0], bbox[1], bbox[2], bbox[3])
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// flying judges each point from the median height of the readings within
// halfWindow seconds of it. dates must be ascending and heights holds NaN where
// no altitude was recorded. A nil result means there is too little to judge.
// A stretch in the air lasts until a point is judged to be on the ground; unless
// its median gets above peakHeight it is taken for altitude error, not flight.
func flying(dates []int64, heights []float64) []*bool {
	out := make([]*bool, len(dates))
	var window []float64
	from, to := 0, 0
	var run []int // points of the current stretch in the air
	highest := 0.0
	end := func() {
		if highest <= peakHeight {
			for _, i := range run {
				*out[i] = false
			}
		}
		run, highest = run[:0], 0
	}
	for i, date := range dates {
		for to < len(dates) && dates[to] <= date+halfWindow {
			to++
		}
		for dates[from] < date-halfWindow {
			from++
		}
		window = window[:0]
		for _, h := range heights[from:to] {
			if !math.IsNaN(h) {
				window = append(window, h)
			}
		}
		if len(window) < minSamples {
			continue
		}
		slices.Sort(window)
		median := window[len(window)/2]
		up := median > MinHeight
		out[i] = &up
		if up {
			run, highest = append(run, i), math.Max(highest, median)
		} else {
			end()
		}
	}
	end()
	return out
}

// distrust blanks the heights of stretches that a jump shows to be wrong: when
// altitude snaps by more than jumpMetres across a short gap and one side is on
// the ground, the other side is discarded, unless it is high enough to be a real
// flight. A stretch ends at a long gap or at such a jump. alts and heights hold
// NaN where there is no reading; heights is changed in place.
func distrust(dates []int64, alts, heights []float64) {
	type stretch struct {
		points []int
		top    float64
		bad    bool
	}
	cur := &stretch{top: math.Inf(-1)}
	all := []*stretch{cur}
	last := -1
	for i, h := range heights {
		if math.IsNaN(h) {
			continue
		}
		if last >= 0 {
			gap := dates[i] - dates[last]
			jump := gap > shortGap && gap <= longGap && math.Abs(alts[i]-alts[last]) > jumpMetres
			if jump || gap > longGap {
				next := &stretch{top: math.Inf(-1)}
				if jump {
					before, after := math.Abs(heights[last]), math.Abs(h)
					if after <= onGround && before > onGround {
						cur.bad = true
					} else if before <= onGround && after > onGround {
						next.bad = true
					}
				}
				cur = next
				all = append(all, cur)
			}
		}
		cur.points = append(cur.points, i)
		cur.top = math.Max(cur.top, h)
		last = i
	}
	for _, st := range all {
		if st.bad && st.top < sureFlight {
			for _, i := range st.points {
				heights[i] = math.NaN()
			}
		}
	}
}

// inheritGround settles fast points that could not be judged, as in a tunnel:
// if the nearest judged point of the track is on the ground and the speed is one
// a train can reach, the point is on the ground too. Everything else is left to
// the speed rule.
func inheritGround(dates []int64, speeds []float64, up []*bool) {
	var judged []int
	for i := range up {
		if up[i] != nil {
			judged = append(judged, i)
		}
	}
	if len(judged) == 0 {
		return
	}
	ground := false
	next := 0
	for i := range up {
		for next < len(judged) && judged[next] < i {
			next++
		}
		if up[i] != nil || speeds[i] < PlaneSpeed || speeds[i] >= trainSpeed {
			continue
		}
		var near int
		switch {
		case next == 0:
			near = judged[0]
		case next == len(judged):
			near = judged[next-1]
		default:
			near = judged[next-1]
			if dates[judged[next]]-dates[i] < dates[i]-dates[near] {
				near = judged[next]
			}
		}
		// A value set here is on the ground, so reading it again changes nothing.
		if !*up[near] {
			up[i] = &ground
		}
	}
}

// classify judges one track and stores the flag where it disagrees with speed.
func classify(ctx context.Context, db *sql.DB, t *Terrain, track string) (int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, date, lat, lon, altitude, speed, airborne FROM markers
WHERE trackid = $1 AND zoom = 0 AND (speed IS NULL OR speed >= 0)
ORDER BY date, id`, track)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var (
		ids, dates   []int64
		lats, lons   []float64
		alts, speeds []sql.NullFloat64
		stored       []sql.NullBool
		heights      []float64
	)
	for rows.Next() {
		var (
			id, date   int64
			lat, lon   float64
			alt, speed sql.NullFloat64
			flag       sql.NullBool
		)
		if err := rows.Scan(&id, &date, &lat, &lon, &alt, &speed, &flag); err != nil {
			return 0, err
		}
		ids, dates = append(ids, id), append(dates, date)
		lats, lons = append(lats, lat), append(lons, lon)
		alts, speeds = append(alts, alt), append(speeds, speed)
		stored = append(stored, flag)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var places [][2]float64
	for i := range ids {
		if alts[i].Valid && alts[i].Float64 <= noTerrain {
			places = append(places, [2]float64{lats[i], lons[i]})
		}
	}
	t.Load(ctx, places)

	var readings []float64
	for i := range ids {
		h, reading := math.NaN(), math.NaN()
		if alts[i].Valid {
			reading = alts[i].Float64
			ground := highGround
			if reading <= noTerrain {
				var err error
				if ground, err = t.Ground(ctx, lats[i], lons[i]); err != nil {
					return 0, err
				}
			}
			h = alts[i].Float64 - ground
		}
		heights, readings = append(heights, h), append(readings, reading)
	}
	distrust(dates, readings, heights)

	// Collect only the rows that change, grouped by their new value.
	var plane, ground, unset []int64
	judgement := flying(dates, heights)
	velocity := make([]float64, len(speeds))
	for i, v := range speeds {
		velocity[i] = v.Float64
	}
	inheritGround(dates, velocity, judgement)
	for i, up := range judgement {
		if up != nil && *up == (speeds[i].Float64 >= PlaneSpeed) {
			up = nil // speed already gives the same answer
		}
		switch {
		case up == nil && stored[i].Valid:
			unset = append(unset, ids[i])
		case up != nil && (!stored[i].Valid || stored[i].Bool != *up):
			if *up {
				plane = append(plane, ids[i])
			} else {
				ground = append(ground, ids[i])
			}
		}
	}
	var changed int64
	for _, c := range []struct {
		value any
		ids   []int64
	}{{true, plane}, {false, ground}, {nil, unset}} {
		if len(c.ids) == 0 {
			continue
		}
		res, err := db.ExecContext(ctx, `UPDATE markers SET airborne = $1 WHERE id = ANY($2)`, c.value, c.ids)
		if err != nil {
			return changed, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return changed, err
		}
		changed += n
	}
	return changed, nil
}
