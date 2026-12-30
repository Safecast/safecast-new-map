package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Historical (bGeigie / upload) collections for the OGC API - Features endpoint.
//
//	measurements  individual readings from the markers table (Point)
//	tracks        one feature per track from track_statistics (LineString)
//
// Extra (non-core) filters accepted on /items, used by the QGIS plugin:
//
//	datetime   OGC instant or interval: 2024-01-01, 2024-01-01/2024-06-30, ../2024-06-30
//	track_id   comma-separated track IDs
//	user       uploader username (substring, case-insensitive). Never matches e-mail.
//	detector   detector name (substring, case-insensitive)
//	min_value, max_value   dose-rate bounds in µSv/h
//	max_speed  m/s; drop readings at/above it and split track lines where the
//	           jump between consecutive points implies that speed. 55.56 m/s
//	           (200 km/h) is the web map's airplane threshold.
//
// Points with a coordinate of exactly 0 are always dropped: these are GPS
// glitches where the receiver lost one axis (e.g. lat=0, lon=140.02).
//	geometry   tracks only: "line" (default; simplified MultiLineString, split at
//	           >5 km recording gaps) or "bbox"
//
// Measurements page with an opaque keyset cursor (after=<marker id>) instead of
// offset: offset paging over 134M rows gets slower every page.

const (
	ogcMeasurementsCollID = "measurements"
	ogcTracksCollID       = "tracks"
	ogcTracksDefaultLimit = 100
	ogcTracksMaxLimit     = 1000
	ogcMaxTrackIDs        = 200
	ogcGapMeters          = 5000 // split track lines at recording gaps longer than this
)

// ogcHistoryFilter holds the parsed filters shared by measurements and tracks.
type ogcHistoryFilter struct {
	hasBBox                        bool
	minLon, minLat, maxLon, maxLat float64
	from, to                       *time.Time // inclusive bounds
	trackIDs                       []string
	user                           string
	detector                       string
	minValue, maxValue             *float64
	maxSpeed                       *float64 // m/s
}

// parseOGCDatetimeBound parses one side of an OGC datetime value. ".." or ""
// means open. Date-only values are accepted; endOfDay widens an end bound to
// the last second of that day.
func parseOGCDatetimeBound(s string, endOfDay bool) (*time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == ".." {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return &t, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		if endOfDay {
			t = t.Add(24*time.Hour - time.Second)
		}
		return &t, nil
	}
	return nil, fmt.Errorf("invalid datetime %q (use RFC3339 or YYYY-MM-DD)", s)
}

// parseOGCDatetime parses an OGC API datetime parameter (instant or interval).
func parseOGCDatetime(s string) (from, to *time.Time, err error) {
	if s == "" {
		return nil, nil, nil
	}
	if start, end, ok := strings.Cut(s, "/"); ok {
		if from, err = parseOGCDatetimeBound(start, false); err != nil {
			return nil, nil, err
		}
		if to, err = parseOGCDatetimeBound(end, true); err != nil {
			return nil, nil, err
		}
		if from != nil && to != nil && to.Before(*from) {
			return nil, nil, fmt.Errorf("datetime interval end is before start")
		}
		return from, to, nil
	}
	// Single instant: a date-only value means that whole day.
	if from, err = parseOGCDatetimeBound(s, false); err != nil {
		return nil, nil, err
	}
	if to, err = parseOGCDatetimeBound(s, true); err != nil {
		return nil, nil, err
	}
	return from, to, nil
}

func parseOptFloat(q url.Values, key string) (*float64, error) {
	s := q.Get(key)
	if s == "" {
		return nil, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid %s", key)
	}
	return &v, nil
}

