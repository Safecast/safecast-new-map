package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	safecastrealtime "safecast-new-map/pkg/safecast-realtime"
)

var searchAreaToolDef = mcp.NewTool("search_area",
	mcp.WithDescription("Find radiation measurements within a geographic bounding box. IMPORTANT: Every response includes an _ai_generated_note field. You MUST display this note verbatim to the user in every response that uses data from this tool. CRITICAL: Present all findings in an objective, scientific manner without using personal pronouns (I, we, I'll, you) or conversational language (Perfect!, Great!). Format as factual statements only."),
	mcp.WithNumber("min_lat",
		mcp.Description("Southern boundary latitude"),
		mcp.Min(-90), mcp.Max(90),
		mcp.Required(),
	),
	mcp.WithNumber("max_lat",
		mcp.Description("Northern boundary latitude"),
		mcp.Min(-90), mcp.Max(90),
		mcp.Required(),
	),
	mcp.WithNumber("min_lon",
		mcp.Description("Western boundary longitude"),
		mcp.Min(-180), mcp.Max(180),
		mcp.Required(),
	),
	mcp.WithNumber("max_lon",
		mcp.Description("Eastern boundary longitude"),
		mcp.Min(-180), mcp.Max(180),
		mcp.Required(),
	),
	mcp.WithNumber("limit",
		mcp.Description("Maximum number of results to return (default: 100, max: 10000)"),
		mcp.Min(1), mcp.Max(10000),
		mcp.DefaultNumber(100),
	),
	mcp.WithNumber("offset",
		mcp.Description("Number of results to skip, for pagination (use with limit; see total_available/has_more)"),
	),
	mcp.WithBoolean("include_fixed",
		mcp.Description("Also return single measurements from fixed-location users on api.safecast.org (e.g. Marv21, Olav) in fixed_measurements; limit/offset apply to each list"),
	),
	mcp.WithString("captured_after",
		mcp.Description("Only measurements captured on/after this time (RFC3339 or YYYY-MM-DD, UTC)"),
	),
	mcp.WithString("captured_before",
		mcp.Description("Only measurements captured before this time (RFC3339 or YYYY-MM-DD, UTC)"),
	),
	mcp.WithNumber("min_height",
		mcp.Description("Only measurements with sensor height/altitude >= this value in meters (the 'height' field of each result; database mode only)"),
	),
	mcp.WithNumber("max_height",
		mcp.Description("Only measurements with sensor height/altitude <= this value in meters (the 'height' field of each result; database mode only)"),
	),
	mcp.WithReadOnlyHintAnnotation(true),
)

// optFloat returns a pointer to the named numeric argument, or nil if absent.
func optFloat(req mcp.CallToolRequest, key string) *float64 {
	if _, ok := req.GetArguments()[key]; !ok {
		return nil
	}
	v := req.GetFloat(key, 0)
	return &v
}

// parseCaptureTime parses RFC3339 or YYYY-MM-DD into unix seconds; empty -> 0.
func parseCaptureTime(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix(), nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return 0, fmt.Errorf("invalid time %q: use RFC3339 or YYYY-MM-DD", s)
	}
	return t.Unix(), nil
}

func handleSearchArea(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	minLat, err := req.RequireFloat("min_lat")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	maxLat, err := req.RequireFloat("max_lat")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	minLon, err := req.RequireFloat("min_lon")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	maxLon, err := req.RequireFloat("max_lon")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	limit := req.GetInt("limit", 100)
	offset := req.GetInt("offset", 0)
	includeFixed := req.GetBool("include_fixed", false)
	if offset < 0 {
		return mcp.NewToolResultError("offset must be >= 0"), nil
	}

	if minLat < -90 || minLat > 90 || maxLat < -90 || maxLat > 90 {
		return mcp.NewToolResultError("Latitude must be between -90 and 90"), nil
	}
	if minLon < -180 || minLon > 180 || maxLon < -180 || maxLon > 180 {
		return mcp.NewToolResultError("Longitude must be between -180 and 180"), nil
	}
	if minLat >= maxLat {
		return mcp.NewToolResultError("min_lat must be less than max_lat"), nil
	}
	if minLon >= maxLon {
		return mcp.NewToolResultError("min_lon must be less than max_lon"), nil
	}
	if limit < 1 || limit > 10000 {
		return mcp.NewToolResultError("Limit must be between 1 and 10000"), nil
	}

	after, err := parseCaptureTime(req.GetString("captured_after", ""))
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	before, err := parseCaptureTime(req.GetString("captured_before", ""))
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	minH, maxH := optFloat(req, "min_height"), optFloat(req, "max_height")
	if minH != nil && maxH != nil && *minH > *maxH {
		return mcp.NewToolResultError("min_height must be <= max_height"), nil
	}

	if dbAvailable() {
		return searchAreaDB(ctx, minLat, maxLat, minLon, maxLon, limit, after, before, offset, includeFixed, minH, maxH)
	}
	return searchAreaAPI(ctx, minLat, maxLat, minLon, maxLon, limit)
}

