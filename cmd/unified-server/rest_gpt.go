package main

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/mark3labs/mcp-go/mcp"
	"safecast-new-map/pkg/mcpserver"
)

// GPT-friendly compact types — short field names to minimize response size.
type gptItem struct {
	USvH float64 `json:"usvh"`
	At   string  `json:"at"`
	Lat  float64 `json:"lat"`
	Lon  float64 `json:"lon"`
	Det  string  `json:"det,omitempty"`
	Dist float64 `json:"dist_m,omitempty"`
}

type gptResp struct {
	Count int       `json:"n"`
	Total int       `json:"total,omitempty"`
	Src   string    `json:"src"`
	Items []gptItem `json:"items"`
}

// RegisterGPT wires /api/gpt/* routes — compact endpoints for ChatGPT Custom GPT Actions.
// All routes are hard-capped at 5 results and return non-indented JSON.
func (h *RESTHandler) RegisterGPT(mux *http.ServeMux) {
	h.registerGPTByRoute(mcpserver.RouteGPTRadiation, mux)
	h.registerGPTByRoute(mcpserver.RouteGPTArea, mux)
	h.registerGPTByRoute(mcpserver.RouteGPTStats, mux)
}

// registerGPTByRoute keeps GPT endpoint path wiring in one place so the
// general REST route registrar and explicit GPT registrar cannot drift.
func (h *RESTHandler) registerGPTByRoute(route mcpserver.RouteKey, mux *http.ServeMux) {
	if mux == nil {
		return
	}
	switch route {
	case mcpserver.RouteGPTRadiation:
		mux.HandleFunc("/api/gpt/radiation", h.handleGPTRadiation)
	case mcpserver.RouteGPTArea:
		mux.HandleFunc("/api/gpt/area", h.handleGPTArea)
	case mcpserver.RouteGPTStats:
		mux.HandleFunc("/api/gpt/stats", h.handleGPTStats)
	}
}

// handleGPTRadiation handles GET /api/gpt/radiation.
//
// @Summary     Find nearby radiation readings (GPT compact)
// @Description Returns compact fields optimized for LLM Actions. Results are capped to 5 and include source metadata.
// @Tags        historical
// @Produce     json
// @Param       lat      query  number  true   "Latitude in decimal degrees (-90 to 90)"
// @Param       lon      query  number  true   "Longitude in decimal degrees (-180 to 180)"
// @Param       radius_m query  number  false  "Search radius in meters"
// @Success     200      {object} map[string]interface{} "Compact reading list"
// @Failure     400      {object} map[string]string "Invalid parameters"
// @Failure     405      {object} map[string]string "Method not allowed"
// @Router      /gpt/radiation [get]
func (h *RESTHandler) handleGPTRadiation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	q := r.URL.Query()
	lat, err := strconv.ParseFloat(q.Get("lat"), 64)
	if err != nil || lat < -90 || lat > 90 {
		writeError(w, http.StatusBadRequest, "invalid lat")
		return
	}
	lon, err := strconv.ParseFloat(q.Get("lon"), 64)
	if err != nil || lon < -180 || lon > 180 {
		writeError(w, http.StatusBadRequest, "invalid lon")
		return
	}
	radiusM := 1500.0
	if s := q.Get("radius_m"); s != "" {
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			radiusM = v
		}
	}

	var result *mcp.CallToolResult
	if dbAvailable() {
		result, _ = queryRadiationDB(r.Context(), lat, lon, radiusM, 5)
	} else {
		result, _ = queryRadiationAPI(r.Context(), lat, lon, radiusM, 5)
	}

	writeGPT(w, result)
}

