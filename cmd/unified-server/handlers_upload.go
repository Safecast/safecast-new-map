package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"safecast-new-map/pkg/auth"
	"safecast-new-map/pkg/database"
	"safecast-new-map/pkg/mapimport"
	"safecast-new-map/pkg/spectrum"
)

func enqueueArchiveImport(fh *multipart.FileHeader, trackID string, db *database.Database, dbType string) error {
	src, err := fh.Open()
	if err != nil {
		return fmt.Errorf("open upload: %w", err)
	}
	defer src.Close()

	tmp, err := os.CreateTemp("", "upload-*.tgz")
	if err != nil {
		return fmt.Errorf("temp tgz: %w", err)
	}
	defer tmp.Close()

	if _, err := io.Copy(tmp, src); err != nil {
		return fmt.Errorf("copy tgz: %w", err)
	}

	path := tmp.Name()

	go func(localPath string) {
		defer os.Remove(localPath)
		ctx := context.Background()
		logf := func(format string, v ...any) {
			logT(trackID, "Upload", format, v...)
		}
		logf("queued tgz import in background: %s", fh.Filename)
		if err := importArchiveFromFile(ctx, localPath, trackID, db, dbType, logf); err != nil {
			logf("background tgz import failed: %v", err)
		}
	}(path)

	return nil
}

// progressHandler streams upload progress via Server-Sent Events.
//
// @Summary     Stream upload progress
// @Description Streams upload progress events for a previously submitted upload track ID.
// @Tags        map
// @Produce     text/event-stream
// @Param       trackid query string true "Upload tracking ID returned by /upload"
// @Success     200 {string} string "SSE stream"
// @Failure     400 {string} string "Missing trackid"
// @Router      /upload/progress [get]
func progressHandler(w http.ResponseWriter, r *http.Request) {
	trackID := r.URL.Query().Get("trackid")
	if trackID == "" {
		http.Error(w, "trackid required", http.StatusBadRequest)
		return
	}

	// Set headers for SSE
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	// Send progress updates every 300ms for smoother animation
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()

	timeout := time.After(10 * time.Minute)
	lastProgress := -1

	for {
		select {
		case <-timeout:
			return
		case <-r.Context().Done():
			return
		case <-ticker.C:
			uploadProgress.RLock()
			prog, exists := uploadProgress.tracks[trackID]
			uploadProgress.RUnlock()

			if !exists {
				// Send 0% if not started yet
				fmt.Fprintf(w, "data: {\"current\":0,\"total\":100,\"percent\":0,\"complete\":false}\n\n")
				flusher.Flush()
				continue
			}

			prog.mu.RLock()
			current := prog.Current
			total := prog.Total
			complete := prog.Complete
			errMsg := prog.Error
			var fileErrors map[string]string
			if len(prog.FileErrors) > 0 {
				fileErrors = make(map[string]string, len(prog.FileErrors))
				for k, v := range prog.FileErrors {
					fileErrors[k] = v
				}
			}
			redirectURL := prog.RedirectURL
			needsCoordinates := prog.NeedsCoordinates
			progTrackID := prog.TrackID
			fileName := prog.FileName
			prog.mu.RUnlock()

			percent := 0
			if total > 0 {
				percent = int((float64(current) / float64(total)) * 100)
			} else if complete {
				// If complete but total is 0, show 100%
				percent = 100
			}

			// Send update if progress changed OR if complete
			if percent != lastProgress || complete {
				if complete {
					payload := map[string]any{
						"current":  current,
						"total":    total,
						"percent":  100,
						"complete": true,
					}
					if errMsg != "" {
						payload["error"] = errMsg
					}
					if len(fileErrors) > 0 {
						payload["fileErrors"] = fileErrors
					}
					if redirectURL != "" {
						payload["redirectURL"] = redirectURL
					}
					if needsCoordinates {
						payload["needsCoordinates"] = true
						payload["trackID"] = progTrackID
						payload["fileName"] = fileName
					}
					data, jsonErr := json.Marshal(payload)
					if jsonErr == nil {
						fmt.Fprintf(w, "data: %s\n\n", data)
					}
				} else {
					fmt.Fprintf(w, "data: {\"current\":%d,\"total\":%d,\"percent\":%d,\"complete\":false}\n\n",
						current, total, percent)
				}
				flusher.Flush()
				lastProgress = percent
			}

			// Stop when complete
			if complete {
				return
			}
		}
	}
}

