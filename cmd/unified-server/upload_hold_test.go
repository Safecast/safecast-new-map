package main

import (
	"context"
	"errors"
	"fmt"
	"safecast-new-map/pkg/uploadrules"
	"strings"
	"testing"
)

func TestParseBGeigieLinesShortLinesDoNotPanic(t *testing.T) {
	log := "$BNRDD,1,2020-01-01T00:00:00Z,10,1\n" + // too short
		"$BNRDD,1,2020-01-01T00:00:00Z,10,1,5\n" + // exactly 6 fields
		"$BNRDD,2008,2013-08-28T21:00:31Z,36,5,67,A,3726.4831,N,12209.0436,W,36.20,A,7733255,0*6D\n"
	m, st, _, _, err := parseBGeigieLines(strings.NewReader(log), "t")
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 1 || st.DataLines != 3 || st.BadLines != 2 || st.NoLocation != 0 {
		t.Fatalf("markers=%d stats=%+v", len(m), st)
	}
}

func TestDescribeHoldReasons(t *testing.T) {
	if got := describeHoldReasons([]string{"gps_jumps", "zzz"}); !strings.Contains(got, "impossible") || !strings.Contains(got, "zzz") {
		t.Fatal(got)
	}
}

func bgLog(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "$BNRDD,2008,2013-08-28T21:%02d:%02dZ,36,5,%d,A,3726.%04d,N,12209.0436,W,36.20,A,7733255,0*6D\n", i/60, i%60, 67+i, 4831+i)
	}
	return b.String()
}

func TestHoldFlowEndToEnd(t *testing.T) {
	db := newSafecastSubmitTestDB(t)
	ctx := context.Background()

	// A clean log is stored, not held.
	if _, _, err := processBGeigieLog(strings.NewReader(bgLog(60)), "clean1", db, "sqlite", true); err != nil {
		t.Fatalf("clean log: %v", err)
	}

	// A tiny log is held; nothing is stored.
	_, _, err := processBGeigieLog(strings.NewReader(bgLog(5)), "small1", db, "sqlite", true)
	var held *heldError
	if !errors.As(err, &held) || held.Reasons[0] != uploadrules.TooFewPoints {
		t.Fatalf("expected held too_few_points, got %v", err)
	}
	var n int
	_ = db.DB.QueryRow(`SELECT COUNT(*) FROM markers WHERE trackID = 'small1'`).Scan(&n)
	if n != 0 {
		t.Fatalf("held log stored %d markers", n)
	}

	msg := recordHeldUpload(db, held, "small1", "small.log", ".log", 100, "1.2.3.4", "", []byte(bgLog(5)))
	if !strings.Contains(msg, "On hold") {
		t.Fatal(msg)
	}
	if h, high, err := db.CountHeldUploads(ctx); err != nil || h != 1 || high != 0 {
		t.Fatalf("held=%d high=%d err=%v", h, high, err)
	}
	ups, err := db.GetUploadsFiltered(ctx, 10, 0, "", "", "", "", "held")
	if err != nil || len(ups) != 1 || ups[0].Status != "held" || ups[0].HoldReasons != "too_few_points" {
		t.Fatalf("filtered list: %v %+v", err, ups)
	}
	if c, _ := db.CountUploadsFiltered(ctx, "", "", "held"); c != 1 {
		t.Fatalf("count held = %d", c)
	}

	if b := db.GetHeldContent(ctx, ups[0].ID); string(b) != bgLog(5) {
		t.Fatalf("held content not kept: %d bytes", len(b))
	}

	// Admin approves: re-import without rules, then status flips.
	if _, _, err := processBGeigieLog(strings.NewReader(bgLog(5)), "small1", db, "sqlite", false); err != nil {
		t.Fatalf("approve import: %v", err)
	}
	if err := db.SetUploadStatus(ctx, ups[0].ID, "accepted"); err != nil {
		t.Fatal(err)
	}
	_ = db.DB.QueryRow(`SELECT COUNT(*) FROM markers WHERE trackID = 'small1'`).Scan(&n)
	if n == 0 {
		t.Fatal("approved log has no markers")
	}
	if h, _, _ := db.CountHeldUploads(ctx); h != 0 {
		t.Fatalf("still held: %d", h)
	}
	if b := db.GetHeldContent(ctx, ups[0].ID); len(b) != 0 {
		t.Fatal("held content not cleared after decision")
	}
}

func TestParseDetectsZenRTTrip(t *testing.T) {
	log := "# format=bGeigieZen 3.4.5 beta-zen/rt-drive\n# Mode: Real-time trip\n" + bgLog(3)
	_, st, _, _, err := parseBGeigieLines(strings.NewReader(log), "t")
	if err != nil || !st.RTTrip {
		t.Fatalf("RTTrip not detected: %v %+v", err, st)
	}
	_, st, _, _, _ = parseBGeigieLines(strings.NewReader(bgLog(3)), "t")
	if st.RTTrip {
		t.Fatal("plain log flagged as RT trip")
	}
}