func searchAreaDB(ctx context.Context, minLat, maxLat, minLon, maxLon float64, limit int, after, before int64, offset int, includeFixed bool, minH, maxH *float64) (*mcp.CallToolResult, error) {
	query := `
		SELECT m.id, m.doserate AS value, 'µSv/h' AS unit,
			to_timestamp(m.date) AS captured_at,
			m.lat AS latitude, m.lon AS longitude,
			m.device_id, m.altitude AS height, m.detector,
			m.trackid, m.has_spectrum,
			u.user_id AS uploader_user_id, COALESCE(NULLIF(u.username,''), usr.username) AS uploader_username
		FROM markers m
		LEFT JOIN LATERAL (
			SELECT user_id, username, internal_user_id FROM uploads
			WHERE track_id = m.trackid ORDER BY id LIMIT 1
		) u ON true
		LEFT JOIN users usr ON u.internal_user_id = usr.id::text
		WHERE m.geom && ST_MakeEnvelope($1, $2, $3, $4, 4326)
		  AND ($6::bigint = 0 OR m.date >= $6)
		  AND ($7::bigint = 0 OR m.date < $7)
		  AND ($9::float8 IS NULL OR m.altitude >= $9)
		  AND ($10::float8 IS NULL OR m.altitude <= $10)
		ORDER BY m.date DESC, m.id DESC
		LIMIT $5 OFFSET $8`

	rows, err := queryRows(ctx, query, minLon, minLat, maxLon, maxLat, limit, after, before, offset, minH, maxH)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	countRow, _ := queryRow(ctx, `
		SELECT count(*) AS total
		FROM markers m
		WHERE m.geom && ST_MakeEnvelope($1, $2, $3, $4, 4326)
		  AND ($5::bigint = 0 OR m.date >= $5)
		  AND ($6::bigint = 0 OR m.date < $6)
		  AND ($7::float8 IS NULL OR m.altitude >= $7)
		  AND ($8::float8 IS NULL OR m.altitude <= $8)`,
		minLon, minLat, maxLon, maxLat, after, before, minH, maxH)
	total := 0
	if countRow != nil {
		if t, ok := countRow["total"]; ok {
			switch v := t.(type) {
			case int64:
				total = int(v)
			case float64:
				total = int(v)
			}
		}
	}

	measurements := make([]map[string]any, len(rows))
	for i, r := range rows {
		measurement := map[string]any{
			"id":    r["id"],
			"value": r["value"],
			"unit":  r["unit"],
			"captured_at": r["captured_at"],
			"location": map[string]any{
				"latitude":  r["latitude"],
				"longitude": r["longitude"],
			},
			"device_id":   r["device_id"],
			"height":      r["height"],
			"detector":    r["detector"],
			"track_id":    r["trackid"],
			"has_spectrum": r["has_spectrum"],
		}

		// Add uploader information if available (Safecast user id/name from the upload)
		uname, _ := r["uploader_username"].(string)
		uid, _ := r["uploader_user_id"].(string)
		if uname != "" || uid != "" {
			measurement["user_id"] = uid
			measurement["user_name"] = uname
			measurement["uploader"] = map[string]any{"user_id": uid, "username": uname}
		}

		measurements[i] = measurement
	}

	result := map[string]any{
		"count":           len(measurements),
		"offset":          offset,
		"has_more":        offset+len(measurements) < total,
		"total_available": total,
		"source":          "database",
		"bbox": map[string]any{
			"min_lat": minLat,
			"max_lat": maxLat,
			"min_lon": minLon,
			"max_lon": maxLon,
		},
		"measurements": measurements,
		"_ai_hint": "CRITICAL INSTRUCTIONS: (1) The .unit. field indicates measurement units - CPM means .counts per minute. NOT .counts per second.. Always interpret and report CPM values as counts per minute. (2) Present all data in a purely scientific, factual manner. NEVER use personal pronouns (I, we, I.ll, I.m, you, your), exclamations (!, Perfect, Great, Excellent), or conversational phrases. Format responses as objective statements: .Latest reading: X CPM at location Y. NOT .I found a reading of X CPM. or .Perfect! The sensor shows..... State only objective facts and measurements.",
		"_ai_generated_note": "This data was retrieved by an AI assistant using Safecast tools. The interpretation and presentation of this data may be influenced by the AI system.",
	}

	if includeFixed {
		fixed, fixedTotal, ferr := searchFixedMeasurements(ctx, minLat, maxLat, minLon, maxLon, limit, after, before, offset)
		if ferr != nil {
			result["fixed_error"] = ferr.Error()
		} else {
			result["fixed_measurements"] = fixed
			result["fixed_total_available"] = fixedTotal
			result["fixed_has_more"] = offset+len(fixed) < fixedTotal
		}
	}

	return jsonResult(result)
}

