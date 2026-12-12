package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// Ground elevation lookup used by the map popup to show altitude above ground
// (AGL = recorded altitude - terrain elevation). Results are cached on a
// ~50 m grid so a flight track costs only a few upstream requests.
const elevationGrid = 0.0005

var (
	elevationMu    sync.Mutex
	elevationCache = map[[2]int64]float64{}
)

func fetchGroundElevation(ctx context.Context, lat, lon float64) (float64, error) {
	key := [2]int64{int64(math.Round(lat / elevationGrid)), int64(math.Round(lon / elevationGrid))}
	elevationMu.Lock()
	if v, ok := elevationCache[key]; ok {
		elevationMu.Unlock()
		return v, nil
	}
	elevationMu.Unlock()

	q := url.Values{
		"latitude":  {strconv.FormatFloat(float64(key[0])*elevationGrid, 'f', 5, 64)},
		"longitude": {strconv.FormatFloat(float64(key[1])*elevationGrid, 'f', 5, 64)},
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.open-meteo.com/v1/elevation?"+q.Encode(), nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("elevation upstream status %d", resp.StatusCode)
	}
	var body struct {
		Elevation []float64 `json:"elevation"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || len(body.Elevation) == 0 {
		return 0, fmt.Errorf("elevation upstream: bad response")
	}
	elevationMu.Lock()
	if len(elevationCache) > 200000 {
		elevationCache = map[[2]int64]float64{}
	}
	elevationCache[key] = body.Elevation[0]
	elevationMu.Unlock()
	return body.Elevation[0], nil
}

// handleElevation serves GET /api/elevation?lat=..&lon=.. -> {"elevation": metres}.
func handleElevation(w http.ResponseWriter, r *http.Request) {
	lat, err1 := strconv.ParseFloat(r.URL.Query().Get("lat"), 64)
	lon, err2 := strconv.ParseFloat(r.URL.Query().Get("lon"), 64)
	if err1 != nil || err2 != nil || math.Abs(lat) > 90 || math.Abs(lon) > 180 {
		writeError(w, http.StatusBadRequest, "valid lat and lon are required")
		return
	}
	elev, err := fetchGroundElevation(r.Context(), lat, lon)
	if err != nil {
		writeError(w, http.StatusBadGateway, "elevation lookup failed")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	writeJSON(w, http.StatusOK, map[string]float64{"elevation": elev})
}
