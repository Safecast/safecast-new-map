package tiles

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"safecast-new-map/pkg/database"
)

// tileCacheControl lets browsers reuse a tile briefly while checking ETag
// frequently so external database writes appear promptly.
const tileCacheControl = "public, max-age=10, must-revalidate"

// active is the service uploads and deletions invalidate. The map process sets it once.
var (
	activeMu sync.RWMutex
	active   *Service
)

// Use selects the service InvalidateBounds and TrackBounds talk to.
func Use(s *Service) {
	activeMu.Lock()
	active = s
	activeMu.Unlock()
}

// InvalidateBounds drops overview tiles that meet b on the active service.
// A process that has not called Use does nothing, so tests and tools stay quiet.
func InvalidateBounds(b Bounds) error {
	activeMu.RLock()
	s := active
	activeMu.RUnlock()
	if s == nil {
		return nil
	}
	return s.InvalidateBounds(b)
}

// TrackBounds returns the geographic bounding box of zoom=0 markers for trackID
// on the active service so callers can invalidate affected tiles after deletion.
func TrackBounds(ctx context.Context, trackID string) (Bounds, bool) {
	activeMu.RLock()
	s := active
	activeMu.RUnlock()
	if s == nil || s.agg == nil || s.agg.DB == nil || trackID == "" {
		return Bounds{}, false
	}
	return s.TrackBounds(ctx, trackID)
}

// TrackBounds returns the bounding box of zoom=0 markers belonging to trackID.
func (s *Service) TrackBounds(ctx context.Context, trackID string) (Bounds, bool) {
	if s == nil || s.agg == nil || s.agg.DB == nil || trackID == "" {
		return Bounds{}, false
	}
	q := `SELECT MIN(lat), MAX(lat), MIN(lon), MAX(lon) FROM markers WHERE zoom = 0 AND trackID = ?`
	if strings.EqualFold(s.agg.DBType, "pgx") {
		q = `SELECT MIN(lat), MAX(lat), MIN(lon), MAX(lon) FROM markers WHERE zoom = 0 AND trackid = $1`
	}
	var out Bounds
	var ok bool
	err := s.agg.DB.WithWebRead(ctx, func(jobCtx context.Context, conn *sql.DB) error {
		var minLat, maxLat, minLon, maxLon sql.NullFloat64
		if err := conn.QueryRowContext(jobCtx, q, trackID).Scan(&minLat, &maxLat, &minLon, &maxLon); err != nil {
			return err
		}
		if minLat.Valid && maxLat.Valid && minLon.Valid && maxLon.Valid {
			out = Bounds{MinLat: minLat.Float64, MaxLat: maxLat.Float64, MinLon: minLon.Float64, MaxLon: maxLon.Float64}
			ok = true
		}
		return nil
	})
	if err != nil {
		return Bounds{}, false
	}
	return out, ok
}

// Register mounts GET /tiles/... on mux.
func (s *Service) Register(mux *http.ServeMux) {
	if mux == nil || s == nil {
		return
	}
	mux.HandleFunc("GET /tiles/{path...}", s.serve)
}

// serve dispatches tile images, the click probe, the date-slider span, and the live-sensor overlay.
//
// @Summary     Radiation map tile
// @Description Serves an aggregated PNG for one XYZ tile, a probe of the winning measurement, the min and max measurement dates in a viewport, or the current realtime markers in a viewport.
// @Tags        map
// @Produce     image/png
// @Param       path path string true "aggregate/{z}/{x}/{y}.png, aggregate/probe, aggregate/span, or live"
// @Param       from query int false "Start unix time, quantized to the UTC day"
// @Param       to query int false "End unix time, quantized to the UTC day"
// @Param       speed query string false "Speed bands: a plane, c car, w walk, combined as cw"
// @Param       minLat query number false "Southern boundary for aggregate/span and live"
// @Param       minLon query number false "Western boundary for aggregate/span and live"
// @Param       maxLat query number false "Northern boundary for aggregate/span and live"
// @Param       maxLon query number false "Eastern boundary for aggregate/span and live"
// @Success     200 {string} string "PNG tile, probe JSON, date-span JSON, or realtime JSON"
// @Failure     400 {string} string "Bad coordinates or time window"
// @Failure     404 {string} string "Unknown processor"
// @Failure     500 {string} string "Render failed"
// @Router      /tiles/{path} [get]
func (s *Service) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/tiles/")
	parts := strings.Split(path, "/")
	if len(parts) == 1 && parts[0] == "live" {
		s.serveLive(w, r)
		return
	}
	if len(parts) == 2 && parts[1] == "probe" {
		s.serveProbe(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "span" {
		s.serveSpan(w, r, parts[0])
		return
	}
	if len(parts) == 4 && strings.HasSuffix(parts[3], ".png") {
		yPart := strings.TrimSuffix(parts[3], ".png")
		s.serveTile(w, r, parts[0], parts[1], parts[2], yPart)
		return
	}
	http.NotFound(w, r)
}

func (s *Service) serveTile(w http.ResponseWriter, r *http.Request, name, zs, xs, ys string) {
	id, err := parseTile(zs, xs, ys)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	from, to, speed, err := filters(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	res, err := s.Render(r.Context(), name, Request{Tile: id, From: from, To: to, Speed: speed})
	if err != nil {
		writeRenderError(w, r, err)
		return
	}
	if res.Stale {
		w.Header().Set("Content-Type", res.ContentType)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(res.Body)
		return
	}
	etag := tileETag(res.Body)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", tileCacheControl)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", res.ContentType)
	_, _ = w.Write(res.Body)
}

func tileETag(body []byte) string {
	sum := sha256.Sum256(body)
	return fmt.Sprintf(`"%x"`, sum[:8])
}

func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		cand := strings.TrimSpace(part)
		cand = strings.TrimPrefix(cand, "W/")
		if cand == "*" || cand == etag {
			return true
		}
	}
	return false
}

