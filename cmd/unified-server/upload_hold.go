package main

import (
	"context"
	"fmt"
	"html"
	"log"
	"safecast-new-map/pkg/email"
	"sort"
	"strings"
	"time"

	"safecast-new-map/pkg/database"
	"safecast-new-map/pkg/uploadrules"
)

// heldError is returned by a parser when the upload rules want an admin to
// review the file. No markers are stored; the original file is already archived.
type heldError struct {
	Reasons []string
	High    bool
	Lat     float64
	Lon     float64
	P99     float64
}

func (e *heldError) Error() string {
	return "held for review: " + strings.Join(e.Reasons, ",")
}

func evaluateHold(markers []database.Marker, st uploadrules.Stats, trackID string, db *database.Database) *heldError {
	ctx := context.Background()
	res := uploadrules.Evaluate(markers, st, uploadrules.Context{
		Now: time.Now(),
		AreaP99: func(lat, lon float64) (float64, bool) {
			return db.AreaP99(ctx, lat, lon)
		},
		Corroborated: func(lat, lon, minDose float64, since time.Time) bool {
			return db.CorroboratedByOthers(ctx, lat, lon, minDose, since, trackID)
		},
	})
	if !res.Hold {
		return nil
	}
	lat, lon, p99 := summarizeMarkers(markers)
	return &heldError{Reasons: res.Reasons, High: res.HighRadiation, Lat: lat, Lon: lon, P99: p99}
}

// summarizeMarkers returns the median position and p99 dose rate.
func summarizeMarkers(ms []database.Marker) (lat, lon, p99 float64) {
	if len(ms) == 0 {
		return
	}
	la, lo, d := make([]float64, len(ms)), make([]float64, len(ms)), make([]float64, len(ms))
	for i, m := range ms {
		la[i], lo[i], d[i] = m.Lat, m.Lon, m.DoseRate
	}
	sort.Float64s(la)
	sort.Float64s(lo)
	sort.Float64s(d)
	return la[len(la)/2], lo[len(lo)/2], d[int(0.99*float64(len(d)-1))]
}

var holdReasonText = map[string]string{
	uploadrules.TooFewPoints: "too few valid measurements",
	uploadrules.NoLocation:   "many measurements without a usable location",
	uploadrules.NoGPSFix:     "GPS had no fix for most of the log",
	uploadrules.BadLines:     "many lines could not be read",
	uploadrules.BadDates:     "timestamps outside the valid range",
	uploadrules.GPSJumps:     "position jumps that are physically impossible",
	uploadrules.MostlyZero:   "mostly zero readings",
	uploadrules.CPMInvalid:   "detector flagged most readings as invalid",
	uploadrules.HighReading:  "unusually high readings for this area",
}

func describeHoldReasons(codes []string) string {
	out := make([]string, 0, len(codes))
	for _, c := range codes {
		if t, ok := holdReasonText[c]; ok {
			out = append(out, t)
		} else {
			out = append(out, c)
		}
	}
	return strings.Join(out, "; ")
}

// holdMailer sends upload-review emails; nil when SMTP is not configured.
var holdMailer *email.Sender

// recordHeldUpload stores the upload row as held, emails the uploader (when we
// know them) and returns the message shown in the upload UI.
func recordHeldUpload(db *database.Database, h *heldError, trackID, filename, ext string, size int64, ip, internalUserID string, content []byte) string {
	ctx := context.Background()
	id, err := db.InsertUpload(ctx, database.Upload{
		Filename: filename, FileType: ext, TrackID: trackID, FileSize: size,
		UploadIP: ip, InternalUserID: internalUserID, Source: "user-upload",
	})
	if err != nil {
		logT(trackID, "Upload", "warning: failed to record held upload: %v", err)
	} else {
		if err := db.MarkUploadHeld(ctx, id, h.Reasons, h.High, h.Lat, h.Lon, h.P99); err != nil {
			logT(trackID, "Upload", "warning: failed to mark upload held: %v", err)
		}
		if err := db.SetHeldContent(ctx, id, content); err != nil {
			logT(trackID, "Upload", "warning: failed to keep held file: %v", err)
		}
	}
	reason := describeHoldReasons(h.Reasons)
	if err == nil && internalUserID != "" {
		go notifyHeld(db, id, filename, reason)
	}
	return "On hold for review (" + reason + "). We keep your file and will email you once it has been checked."
}

func notifyHeld(db *database.Database, uploadID int64, filename, reason string) {
	if holdMailer == nil {
		return
	}
	u, err := db.GetHeldUpload(context.Background(), uploadID)
	if err != nil || u.UserEmail == "" {
		return
	}
	subject := "Your Safecast upload is on hold for review"
	text := fmt.Sprintf("Hi %s,\n\nThanks for uploading %s to the Safecast map.\n\n"+
		"Our automatic checks found something that needs a person to look at: %s.\n\n"+
		"Your file is safe and has not been deleted. A moderator will check it and you will get another email once it is on the map. "+
		"You don't need to upload it again.\n\nSafecast", u.Username, filename, reason)
	htmlBody := "<p>" + strings.ReplaceAll(html.EscapeString(text), "\n", "<br>") + "</p>"
	if err := holdMailer.Send(u.UserEmail, subject, htmlBody, text); err != nil {
		log.Printf("[upload-hold] email to upload %d: %v", uploadID, err)
	}
}
