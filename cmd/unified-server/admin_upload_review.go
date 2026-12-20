package main

import (
	"bytes"
	"context"
	"fmt"
	stdhtml "html"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"

	"safecast-new-map/pkg/database"
)

// loadUploadContent returns a held upload's file: kept in the database first,
// then the originals archive (local disk, S3).
func loadUploadContent(ctx context.Context, uploadID int64, trackID, filename string) []byte {
	if b := db.GetHeldContent(ctx, uploadID); len(b) > 0 {
		return b
	}
	return loadOriginalContent(trackID, filename)
}

// loadOriginalContent returns the archived original: local disk first, then S3.
func loadOriginalContent(trackID, filename string) []byte {
	if dir := strings.TrimSpace(*originalsDir); dir != "" {
		if b, err := os.ReadFile(originalPath(dir, trackID, filename)); err == nil && len(b) > 0 {
			return b
		}
	}
	return loadOriginalS3(trackID, filename)
}

// adminReviewUploadHandler approves or rejects a held upload.
// POST /api/admin/uploads/review?id=<uploadID>&action=approve|reject
func adminReviewUploadHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ok, _ := checkAdminAuth(w, r); !ok {
		return
	}
	if db == nil || db.DB == nil {
		http.Error(w, "database not available", http.StatusServiceUnavailable)
		return
	}
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	action := r.URL.Query().Get("action")
	if err != nil || (action != "approve" && action != "reject") {
		http.Error(w, "need id and action=approve|reject", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	u, err := db.GetHeldUpload(ctx, id)
	if err != nil {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	if u.Status != database.UploadHeld {
		http.Error(w, "upload is not on hold", http.StatusConflict)
		return
	}

	if action == "reject" {
		if err := db.SetUploadStatus(ctx, id, database.UploadRejected); err != nil {
			http.Error(w, "update failed", http.StatusInternalServerError)
			return
		}
		go notifyReviewed(u, false)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	content := loadUploadContent(ctx, u.ID, u.TrackID, u.Filename)
	if len(content) == 0 {
		http.Error(w, "held file not found (not stored in database or archive)", http.StatusFailedDependency)
		return
	}
	// Re-import without the rules: an admin has decided.
	if _, _, err := processBGeigieLog(bytes.NewReader(content), u.TrackID, db, *dbType, false); err != nil {
		log.Printf("[upload-review] approve %d: %v", id, err)
		http.Error(w, "import failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := db.SetUploadStatus(ctx, id, database.UploadAccepted); err != nil {
		http.Error(w, "imported but status update failed", http.StatusInternalServerError)
		return
	}
	fillUploadMetaAfterApprove(ctx, u)
	go notifyReviewed(u, true)
	w.WriteHeader(http.StatusNoContent)
}

// fillUploadMetaAfterApprove sets recording date and detector, which a held upload could not have.
func fillUploadMetaAfterApprove(ctx context.Context, u *database.HeldUpload) {
	var q string
	if db.Driver == "pgx" || db.Driver == "duckdb" {
		q = `UPDATE uploads SET recording_date = to_timestamp((SELECT MIN(date) FROM markers WHERE trackID = $1)),
		     detector = COALESCE((SELECT detector FROM markers WHERE trackID = $1 AND detector <> '' LIMIT 1), detector)
		     WHERE id = $2`
	} else {
		q = `UPDATE uploads SET recording_date = (SELECT MIN(date) FROM markers WHERE trackID = ?1),
		     detector = COALESCE((SELECT detector FROM markers WHERE trackID = ?1 AND detector <> '' LIMIT 1), detector)
		     WHERE id = ?2`
	}
	if _, err := db.DB.ExecContext(ctx, q, u.TrackID, u.ID); err != nil {
		log.Printf("[upload-review] meta update %d: %v", u.ID, err)
	}
}

func notifyReviewed(u *database.HeldUpload, approved bool) {
	if holdMailer == nil || u.UserEmail == "" {
		return
	}
	subject, text := "Your Safecast upload was checked", ""
	if approved {
		subject = "Your Safecast upload is now on the map"
		text = fmt.Sprintf("Hi %s,\n\nYour upload %s has been checked and is now on the Safecast map.\n\nThank you!\n\nSafecast", u.Username, u.Filename)
	} else {
		text = fmt.Sprintf("Hi %s,\n\nAfter review we could not add your upload %s to the Safecast map. "+
			"If you think this is a mistake, please reply to this email or contact the Safecast team.\n\nSafecast", u.Username, u.Filename)
	}
	html := "<p>" + strings.ReplaceAll(stdhtml.EscapeString(text), "\n", "<br>") + "</p>"
	if err := holdMailer.Send(u.UserEmail, subject, html, text); err != nil {
		log.Printf("[upload-review] email upload %d: %v", u.ID, err)
	}
}