// bytesFile wraps bytes.Reader to implement multipart.File interface
type bytesFile struct {
	*bytes.Reader
}

func (b *bytesFile) Close() error {
	return nil
}

func newBytesFile(data []byte) *bytesFile {
	return &bytesFile{Reader: bytes.NewReader(data)}
}

// uploadHandler accepts multipart uploads and starts async processing.
//
// @Summary     Upload radiation files
// @Description Accepts one or more files in multipart form field `files[]` and returns a track ID for async progress polling.
// @Tags        map
// @Accept      mpfd
// @Produce     json
// @Success     200 {object} map[string]interface{} "Upload accepted"
// @Failure     400 {string} string "Invalid upload"
// @Failure     500 {string} string "Server error"
// @Router      /upload [post]
func uploadHandler(w http.ResponseWriter, r *http.Request) {
	// Prevent CloudFront from caching upload responses (user-specific, dynamic)
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate, private")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	if err := r.ParseMultipartForm(100 << 20); err != nil {
		http.Error(w, "multipart parse error", http.StatusBadRequest)
		return
	}
	files := r.MultipartForm.File["files[]"]
	if len(files) == 0 {
		http.Error(w, "no files selected", http.StatusBadRequest)
		return
	}

	trackID := GenerateSerialNumber()
	logT(trackID, "Upload", "▶ start, total=%d", len(files))

	// Read all files into memory so we can return quickly and process async
	type fileData struct {
		filename string
		ext      string
		size     int64
		content  []byte
	}
	var fileDataList []fileData
	for _, fh := range files {
		f, err := fh.Open()
		if err != nil {
			http.Error(w, "failed to open file", http.StatusInternalServerError)
			return
		}
		content, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			http.Error(w, "failed to read file", http.StatusInternalServerError)
			return
		}
		fileDataList = append(fileDataList, fileData{
			filename: fh.Filename,
			ext:      strings.ToLower(filepath.Ext(fh.Filename)),
			size:     fh.Size,
			content:  content,
		})
		logT(trackID, "Upload", "file received: %s (%d bytes)", fh.Filename, len(content))
		saveOriginal(trackID, fh.Filename, content)
	}

	// Get client IP for upload tracking
	clientIP := r.RemoteAddr
	if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
		clientIP = forwarded
	}

	// Extract authenticated user if present
	var internalUserID string
	var safecastAPIKey, safecastUserID string
	if user, ok := auth.GetUserFromContext(r.Context()); ok {
		internalUserID = fmt.Sprintf("%d", user.ID)
		safecastAPIKey = user.SafecastAPIKey
		safecastUserID = user.SafecastUserID
		displayName := user.Username
		if displayName == "" {
			displayName = user.Email
		}
		logT(trackID, "Upload", "authenticated user: %s (ID: %s, Email: %s, API Key: %s)",
			displayName, internalUserID, user.Email, user.APIKey)
	}

	// Initialize progress tracker
	uploadProgress.Lock()
	uploadProgress.tracks[trackID] = &UploadProgress{Total: 0, Current: 0, Complete: false, FileErrors: make(map[string]string)}
	uploadProgress.Unlock()

	// Return immediately with trackID so client can start monitoring progress
	w.Header().Set("Content-Type", "application/json")
	response := map[string]any{
		"status":  "processing",
		"trackID": trackID,
	}
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("upload response write error: %v", err)
	}

	// Process files in background goroutine
	// Save original trackID for progress tracking - the trackID may change if duplicate detection finds existing track
	originalTrackID := trackID
	go func() {
		defer func() {
			// Cleanup progress tracker after 5 minutes
			time.AfterFunc(5*time.Minute, func() {
				uploadProgress.Lock()
				delete(uploadProgress.tracks, originalTrackID)
				uploadProgress.Unlock()
			})
		}()

		global := database.Bounds{MinLat: 90, MinLon: 180, MaxLat: -90, MaxLon: -180}
		hasBounds := false
		backgroundImport := false
		isSpectrumUpload := false
		var lastError error
		fileErrors := make(map[string]string)

		for _, fd := range fileDataList {
			reader := newBytesFile(fd.content)
			isBGeigieUpload := false

			// Snapshot the marker id high-water mark before parsing this file so we
			// can later compute recording_date from only the rows *this* file added.
			// trackID can be an existing, reused ID (see DetectExistingTrackID), so
			// scoping by trackID alone would pull in every prior upload's markers too.
			var beforeMaxMarkerID int64
			_ = db.DB.QueryRowContext(context.Background(), "SELECT COALESCE(MAX(id), 0) FROM markers").Scan(&beforeMaxMarkerID)

			var (
				bbox database.Bounds
				err  error
			)
			switch fd.ext {
			case ".kml":
				bbox, trackID, err = processKMLFile(reader, trackID, db, *dbType)
			case ".kmz":
				bbox, trackID, err = processKMZFile(reader, trackID, db, *dbType)
			case ".gpx":
				bbox, trackID, err = processGPXFile(reader, trackID, db, *dbType)
			case ".csv":
				bbox, trackID, err = processCSVFile(reader, trackID, db, *dbType)
			case ".rctrk":
				bbox, trackID, err = processRCTRKFile(reader, trackID, db, *dbType)
			case ".n42":
				isSpectrumUpload = true
				bbox, trackID, err = processN42File(reader, fd.filename, trackID, db, *dbType)
			case ".spe":
				isSpectrumUpload = true
				bbox, trackID, err = processSPEFile(reader, fd.filename, trackID, db, *dbType)
			case ".xml":
				// Check if this is RadiaCode XML format
				if spectrum.IsRCXMLFormat(fd.content) {
					isSpectrumUpload = true
					bbox, trackID, err = processRCXMLFile(reader, fd.filename, trackID, db, *dbType)
				} else {
					logT(trackID, "Upload", "unsupported XML format: %s", fd.filename)
					lastError = fmt.Errorf("unsupported XML format (not RadiaCode)")
					fileErrors[fd.filename] = lastError.Error()
					continue
				}
			case ".cim":
				var imported bool
				bbox, trackID, imported, err = processTrackExportFile(context.Background(), reader, trackID, db, *dbType)
				if err == nil && !imported {
					logT(trackID, "Upload", "skipped duplicate legacy payload")
				}
			case ".json":
				var imported bool
				bbox, trackID, imported, err = processTrackExportPayload(context.Background(), fd.content, trackID, db, *dbType)
				if errors.Is(err, mapimport.ErrInvalidExportFormat) {
					bbox, trackID, err = processSafecastTrackJSON(fd.content, trackID, db, *dbType)
				}
				if errors.Is(err, errNotSafecastTrackJSON) {
					bbox, trackID, err = processAtomFastData(fd.content, trackID, db, *dbType)
				}
				if err == nil && !imported {
					logT(trackID, "Upload", "skipped duplicate track export JSON")
				}
			case ".tgz":
				backgroundImport = true
				// For tgz, we need to create a temp file since enqueueArchiveImport expects a file header
				logT(trackID, "Upload", "tgz archive - processing inline")
				continue
			case ".log", ".txt":
				isBGeigieUpload = true
				bbox, trackID, err = processBGeigieUpload(reader, trackID, db, *dbType)
			default:
				// Sniff for bGeigie $BNRDD content
				content := string(fd.content[:min(1024, len(fd.content))])
				if strings.Contains(content, "$BNRDD") {
					isBGeigieUpload = true
					logT(trackID, "Upload", "sniffed bGeigie content for %s (ext=%q)", fd.filename, fd.ext)
					bbox, trackID, err = processBGeigieUpload(newBytesFile(fd.content), trackID, db, *dbType)
				} else if strings.HasSuffix(strings.ToLower(fd.filename), ".tar.gz") {
					backgroundImport = true
					continue
				} else {
					logT(trackID, "Upload", "unsupported file type: %s (ext=%q)", fd.filename, fd.ext)
					lastError = fmt.Errorf("unsupported file type: %s", fd.ext)
					fileErrors[fd.filename] = lastError.Error()
					continue
				}
			}

			var held *heldError
			if errors.As(err, &held) {
				msg := recordHeldUpload(db, held, trackID, fd.filename, fd.ext, fd.size, clientIP, internalUserID, fd.content)
				lastError = errors.New(msg)
				fileErrors[fd.filename] = msg
				continue
			}

			if err != nil {
				logT(trackID, "Upload", "error processing %s: %v", fd.filename, err)
				lastError = err
				fileErrors[fd.filename] = err.Error()
				continue
			}

			// Track upload in database
			var recordingDate int64
			var minDateQuery string
			if *dbType == "pgx" {
				minDateQuery = `SELECT MIN(date) FROM markers WHERE trackID = $1 AND id > $2`
			} else {
				minDateQuery = `SELECT MIN(date) FROM markers WHERE trackID = ? AND id > ?`
			}
			_ = db.DB.QueryRowContext(context.Background(), minDateQuery, trackID, beforeMaxMarkerID).Scan(&recordingDate)

			// Get detector from markers (first non-empty value)
			var detector string
			var detectorQuery string
			if *dbType == "pgx" {
				detectorQuery = `SELECT COALESCE(detector, '') FROM markers WHERE trackID = $1 AND detector != '' LIMIT 1`
			} else {
				detectorQuery = `SELECT COALESCE(detector, '') FROM markers WHERE trackID = ? AND detector != '' LIMIT 1`
			}
			_ = db.DB.QueryRowContext(context.Background(), detectorQuery, trackID).Scan(&detector)

			upload := database.Upload{
				Filename:       fd.filename,
				FileType:       fd.ext,
				TrackID:        trackID,
				FileSize:       fd.size,
				UploadIP:       clientIP,
				RecordingDate:  recordingDate,
				CreatedAt:      0,
				Detector:       detector,
				InternalUserID: internalUserID, // Internal user ID from authenticated session
				Source:         "user-upload",
			}
			logT(trackID, "Upload", "inserting upload record: user_id=%s, filename=%s", internalUserID, fd.filename)
			insertedUploadID, uploadErr := db.InsertUpload(context.Background(), upload)
			if uploadErr != nil {
				logT(trackID, "Upload", "warning: failed to track upload: %v", uploadErr)
			} else {
				logT(trackID, "Upload", "✓ upload record inserted successfully")
			}

			if isBGeigieUpload && uploadErr == nil {
				go submitToSafecastIfNeeded(trackID, insertedUploadID, fd.filename, fd.content, safecastAPIKey, safecastUserID, db)
			}

			// Update bounds
			if bbox.MinLat != 90 || bbox.MaxLat != -90 || bbox.MinLon != 180 || bbox.MaxLon != -180 {
				hasBounds = true
				if bbox.MinLat < global.MinLat {
					global.MinLat = bbox.MinLat
				}
				if bbox.MaxLat > global.MaxLat {
					global.MaxLat = bbox.MaxLat
				}
				if bbox.MinLon < global.MinLon {
					global.MinLon = bbox.MinLon
				}
				if bbox.MaxLon > global.MaxLon {
					global.MaxLon = bbox.MaxLon
				}
			}
		}

		// Build redirect URL
		needsCoordinates := false
		if hasBounds && global.MinLat == 0 && global.MaxLat == 0 && global.MinLon == 0 && global.MaxLon == 0 {
			needsCoordinates = true
			logT(trackID, "Upload", "spectrum file uploaded without GPS coordinates - needs manual location")
		}

		trackURL := "/"
		if hasBounds && !needsCoordinates {
			trackURL = fmt.Sprintf(
				"/trackid/%s?minLat=%f&minLon=%f&maxLat=%f&maxLon=%f&zoom=18&layer=%s",
				trackID, global.MinLat, global.MinLon, global.MaxLat, global.MaxLon,
				"OpenStreetMap")
		} else if isSpectrumUpload && needsCoordinates {
			trackURL = fmt.Sprintf("/trackid/%s", trackID)
		} else if backgroundImport {
			trackURL = "/"
		}

		// Mark complete with redirect URL or error
		// Use originalTrackID because that's what the client is monitoring
		uploadProgress.Lock()
		if prog, exists := uploadProgress.tracks[originalTrackID]; exists {
			prog.mu.Lock()
			prog.Complete = true
			prog.FileErrors = fileErrors
			if lastError != nil && len(fileErrors) == len(fileDataList) {
				// every file in the batch failed
				prog.Error = lastError.Error()
			}
			if hasBounds && !needsCoordinates {
				prog.RedirectURL = trackURL
			}
			if isSpectrumUpload && needsCoordinates {
				prog.NeedsCoordinates = true
				prog.TrackID = trackID
				// Get first filename for display
				if len(fileDataList) > 0 {
					prog.FileName = fileDataList[0].filename
				}
			}
			prog.mu.Unlock()
		}
		uploadProgress.Unlock()

		if lastError != nil {
			logT(trackID, "Upload", "✘ completed with error: %v", lastError)
		} else {
			logT(trackID, "Upload", "✔ completed, redirecting to: %s", trackURL)
		}
	}()
}