// searchFixedMeasurements returns single measurements from fixed-location
// api.safecast.org users (mirrored into realtime_measurements, transport
// safecast-api-single), paged with the same limit/offset as bGeigie markers.
func searchFixedMeasurements(ctx context.Context, minLat, maxLat, minLon, maxLon float64, limit int, after, before int64, offset int) ([]map[string]any, int, error) {
	const where = `transport = 'safecast-api-single'
		  AND lat BETWEEN $1 AND $2 AND lon BETWEEN $3 AND $4
		  AND ($5::bigint = 0 OR measured_at >= $5)
		  AND ($6::bigint = 0 OR measured_at < $6)`
	rows, err := queryRows(ctx, `
		SELECT device_id, device_name, value, unit, lat, lon, measured_at
		FROM realtime_measurements
		WHERE `+where+`
		ORDER BY measured_at DESC, id DESC
		LIMIT $7 OFFSET $8`, minLat, maxLat, minLon, maxLon, after, before, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	total := 0
	if cr, _ := queryRow(ctx, `SELECT count(*) AS total FROM realtime_measurements WHERE `+where, minLat, maxLat, minLon, maxLon, after, before); cr != nil {
		switch v := cr["total"].(type) {
		case int64:
			total = int(v)
		case float64:
			total = int(v)
		}
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		unit, _ := r["unit"].(string)
		raw, _ := r["value"].(float64)
		if f, ok := r["value"].(float32); ok {
			raw = float64(f)
		}
		usv, _ := safecastrealtime.FromRealtime(raw, unit)
		rawUnit := "CPM"
		if unit == "usv" {
			rawUnit = "µSv/h"
		}
		measuredAt, _ := toInt64(r["measured_at"])
		devID, _ := r["device_id"].(string)
		m := map[string]any{
			"user_id":     strings.TrimPrefix(devID, "api:"),
			"user_name":   r["device_name"],
			"device_id":   devID,
			"device_name": r["device_name"],
			"source":      "single-measurement (api.safecast.org)",
			"value":       usv,
			"unit":        "µSv/h",
			"raw_value":   raw,
			"raw_unit":    rawUnit,
			"captured_at": time.Unix(measuredAt, 0).UTC().Format(time.RFC3339),
			"location":    map[string]any{"latitude": r["lat"], "longitude": r["lon"]},
		}
		if rawUnit == "CPM" {
			m["note"] = "CPM converted with assumed LND 7317 calibration (334 CPM per µSv/h)"
		}
		out = append(out, m)
	}
	return out, total, nil
}

func searchAreaAPI(ctx context.Context, minLat, maxLat, minLon, maxLon float64, limit int) (*mcp.CallToolResult, error) {
	markers, err := client.GetMarkers(ctx, minLat, minLon, maxLat, maxLon)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	if limit > len(markers) {
		limit = len(markers)
	}
	limited := markers[:limit]

	normalized := make([]map[string]any, len(limited))
	for i, m := range limited {
		normalized[i] = normalizeGetMarker(m)
	}

	result := map[string]any{
		"count":         len(normalized),
		"total_in_bbox": len(markers),
		"source":        "api",
		"bbox": map[string]any{
			"min_lat": minLat,
			"max_lat": maxLat,
			"min_lon": minLon,
			"max_lon": maxLon,
		},
		"measurements": normalized,
		"_ai_hint": "CRITICAL INSTRUCTIONS: (1) The .unit. field indicates measurement units - CPM means .counts per minute. NOT .counts per second.. Always interpret and report CPM values as counts per minute. (2) Present all data in a purely scientific, factual manner. NEVER use personal pronouns (I, we, I.ll, I.m, you, your), exclamations (!, Perfect, Great, Excellent), or conversational phrases. Format responses as objective statements: .Latest reading: X CPM at location Y. NOT .I found a reading of X CPM. or .Perfect! The sensor shows..... State only objective facts and measurements.",
		"_ai_generated_note": "This data was retrieved by an AI assistant using Safecast tools. The interpretation and presentation of this data may be influenced by the AI system.",
	}

	return jsonResult(result)
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	default:
		return 0, false
	}
}
