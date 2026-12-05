package main

import (
	"context"
	"fmt"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

var topTracksToolDef = mcp.NewTool("top_tracks_by_dose",
	mcp.WithDescription("Rank tracks by their maximum dose rate (µSv/h) within an optional bounding box and date range. One call answers 'which track in area X / year Y had the highest radiation?'. Returns per-track max/avg dose rate, point count, first/last date and location of the peak. ALWAYS use https://simplemap.safecast.org/trackid/<track_id> for track links."),
	mcp.WithNumber("min_lat", mcp.Description("Southern boundary"), mcp.Min(-90), mcp.Max(90)),
	mcp.WithNumber("max_lat", mcp.Description("Northern boundary"), mcp.Min(-90), mcp.Max(90)),
	mcp.WithNumber("min_lon", mcp.Description("Western boundary"), mcp.Min(-180), mcp.Max(180)),
	mcp.WithNumber("max_lon", mcp.Description("Eastern boundary"), mcp.Min(-180), mcp.Max(180)),
	mcp.WithNumber("year", mcp.Description("Optional year filter (e.g. 2016)"), mcp.Min(2000), mcp.Max(2100)),
	mcp.WithNumber("end_year", mcp.Description("Optional last year (inclusive) for a range starting at 'year'")),
	mcp.WithNumber("limit", mcp.Description("Number of tracks to return (1-50, default 10)")),
	mcp.WithReadOnlyHintAnnotation(true),
)

func handleTopTracksByDose(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if !dbAvailable() {
		return mcp.NewToolResultError("Database connection required"), nil
	}
	minLat := req.GetFloat("min_lat", -90)
	maxLat := req.GetFloat("max_lat", 90)
	minLon := req.GetFloat("min_lon", -180)
	maxLon := req.GetFloat("max_lon", 180)
	year := req.GetInt("year", 0)
	endYear := req.GetInt("end_year", year)
	limit := req.GetInt("limit", 10)
	if limit < 1 || limit > 50 {
		limit = 10
	}
	if minLat >= maxLat || minLon >= maxLon {
		return mcp.NewToolResultError("min_lat/min_lon must be less than max_lat/max_lon"), nil
	}

	q := `SELECT trackid, MAX(doserate) AS max_doserate, AVG(doserate) AS avg_doserate,
		COUNT(*) AS points, MIN(date) AS first_date, MAX(date) AS last_date,
		(ARRAY_AGG(lat ORDER BY doserate DESC))[1] AS peak_lat,
		(ARRAY_AGG(lon ORDER BY doserate DESC))[1] AS peak_lon
	FROM markers
	WHERE trackid IS NOT NULL AND trackid NOT LIKE 'live:%'
	  AND doserate > 0 AND doserate < 10000
	  AND lat BETWEEN $1 AND $2 AND lon BETWEEN $3 AND $4`
	args := []any{minLat, maxLat, minLon, maxLon}
	if year != 0 {
		if endYear < year {
			endYear = year
		}
		q += " AND date >= $5 AND date < $6"
		args = append(args,
			time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC).Unix(),
			time.Date(endYear+1, 1, 1, 0, 0, 0, 0, time.UTC).Unix())
	}
	q += fmt.Sprintf(" GROUP BY trackid ORDER BY max_doserate DESC LIMIT %d", limit)

	rows, err := queryRows(ctx, q, args...)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	for _, r := range rows {
		if id, ok := r["trackid"].(string); ok {
			r["map_url"] = "https://simplemap.safecast.org/trackid/" + id
		}
		for _, k := range []string{"first_date", "last_date"} {
			if v, ok := r[k].(int64); ok {
				r[k] = time.Unix(v, 0).UTC().Format("2006-01-02 15:04 UTC")
			}
		}
	}
	return jsonResult(map[string]any{
		"unit":               "µSv/h",
		"count":              len(rows),
		"tracks":             rows,
		"_ai_generated_note": "This data was retrieved by an AI assistant using Safecast tools. The interpretation and presentation of this data may be influenced by the AI system.",
	})
}
