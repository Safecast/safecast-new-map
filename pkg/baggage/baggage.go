// Package baggage flags the readings an airport X-ray scanner leaves in a log.
//
// A bGeigie reports the counts of the last 60 seconds. A pulse of a second or so,
// as from a luggage scanner, therefore shows as a block: the value jumps from
// background in one step, stays level for about a minute and drops again. A real
// source cannot look like that, because walking or driving up to it fills the
// window gradually. Flagged markers keep their values; markers.xray only says
// what they most likely are.
package baggage

import (
	"context"
	"database/sql"
	"math"
	"slices"
)

const (
	factor    = 5.0  // times background a reading must reach to count as high
	excess    = 0.5  // and µSv/h above it
	level     = 0.10 // how much the readings of a level stretch may differ
	minSpan   = 40   // the longest level stretch lasts about the 60 s window
	maxSpan   = 75
	minPoints = 4
	maxHigh   = 140  // seconds; two bags in a row stack into two levels
	stepTime  = 25   // seconds from the level stretch to background
	stepDown  = 0.25 // share of the rise above background still left there
	jump      = 0.45 // share of the rise that one sample of the step covers
	sample    = 10   // seconds; the longest interval that counts as one sample
	window    = 600  // seconds either side used for background
	minDose   = 0.5  // µSv/h; tracks without such a reading are not examined
	batchIDs  = 100000
)

// Detect returns which readings belong to a scanner block. dates are ascending
// Unix seconds, doses µSv/h.
func Detect(dates []int64, doses []float64) []bool {
	out := make([]bool, len(dates))
	for i := 0; i < len(dates); {
		if doses[i] < minDose {
			i++
			continue
		}
		base := background(dates, doses, i)
		limit := math.Max(factor*base, base+excess)
		if doses[i] < limit {
			i++
			continue
		}
		j := i
		for j+1 < len(dates) && doses[j+1] >= limit && dates[j+1]-dates[j] <= stepTime {
			j++
		}
		if isBlock(dates, doses, i, j, base) {
			for k := i; k <= j; k++ {
				out[k] = true
			}
		}
		i = j + 1
	}
	return out
}

// isBlock tests the high episode i..j.
func isBlock(dates []int64, doses []float64, i, j int, base float64) bool {
	if dates[j]-dates[i] > maxHigh {
		return false
	}
	// The level stretches of the episode: where the first starts, where the
	// last ends and how long the longest is.
	first, last, longest := -1, -1, int64(0)
	for a := i; a <= j; a++ {
		b := a
		lo, hi := doses[a], doses[a]
		for b < j {
			l, h := math.Min(lo, doses[b+1]), math.Max(hi, doses[b+1])
			if h-l > level*h {
				break
			}
			lo, hi, b = l, h, b+1
		}
		if b-a+1 < minPoints {
			continue
		}
		if first < 0 {
			first = a
		}
		last = max(last, b)
		longest = max(longest, dates[b]-dates[a])
	}
	if first < 0 || longest < minSpan || longest > maxSpan {
		return false
	}
	// Right beside the level stretches the reading must be back near
	// background, and get there in a jump. This is what rules out a real source:
	// the 60 s window lets its value change only gradually. Where the log starts,
	// ends or pauses there is nothing to see, which proves nothing either way,
	// but one side has to show the step.
	stepped := func(edge, dir int) (present, down bool) {
		rise, jumped := doses[edge]-base, false
		for k := edge + dir; k >= 0 && k < len(dates); k += dir {
			if d := dates[k] - dates[edge]; d > stepTime || d < -stepTime {
				break
			}
			present = true
			if near := k - dir; math.Abs(float64(dates[near]-dates[k])) <= sample && doses[near]-doses[k] >= jump*rise {
				jumped = true
			}
			if jumped && doses[k]-base <= stepDown*rise {
				return true, true
			}
		}
		return present, false
	}
	before, sharpBefore := stepped(first, -1)
	after, sharpAfter := stepped(last, 1)
	if (before && !sharpBefore) || (after && !sharpAfter) {
		return false
	}
	return before || after
}

// background is the median reading around point i.
func background(dates []int64, doses []float64, i int) float64 {
	from, _ := slices.BinarySearch(dates, dates[i]-window)
	to, _ := slices.BinarySearch(dates, dates[i]+window+1)
	near := slices.Clone(doses[from:to])
	slices.Sort(near)
	return near[len(near)/2]
}

// Run examines every track that gained high readings since the previous run.
func Run(ctx context.Context, db *sql.DB, logf func(string, ...any)) (changed int64, err error) {
	if _, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS baggage_progress (last_id BIGINT NOT NULL)`); err != nil {
		return 0, err
	}
	var last, max int64
	if err = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(last_id), 0) FROM baggage_progress`).Scan(&last); err != nil {
		return 0, err
	}
	if err = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM markers`).Scan(&max); err != nil {
		return 0, err
	}
	done := map[string]bool{}
	for last < max {
		next := min(last+batchIDs, max)
		tracks, err := candidates(ctx, db, last, next)
		if err != nil {
			return changed, err
		}
		for _, id := range tracks {
			if done[id] {
				continue
			}
			done[id] = true
			n, err := classify(ctx, db, id)
			if err != nil {
				return changed, err
			}
			changed += n
		}
		last = next
		if _, err := db.ExecContext(ctx, `WITH d AS (DELETE FROM baggage_progress) INSERT INTO baggage_progress VALUES ($1)`, last); err != nil {
			return changed, err
		}
		if logf != nil && (last%(100*batchIDs) == 0 || last == max) {
			logf("baggage: id %d/%d, %d tracks checked, %d points changed", last, max, len(done), changed)
		}
	}
	return changed, nil
}

func candidates(ctx context.Context, db *sql.DB, from, to int64) ([]string, error) {
	// "+ 0" keeps the planner on the primary key.
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT trackid FROM markers
WHERE id > $1 AND id <= $2 AND zoom + 0 = 0 AND trackid IS NOT NULL AND doserate >= $3`, from, to, minDose)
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

// classify judges one track, each detector on its own, and updates the flags
// that changed.
func classify(ctx context.Context, db *sql.DB, track string) (int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, date, doserate, COALESCE(detector, ''), COALESCE(xray, false) FROM markers
WHERE trackid = $1 AND zoom = 0 AND date IS NOT NULL AND doserate IS NOT NULL AND (speed IS NULL OR speed >= 0)
ORDER BY 4, date, id`, track)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var (
		ids, dates []int64
		doses      []float64
		stored     []bool
		set, unset []int64
		detector   string
		judge      = func() {
			for i, is := range Detect(dates, doses) {
				if is && !stored[i] {
					set = append(set, ids[i])
				} else if !is && stored[i] {
					unset = append(unset, ids[i])
				}
			}
			ids, dates, doses, stored = ids[:0], dates[:0], doses[:0], stored[:0]
		}
	)
	for rows.Next() {
		var (
			id, date int64
			dose     float64
			det      string
			flag     bool
		)
		if err := rows.Scan(&id, &date, &dose, &det, &flag); err != nil {
			return 0, err
		}
		if det != detector {
			judge()
			detector = det
		}
		ids, dates = append(ids, id), append(dates, date)
		doses, stored = append(doses, dose), append(stored, flag)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	judge()

	var changed int64
	for _, c := range []struct {
		value any
		ids   []int64
	}{{true, set}, {nil, unset}} {
		if len(c.ids) == 0 {
			continue
		}
		res, err := db.ExecContext(ctx, `UPDATE markers SET xray = $1 WHERE id = ANY($2)`, c.value, c.ids)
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