// parseOGCHistoryFilter reads the shared filters. bbox has already been parsed
// by the caller (hasBBox reports whether the client sent one).
func parseOGCHistoryFilter(q url.Values, hasBBox bool, minLon, minLat, maxLon, maxLat float64) (ogcHistoryFilter, error) {
	f := ogcHistoryFilter{
		hasBBox: hasBBox,
		minLon:  minLon, minLat: minLat, maxLon: maxLon, maxLat: maxLat,
		user:     strings.TrimSpace(q.Get("user")),
		detector: strings.TrimSpace(q.Get("detector")),
	}
	var err error
	if f.from, f.to, err = parseOGCDatetime(q.Get("datetime")); err != nil {
		return f, err
	}
	if s := q.Get("track_id"); s != "" {
		for _, id := range strings.Split(s, ",") {
			if id = strings.TrimSpace(id); id != "" {
				f.trackIDs = append(f.trackIDs, id)
			}
		}
		if len(f.trackIDs) > ogcMaxTrackIDs {
			return f, fmt.Errorf("at most %d track_id values", ogcMaxTrackIDs)
		}
	}
	if f.minValue, err = parseOptFloat(q, "min_value"); err != nil {
		return f, err
	}
	if f.maxValue, err = parseOptFloat(q, "max_value"); err != nil {
		return f, err
	}
	if f.maxSpeed, err = parseOptFloat(q, "max_speed"); err != nil {
		return f, err
	}
	if f.maxSpeed != nil && *f.maxSpeed <= 0 {
		return f, fmt.Errorf("max_speed must be positive")
	}
	return f, nil
}

// passthroughParams lists the filter params copied into "next" links.
var ogcPassthroughParams = []string{"bbox", "datetime", "track_id", "user", "detector", "min_value", "max_value", "max_speed", "geometry"}

func ogcNextLink(base, id string, q url.Values, set map[string]string) string {
	v := url.Values{}
	for _, k := range ogcPassthroughParams {
		if s := q.Get(k); s != "" {
			v.Set(k, s)
		}
	}
	for k, s := range set {
		v.Set(k, s)
	}
	return base + "/collections/" + id + "/items?" + v.Encode()
}

// sqlArgs is a tiny helper for building numbered Postgres placeholders.
type sqlArgs struct{ vals []any }

func (a *sqlArgs) add(v any) string {
	a.vals = append(a.vals, v)
	return "$" + strconv.Itoa(len(a.vals))
}

// userTrackSubquery matches tracks whose upload belongs to the given user.
// Only usernames are matched — never e-mail addresses.
func userTrackSubquery(a *sqlArgs, user string) string {
	p := a.add("%" + user + "%")
	return `SELECT u.track_id FROM uploads u
		LEFT JOIN users usr ON u.internal_user_id = usr.id::text
		WHERE u.username ILIKE ` + p + ` OR usr.username ILIKE ` + p
}