// handleGPTArea handles GET /api/gpt/area.
//
// @Summary     Find area readings (GPT compact)
// @Description Returns compact historical readings for a bounding box, capped to 5 results for GPT usage.
// @Tags        historical
// @Produce     json
// @Param       min_lat query  number  true   "Southern latitude boundary"
// @Param       max_lat query  number  true   "Northern latitude boundary"
// @Param       min_lon query  number  true   "Western longitude boundary"
// @Param       max_lon query  number  true   "Eastern longitude boundary"
// @Success     200     {object} map[string]interface{} "Compact reading list"
// @Failure     400     {object} map[string]string "Invalid parameters"
// @Failure     405     {object} map[string]string "Method not allowed"
// @Router      /gpt/area [get]
func (h *RESTHandler) handleGPTArea(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	q := r.URL.Query()
	minLat, e1 := strconv.ParseFloat(q.Get("min_lat"), 64)
	maxLat, e2 := strconv.ParseFloat(q.Get("max_lat"), 64)
	minLon, e3 := strconv.ParseFloat(q.Get("min_lon"), 64)
	maxLon, e4 := strconv.ParseFloat(q.Get("max_lon"), 64)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
		writeError(w, http.StatusBadRequest, "min_lat, max_lat, min_lon, max_lon required")
		return
	}

	var result *mcp.CallToolResult
	if dbAvailable() {
		result, _ = searchAreaDB(r.Context(), minLat, maxLat, minLon, maxLon, 5, 0, 0, 0, false, nil, nil)
	} else {
		result, _ = searchAreaAPI(r.Context(), minLat, maxLat, minLon, maxLon, 5)
	}

	writeGPT(w, result)
}

// handleGPTStats handles GET /api/gpt/stats.
//
// @Summary     Get aggregate statistics (GPT compact)
// @Description Proxies the aggregate statistics endpoint for GPT Actions.
// @Tags        reference
// @Produce     json
// @Success     200 {object} map[string]interface{} "Aggregate statistics"
// @Failure     405 {object} map[string]string "Method not allowed"
// @Router      /gpt/stats [get]
func (h *RESTHandler) handleGPTStats(w http.ResponseWriter, r *http.Request) {
	// Stats responses are already small; just proxy through.
	h.handleStats(w, r)
}

// writeGPT extracts JSON from an MCP tool result, maps it to compact gptResp, and writes it.
func writeGPT(w http.ResponseWriter, result *mcp.CallToolResult) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	if result == nil || len(result.Content) == 0 {
		_ = json.NewEncoder(w).Encode(gptResp{Src: "empty"})
		return
	}

	// Extract JSON text from MCP result
	raw := ""
	for _, c := range result.Content {
		if tc, ok := mcp.AsTextContent(c); ok && tc.Text != "" {
			raw = tc.Text
			break
		}
	}
	if raw == "" {
		_ = json.NewEncoder(w).Encode(gptResp{Src: "empty"})
		return
	}

	// Parse the full verbose result
	type loc struct {
		Lat float64 `json:"latitude"`
		Lon float64 `json:"longitude"`
	}
	type fullItem struct {
		Value      *float64 `json:"value"`
		CapturedAt string   `json:"captured_at"`
		Location   *loc     `json:"location"`
		DistanceM  float64  `json:"distance_m"`
		Detector   string   `json:"detector"`
	}
	type fullResult struct {
		Count        int        `json:"count"`
		TotalAvail   int        `json:"total_available"`
		Source       string     `json:"source"`
		Measurements []fullItem `json:"measurements"`
	}

	var full fullResult
	if err := json.Unmarshal([]byte(raw), &full); err != nil {
		// Fall back to raw if we can't parse
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(raw))
		return
	}

	items := make([]gptItem, 0, len(full.Measurements))
	for _, m := range full.Measurements {
		item := gptItem{
			At:   m.CapturedAt,
			Det:  m.Detector,
			Dist: m.DistanceM,
		}
		if m.Value != nil {
			item.USvH = *m.Value
		}
		if m.Location != nil {
			item.Lat = m.Location.Lat
			item.Lon = m.Location.Lon
		}
		items = append(items, item)
	}

	_ = json.NewEncoder(w).Encode(gptResp{
		Count: full.Count,
		Total: full.TotalAvail,
		Src:   full.Source,
		Items: items,
	})
}
