package database

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Upload review states. Legacy rows have NULL status and count as accepted.
const (
	UploadAccepted = "accepted"
	UploadHeld     = "held"
	UploadRejected = "rejected"
)

func (db *Database) isPG() bool { return db.Driver == "pgx" || db.Driver == "duckdb" }

func (db *Database) ph(n int) string {
	if db.isPG() {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

// MarkUploadHeld flags an upload as awaiting admin review. lat/lon/p99 let later
// uploads corroborate (or not) an unexplained high reading.
func (db *Database) MarkUploadHeld(ctx context.Context, uploadID int64, reasons []string, high bool, lat, lon, p99 float64) error {
	h := 0
	if high {
		h = 1
	}
	q := fmt.Sprintf(`UPDATE uploads SET status = 'held', hold_reasons = %s, hold_high = %s,
		hold_lat = %s, hold_lon = %s, hold_p99 = %s WHERE id = %s`,
		db.ph(1), db.ph(2), db.ph(3), db.ph(4), db.ph(5), db.ph(6))
	_, err := db.DB.ExecContext(ctx, q, strings.Join(reasons, ","), h, lat, lon, p99, uploadID)
	return err
}

// SetUploadStatus moves an upload to accepted or rejected (admin decision).
func (db *Database) SetUploadStatus(ctx context.Context, uploadID int64, status string) error {
	if status != UploadAccepted && status != UploadRejected {
		return fmt.Errorf("invalid status %q", status)
	}
	q := fmt.Sprintf(`UPDATE uploads SET status = %s, hold_high = 0, held_content = NULL WHERE id = %s`, db.ph(1), db.ph(2))
	_, err := db.DB.ExecContext(ctx, q, status, uploadID)
	return err
}

// CountHeldUploads returns held uploads and how many of them are high-radiation alerts.
func (db *Database) CountHeldUploads(ctx context.Context) (held, high int, err error) {
	err = db.DB.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(CASE WHEN COALESCE(hold_high,0) = 1 THEN 1 ELSE 0 END), 0)
		 FROM uploads WHERE status = 'held'`).Scan(&held, &high)
	return
}

// HeldUpload is what the approve/reject actions and the hold email need.
type HeldUpload struct {
	ID             int64
	Filename       string
	TrackID        string
	Status         string
	HoldReasons    string
	InternalUserID string
	UserEmail      string
	Username       string
}

func (db *Database) GetHeldUpload(ctx context.Context, uploadID int64) (*HeldUpload, error) {
	var h HeldUpload
	var uid, email, uname, st, reasons *string
	q := `SELECT u.id, u.filename, u.track_id, COALESCE(u.status,'accepted'), COALESCE(u.hold_reasons,''),
	             u.internal_user_id, usr.email, COALESCE(usr.username, u.username)
	      FROM uploads u LEFT JOIN users usr ON u.internal_user_id = ` +
		map[bool]string{true: "usr.id::text", false: "CAST(usr.id AS TEXT)"}[db.isPG()] +
		` WHERE u.id = ` + db.ph(1)
	if err := db.DB.QueryRowContext(ctx, q, uploadID).Scan(&h.ID, &h.Filename, &h.TrackID, &st, &reasons, &uid, &email, &uname); err != nil {
		return nil, err
	}
	if st != nil {
		h.Status = *st
	}
	if reasons != nil {
		h.HoldReasons = *reasons
	}
	if uid != nil {
		h.InternalUserID = *uid
	}
	if email != nil {
		h.UserEmail = *email
	}
	if uname != nil {
		h.Username = *uname
	}
	return &h, nil
}

const areaBaselineMinPoints = 200

// AreaP99 returns the p99 dose rate (uSv/h) of existing raw markers within
// ~0.05 deg (~5 km) of the point. ok=false when there are too few markers or
// the engine has no percentile support.
func (db *Database) AreaP99(ctx context.Context, lat, lon float64) (float64, bool) {
	if !db.isPG() {
		return 0, false
	}
	const d = 0.05
	var p99 *float64
	var n int
	q := `SELECT percentile_cont(0.99) WITHIN GROUP (ORDER BY doseRate), COUNT(*)
	      FROM markers WHERE zoom = 0 AND lat BETWEEN $1 AND $2 AND lon BETWEEN $3 AND $4`
	if err := db.DB.QueryRowContext(ctx, q, lat-d, lat+d, lon-d, lon+d).Scan(&p99, &n); err != nil || p99 == nil || n < areaBaselineMinPoints {
		return 0, false
	}
	return *p99, true
}

// CorroboratedByOthers reports whether another upload (not a realtime sensor)
// shows doseRate >= minDose within ~0.05 deg since the given time: either
// accepted markers from a different track, or a held upload's recorded p99.
func (db *Database) CorroboratedByOthers(ctx context.Context, lat, lon, minDose float64, since time.Time, excludeTrack string) bool {
	const d = 0.05
	var n int
	if db.isPG() {
		q := `SELECT COUNT(*) FROM (SELECT 1 FROM markers
		      WHERE zoom = 0 AND lat BETWEEN $1 AND $2 AND lon BETWEEN $3 AND $4
		        AND date >= $5 AND doseRate >= $6 AND trackID <> $7 AND COALESCE(device_id,'') = '' LIMIT 20) t`
		if err := db.DB.QueryRowContext(ctx, q, lat-d, lat+d, lon-d, lon+d, since.Unix(), minDose, excludeTrack).Scan(&n); err == nil && n >= 10 {
			return true
		}
	}
	q := fmt.Sprintf(`SELECT COUNT(*) FROM uploads WHERE status = 'held' AND track_id <> %s
	      AND hold_p99 >= %s AND hold_lat BETWEEN %s AND %s AND hold_lon BETWEEN %s AND %s`,
		db.ph(1), db.ph(2), db.ph(3), db.ph(4), db.ph(5), db.ph(6))
	if err := db.DB.QueryRowContext(ctx, q, excludeTrack, minDose, lat-d, lat+d, lon-d, lon+d).Scan(&n); err == nil && n >= 1 {
		return true
	}
	return false
}

// SetHeldContent keeps the uploaded file with a held upload so review does not
// depend on the optional originals archive.
func (db *Database) SetHeldContent(ctx context.Context, uploadID int64, content []byte) error {
	q := fmt.Sprintf(`UPDATE uploads SET held_content = %s WHERE id = %s`, db.ph(1), db.ph(2))
	_, err := db.DB.ExecContext(ctx, q, content, uploadID)
	return err
}

// GetHeldContent returns the stored file, or nil when none was kept.
func (db *Database) GetHeldContent(ctx context.Context, uploadID int64) []byte {
	var b []byte
	q := fmt.Sprintf(`SELECT held_content FROM uploads WHERE id = %s`, db.ph(1))
	if err := db.DB.QueryRowContext(ctx, q, uploadID).Scan(&b); err != nil {
		return nil
	}
	return b
}