// ogcMeasurementFeatures returns up to limit markers with id > after, ordered
// by id, plus the last id returned (for the next cursor).
func ogcMeasurementFeatures(ctx context.Context, f ogcHistoryFilter, after int64, limit int) ([]map[string]any, int64, error) {
	a := &sqlArgs{}
	where := []string{"m.id > " + a.add(after), ogcNotNullIsland("m")}
	if f.hasBBox {
		where = append(where, fmt.Sprintf("m.geom && ST_MakeEnvelope(%s, %s, %s, %s, 4326)",
			a.add(f.minLon), a.add(f.minLat), a.add(f.maxLon), a.add(f.maxLat)))
	}
	if f.from != nil {
		where = append(where, "m.date >= "+a.add(f.from.Unix()))
	}
	if f.to != nil {
		where = append(where, "m.date <= "+a.add(f.to.Unix()))
	}
	if len(f.trackIDs) > 0 {
		where = append(where, "m.trackid = ANY("+a.add(f.trackIDs)+")")
	}
	if f.user != "" {
		where = append(where, "m.trackid IN ("+userTrackSubquery(a, f.user)+")")
	}
	if f.detector != "" {
		where = append(where, "m.detector ILIKE "+a.add("%"+f.detector+"%"))
	}
	if f.minValue != nil {
		where = append(where, "m.doserate >= "+a.add(*f.minValue))
	}
	if f.maxValue != nil {
		where = append(where, "m.doserate <= "+a.add(*f.maxValue))
	}
	if f.maxSpeed != nil {
		where = append(where, "(m.airborne = FALSE OR (m.airborne IS NULL AND (m.speed IS NULL OR m.speed < "+a.add(*f.maxSpeed)+")))")
	}

	// The page is materialized before the uploader lookup: with a per-row
	// LATERAL join, a bad bbox row estimate made Postgres run the lookup for
	// every match (150k+) before applying LIMIT.
	query := `
		WITH page AS MATERIALIZED (
			SELECT m.id, m.doserate, m.countrate, to_timestamp(m.date) AS captured_at,
				m.lat, m.lon, m.trackid, m.detector, m.device_id, m.altitude, m.speed,
				m.has_spectrum
			FROM markers m
			WHERE ` + strings.Join(where, " AND ") + `
			ORDER BY m.id
			LIMIT ` + a.add(limit) + `
		), ` + ogcUploaderCTE + `
		SELECT page.*, up.uploader
		FROM page LEFT JOIN up ON up.track_id = page.trackid
		ORDER BY page.id`

	rows, err := queryRows(ctx, query, a.vals...)
	if err != nil {
		return nil, 0, fmt.Errorf("error querying measurements: %w", err)
	}

	var lastID int64
	features := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		id, _ := toInt64(r["id"])
		lastID = id
		lat, latOK := toFloat(r["lat"])
		lon, lonOK := toFloat(r["lon"])
		if !latOK || !lonOK {
			continue
		}
		features = append(features, map[string]any{
			"type":     "Feature",
			"id":       id,
			"geometry": map[string]any{"type": "Point", "coordinates": []float64{lon, lat}},
			"properties": map[string]any{
				"value":        r["doserate"],
				"unit":         "µSv/h",
				"cpm":          r["countrate"],
				"captured_at":  r["captured_at"],
				"track_id":     r["trackid"],
				"detector":     r["detector"],
				"device_id":    r["device_id"],
				"altitude":     r["altitude"],
				"speed":        r["speed"],
				"has_spectrum": r["has_spectrum"],
				"uploader":     r["uploader"],
			},
		})
	}
	return features, lastID, nil
}

