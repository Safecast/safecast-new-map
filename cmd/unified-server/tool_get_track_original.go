package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

var getTrackOriginalToolDef = mcp.NewTool("get_track_original",
	mcp.WithDescription("Return the original, unparsed log file (e.g. bGeigie .LOG with its $BNRDD/$BNXRDD metadata and header lines) that a track was created from. Served from Simple Map's own archive of uploads, or for api.safecast.org imports from the original import file. Large files are returned in chunks: use offset and max_bytes. Use https://simplemap.safecast.org as the base URL for any links."),
	mcp.WithString("track_id", mcp.Description("Track identifier (e.g. 8iHzSy)"), mcp.Required()),
	mcp.WithNumber("offset", mcp.Description("Byte offset to start from (default 0)"), mcp.Min(0)),
	mcp.WithNumber("max_bytes", mcp.Description("Maximum bytes of file content to return (default 100000, max 500000)"), mcp.Min(1), mcp.Max(500000), mcp.DefaultNumber(100000)),
	mcp.WithReadOnlyHintAnnotation(true),
)

func handleGetTrackOriginal(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	trackID, err := req.RequireString("track_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	offset := req.GetInt("offset", 0)
	maxBytes := req.GetInt("max_bytes", 100000)
	if offset < 0 || maxBytes < 1 || maxBytes > 500000 {
		return mcp.NewToolResultError("offset must be >= 0 and max_bytes between 1 and 500000"), nil
	}

	meta, merr := queryRow(ctx, `SELECT filename, file_type, source, source_id, COALESCE(source_url,'') AS source_url,
		file_size, created_at AS uploaded_at FROM uploads WHERE track_id = $1 ORDER BY id LIMIT 1`, trackID)

	if merr != nil {
		log.Printf("[get_track_original] uploads lookup %s: %v", trackID, merr)
	}
	var name, origin string
	var data []byte
	if dir := strings.TrimSpace(*originalsDir); dir != "" {
		d := filepath.Dir(originalPath(dir, trackID, "x"))
		if entries, err := os.ReadDir(d); err == nil {
			var files []string
			for _, e := range entries {
				if !e.IsDir() && !strings.HasPrefix(e.Name(), ".part-") {
					files = append(files, e.Name())
				}
			}
			sort.Strings(files)
			if len(files) > 0 {
				if b, err := os.ReadFile(filepath.Join(d, files[0])); err == nil {
					name, data, origin = files[0], b, "simplemap-archive"
				}
			}
		}
	}
	if data == nil && meta != nil {
		if u, _ := meta["source_url"].(string); strings.HasPrefix(u, "https://") {
			c, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			if r, err := http.NewRequestWithContext(c, http.MethodGet, u, nil); err == nil {
				if resp, err := http.DefaultClient.Do(r); err == nil {
					defer resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						if b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20)); err == nil {
							data, origin = b, "source_url"
							name = filepath.Base(strings.SplitN(u, "?", 2)[0])
						}
					}
				}
			}
		}
	}
	if data == nil {
		return mcp.NewToolResultError("no original file found for track " + trackID), nil
	}

	end := offset + maxBytes
	if offset > len(data) {
		offset = len(data)
	}
	if end > len(data) {
		end = len(data)
	}
	out := map[string]any{
		"track_id":    trackID,
		"filename":    name,
		"origin":      origin,
		"total_bytes": len(data),
		"offset":      offset,
		"returned":    end - offset,
		"truncated":   end < len(data),
		"upload":      meta,
		"content":     string(data[offset:end]),
		"map_url":     "https://simplemap.safecast.org/trackid/" + trackID,
	}
	if end < len(data) {
		out["next_offset"] = end
	}
	b, _ := json.Marshal(out)
	return mcp.NewToolResultText(string(b)), nil
}
