package uploadrules

import (
	"testing"
	"time"

	"safecast-new-map/pkg/database"
)

func track(n int, dose float64) []database.Marker {
	ms := make([]database.Marker, n)
	for i := range ms {
		ms[i] = database.Marker{DoseRate: dose, Date: 1700000000 + int64(i*5), Lat: 35 + float64(i)*0.00002, Lon: 139}
	}
	return ms
}

func has(r Result, code string) bool {
	for _, c := range r.Reasons {
		if c == code {
			return true
		}
	}
	return false
}

func TestCleanTrackAccepted(t *testing.T) {
	if r := Evaluate(track(200, 0.1), Stats{DataLines: 200}, Context{}); r.Hold {
		t.Fatalf("held: %v", r.Reasons)
	}
}

func TestTooFewPoints(t *testing.T) {
	if r := Evaluate(track(10, 0.1), Stats{}, Context{}); !has(r, TooFewPoints) {
		t.Fatal("expected too_few_points")
	}
}

func TestGPSJumps(t *testing.T) {
	ms := track(200, 0.1)
	for i := 0; i < 20; i++ {
		ms[i*10].Lat += 5 // teleport
	}
	if r := Evaluate(ms, Stats{DataLines: 200}, Context{}); !has(r, GPSJumps) {
		t.Fatal("expected gps_jumps")
	}
}

func TestHighHeldUnlessExplained(t *testing.T) {
	ms := track(200, 10)
	if r := Evaluate(ms, Stats{DataLines: 200}, Context{}); !r.HighRadiation || !r.Hold {
		t.Fatal("expected high hold")
	}
	area := Context{AreaP99: func(float64, float64) (float64, bool) { return 8, true }}
	if r := Evaluate(ms, Stats{DataLines: 200}, area); r.Hold {
		t.Fatalf("known-high area should pass: %v", r.Reasons)
	}
	corr := Context{Corroborated: func(float64, float64, float64, time.Time) bool { return true }}
	if r := Evaluate(ms, Stats{DataLines: 200}, corr); r.Hold {
		t.Fatalf("corroborated should pass: %v", r.Reasons)
	}
	lowBase := Context{AreaP99: func(float64, float64) (float64, bool) { return 0.1, true }}
	if r := Evaluate(ms, Stats{DataLines: 200}, lowBase); !r.HighRadiation {
		t.Fatal("new hotspot in a low area must hold")
	}
}

func TestParserStats(t *testing.T) {
	r := Evaluate(track(200, 0.1), Stats{DataLines: 300, NoLocation: 40, GPSInvalid: 200, BadLines: 30}, Context{})
	for _, c := range []string{NoLocation, NoGPSFix, BadLines} {
		if !has(r, c) {
			t.Errorf("missing %s: %v", c, r.Reasons)
		}
	}
}

func TestRTTripHasLowerMinimum(t *testing.T) {
	if r := Evaluate(track(15, 0.1), Stats{DataLines: 15, RTTrip: true}, Context{}); r.Hold {
		t.Fatalf("15-point Zen RT trip should pass: %v", r.Reasons)
	}
	if r := Evaluate(track(15, 0.1), Stats{DataLines: 15}, Context{}); !has(r, TooFewPoints) {
		t.Fatal("15-point normal log should still hold")
	}
	if r := Evaluate(track(5, 0.1), Stats{DataLines: 5, RTTrip: true}, Context{}); !has(r, TooFewPoints) {
		t.Fatal("5-point RT trip should hold")
	}
}