// ogcTrackFeatures returns one feature per track from the track_statistics
// materialized view (refreshed periodically, so very new uploads may lag).
func ogcTrackFeatures(ctx context.Context, f ogcHistoryFilter, lineGeom bool, limit, offset int) ([]map[string]any, int, error) {
	a := &sqlArgs{}
	where := []string{"ts.marker_count > 0"}
	if f.hasBBox {
		where = append(where, fmt.Sprintf("ts.max_lon >= %s AND ts.min_lon <= %s AND ts.max_lat >= %s AND ts.min_lat <= %s",
			a.add(f.minLon), a.add(f.maxLon), a.add(f.minLat), a.add(f.maxLat)))
	}
	if f.from != nil {
		where = append(where, "ts.last_date >= "+a.add(f.from.Unix()))
	}
	if f.to != nil {
		where = append(where, "ts.first_date <= "+a.add(f.to.Unix()))
	}
	if len(f.trackIDs) > 0 {
		where = append(where, "ts.trackid = ANY("+a.add(f.trackIDs)+")")
	}
	if f.user != "" {
		where = append(where, "ts.trackid IN ("+userTrackSubquery(a, f.user)+")")
	}
	if f.detector != "" {
		where = append(where, "ts.detector ILIKE "+a.add("%"+f.detector+"%"))
	}
	if f.minValue != nil {
		where = append(where, "ts.max_doserate >= "+a.add(*f.minValue))
	}
	if f.maxValue != nil {
		where = append(where, "ts.max_doserate <= "+a.add(*f.maxValue))
	}
	whereSQL := strings.Join(where, " AND ")

	matched := 0
	if row, err := queryRow(ctx, "SELECT COUNT(*) AS total FROM track_statistics ts WHERE "+whereSQL, a.vals...); err == nil {
		if n, ok := toInt64(row["total"]); ok {
			matched = int(n)
		}
	}

	geomSQL := `ST_AsGeoJSON(ST_MakeEnvelope(ts.min_lon, ts.min_lat, ts.max_lon, ts.max_lat, 4326), 6)`
	if lineGeom {
		// Line parts are split wherever consecutive points are more than
		// ogcGapMeters apart (recording gaps: device off, train/flight not
		// logged). With max_speed, fast readings are dropped and parts are
		// also split where the implied speed between points reaches it
		// (flights where the device logged little/no speed).
		brk := "ST_DistanceSphere(mk.geom, LAG(mk.geom) OVER w) > " + strconv.Itoa(ogcGapMeters)
		speedFilter := ""
		if f.maxSpeed != nil {
			ms := a.add(*f.maxSpeed)
			brk += ` OR ST_DistanceSphere(mk.geom, LAG(mk.geom) OVER w)
									/ GREATEST(mk.date - LAG(mk.date) OVER w, 1) >= ` + ms
			speedFilter = " AND (mk.airborne = FALSE OR (mk.airborne IS NULL AND (mk.speed IS NULL OR mk.speed < " + ms + ")))"
		}
		geomSQL = `(SELECT ST_AsGeoJSON(ST_Multi(ST_Simplify(ST_Collect(part), 0.0002)), 6)
			FROM (
				SELECT ST_MakeLine(geom ORDER BY date, id) AS part
				FROM (
					SELECT geom, date, id, SUM(brk) OVER (ORDER BY date, id) AS seg
					FROM (
						SELECT mk.geom, mk.date, mk.id,
							CASE WHEN LAG(mk.geom) OVER w IS NOT NULL AND (` + brk + `)
							THEN 1 ELSE 0 END AS brk
						FROM markers mk
						WHERE mk.trackid = ts.trackid AND ` + ogcNotNullIsland("mk") + speedFilter + `
						WINDOW w AS (ORDER BY mk.date, mk.id)
					) pts
				) segs
				GROUP BY seg
				HAVING COUNT(*) > 1
			) parts)`
	}

	query := `
		WITH page AS MATERIALIZED (
			SELECT ts.trackid, ts.marker_count, ts.spectra_count, ts.first_date, ts.last_date,
				ts.min_lon, ts.min_lat, ts.max_lon, ts.max_lat,
				ts.avg_doserate, ts.max_doserate, ts.detector
			FROM track_statistics ts
			WHERE ` + whereSQL + `
			ORDER BY ts.last_date DESC NULLS LAST, ts.trackid
			LIMIT ` + a.add(limit) + ` OFFSET ` + a.add(offset) + `
		), ` + ogcUploaderCTE + `
		SELECT ts.trackid, ts.marker_count, ts.spectra_count,
			to_timestamp(ts.first_date) AS start_time, to_timestamp(ts.last_date) AS end_time,
			ts.avg_doserate, ts.max_doserate, ts.detector, up.uploader, up.filename,
			` + geomSQL + ` AS geom_json
		FROM page ts LEFT JOIN up ON up.track_id = ts.trackid
		ORDER BY ts.last_date DESC NULLS LAST, ts.trackid`

	rows, err := queryRows(ctx, query, a.vals...)
	if err != nil {
		return nil, matched, fmt.Errorf("error querying tracks: %w", err)
	}

	features := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		var geom any
		switch g := r["geom_json"].(type) {
		case string:
			if g != "" {
				geom = rawJSON(g)
			}
		case []byte:
			if len(g) > 0 {
				geom = rawJSON(g)
			}
		}
		trackID := fmt.Sprintf("%v", r["trackid"])
		features = append(features, map[string]any{
			"type":     "Feature",
			"id":       trackID,
			"geometry": geom,
			"properties": map[string]any{
				"track_id":      trackID,
				"uploader":      r["uploader"],
				"filename":      r["filename"],
				"detector":      r["detector"],
				"start_time":    r["start_time"],
				"end_time":      r["end_time"],
				"marker_count":  r["marker_count"],
				"spectra_count": r["spectra_count"],
				"avg_value":     r["avg_doserate"],
				"max_value":     r["max_doserate"],
				"unit":          "µSv/h",
				"url":           "https://simplemap.safecast.org/trackid/" + url.PathEscape(trackID),
			},
		})
	}
	return features, matched, nil
}