func (s *Service) serveProbe(w http.ResponseWriter, r *http.Request, name string) {
	if name != "aggregate" || s.agg == nil {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	lat, err1 := strconv.ParseFloat(q.Get("lat"), 64)
	lon, err2 := strconv.ParseFloat(q.Get("lon"), 64)
	z, err3 := strconv.Atoi(q.Get("z"))
	if err1 != nil || err2 != nil || err3 != nil {
		http.Error(w, "lat, lon, and z are required", http.StatusBadRequest)
		return
	}
	from, to, speed, err := filters(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	hit, err := s.agg.Probe(r.Context(), lat, lon, z, QuantizeFrom(from), QuantizeTo(to), speed)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(hit)
}

func (s *Service) serveSpan(w http.ResponseWriter, r *http.Request, name string) {
	if name != "aggregate" || s.agg == nil {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	minLat, err1 := strconv.ParseFloat(q.Get("minLat"), 64)
	minLon, err2 := strconv.ParseFloat(q.Get("minLon"), 64)
	maxLat, err3 := strconv.ParseFloat(q.Get("maxLat"), 64)
	maxLon, err4 := strconv.ParseFloat(q.Get("maxLon"), 64)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		http.Error(w, "minLat, minLon, maxLat, and maxLon are required", http.StatusBadRequest)
		return
	}
	span, err := s.agg.DateSpan(r.Context(), Bounds{MinLat: minLat, MinLon: minLon, MaxLat: maxLat, MaxLon: maxLon})
	if err != nil {
		http.Error(w, "date span failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(span)
}

func (s *Service) serveLive(w http.ResponseWriter, r *http.Request) {
	if s.agg == nil || s.agg.DB == nil {
		http.Error(w, "database not available", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	minLat, err1 := strconv.ParseFloat(q.Get("minLat"), 64)
	minLon, err2 := strconv.ParseFloat(q.Get("minLon"), 64)
	maxLat, err3 := strconv.ParseFloat(q.Get("maxLat"), 64)
	maxLon, err4 := strconv.ParseFloat(q.Get("maxLon"), 64)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		http.Error(w, "minLat, minLon, maxLat, and maxLon are required", http.StatusBadRequest)
		return
	}
	markers, err := s.agg.DB.GetLatestRealtimeByBounds(r.Context(), minLat, minLon, maxLat, maxLon, s.agg.DBType)
	if err != nil {
		http.Error(w, "realtime query failed", http.StatusInternalServerError)
		return
	}
	if markers == nil {
		markers = []database.Marker{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(markers)
}

func parseTile(zs, xs, ys string) (TileID, error) {
	z, err1 := strconv.Atoi(zs)
	x, err2 := strconv.Atoi(xs)
	y, err3 := strconv.Atoi(ys)
	if err1 != nil || err2 != nil || err3 != nil || z < 0 || z > MaxOverviewZoom {
		return TileID{}, errBadTile
	}
	if _, ok := TileBounds(TileID{Z: z, X: x, Y: y}); !ok {
		return TileID{}, errBadTile
	}
	return TileID{Z: z, X: x, Y: y}, nil
}

var errBadTile = errors.New("invalid tile coordinate")

func filters(r *http.Request) (from, to int64, speed string, err error) {
	q := r.URL.Query()
	if s := q.Get("from"); s != "" {
		from, err = strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, 0, "", errors.New("invalid from")
		}
	}
	if s := q.Get("to"); s != "" {
		to, err = strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, 0, "", errors.New("invalid to")
		}
	}
	if from > 0 && to > 0 && QuantizeFrom(from) > QuantizeTo(to) {
		return 0, 0, "", errors.New("from is after to")
	}
	return from, to, q.Get("speed"), nil
}

func writeRenderError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrUnknownProcessor) {
		http.Error(w, "unknown processor", http.StatusNotFound)
		return
	}
	if errors.Is(err, context.Canceled) && r != nil && r.Context().Err() != nil {
		return
	}
	path := ""
	if r != nil {
		path = r.URL.RequestURI()
	}
	log.Printf("tiles: render %s failed: %v", path, err)
	http.Error(w, "tile render failed", http.StatusInternalServerError)
}