// ogcUploaderCTE resolves uploader username (never e-mail) and filename once
// per distinct track in the materialized "page" CTE.
const ogcUploaderCTE = `up AS (
			SELECT DISTINCT ON (u.track_id) u.track_id,
				COALESCE(NULLIF(usr.username, ''), u.username) AS uploader, u.filename
			FROM uploads u
			LEFT JOIN users usr ON u.internal_user_id = usr.id::text
			WHERE u.track_id IN (SELECT DISTINCT trackid FROM page)
			ORDER BY u.track_id, u.id
		)`

// ogcNotNullIsland excludes GPS glitches with a coordinate of exactly 0.
func ogcNotNullIsland(alias string) string {
	return alias + ".lat <> 0 AND " + alias + ".lon <> 0"
}

// rawJSON embeds pre-encoded JSON (from ST_AsGeoJSON) without re-encoding.
type rawJSON string

func (r rawJSON) MarshalJSON() ([]byte, error) { return []byte(r), nil }

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int32:
		return int64(n), true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	}
	return 0, false
}

// ogcHistoryItems serves /items for the measurements and tracks collections.
func (h *RESTHandler) ogcHistoryItems(w http.ResponseWriter, r *http.Request, id string,
	hasBBox bool, minLon, minLat, maxLon, maxLat float64, limit, offset int) {
	q := r.URL.Query()
	f, err := parseOGCHistoryFilter(q, hasBBox, minLon, minLat, maxLon, maxLat)
	if err != nil {
		ogcWriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	base := ogcBaseURL(r) + ogcBase
	links := []ogcLink{
		{Href: base + "/collections/" + id + "/items", Rel: "self", Type: "application/geo+json"},
		{Href: base + "/collections/" + id, Rel: "collection", Type: "application/json"},
	}
	body := map[string]any{"type": "FeatureCollection"}

	var features []map[string]any
	if id == ogcMeasurementsCollID {
		var after int64
		if s := q.Get("after"); s != "" {
			if after, err = strconv.ParseInt(s, 10, 64); err != nil || after < 0 {
				ogcWriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid after"})
				return
			}
		}
		var lastID int64
		features, lastID, err = ogcMeasurementFeatures(r.Context(), f, after, limit)
		if err != nil {
			ogcWriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		// numberMatched is omitted: an exact COUNT over the markers table is too costly.
		if len(features) == limit {
			links = append(links, ogcLink{Rel: "next", Type: "application/geo+json",
				Href: ogcNextLink(base, id, q, map[string]string{"limit": strconv.Itoa(limit), "after": strconv.FormatInt(lastID, 10)})})
		}
	} else {
		if q.Get("limit") == "" {
			limit = ogcTracksDefaultLimit
		}
		if limit > ogcTracksMaxLimit {
			limit = ogcTracksMaxLimit
		}
		geom := q.Get("geometry")
		if geom != "" && geom != "line" && geom != "bbox" {
			ogcWriteJSON(w, http.StatusBadRequest, map[string]string{"error": "geometry must be line or bbox"})
			return
		}
		var matched int
		features, matched, err = ogcTrackFeatures(r.Context(), f, geom != "bbox", limit, offset)
		if err != nil {
			ogcWriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		body["numberMatched"] = matched
		if offset+len(features) < matched {
			links = append(links, ogcLink{Rel: "next", Type: "application/geo+json",
				Href: ogcNextLink(base, id, q, map[string]string{"limit": strconv.Itoa(limit), "offset": strconv.Itoa(offset + limit)})})
		}
	}

	body["features"] = features
	body["numberReturned"] = len(features)
	body["links"] = links
	w.Header().Set("Content-Type", "application/geo+json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	_ = json.NewEncoder(w).Encode(body)
}
