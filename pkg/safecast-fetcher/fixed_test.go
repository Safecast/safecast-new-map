package safecastfetcher

import "testing"

func TestConvertFixed(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := func(v string) *string { return &v }
	r, ok := convertFixed(1980, "Marv21", apiMeasurement{Value: f(17), Unit: "211", CapturedAt: s("2026-12-15T14:36:02.287Z"), Latitude: f(51.39), Longitude: f(7.07)})
	if !ok || r.DeviceID != "api:1980" || r.Unit != "lnd_7317" || r.MeasuredAt == 0 {
		t.Fatalf("bad cpm row: %+v ok=%v", r, ok)
	}
	r, ok = convertFixed(5034, "martin", apiMeasurement{Value: f(0.09), Unit: "usv", CapturedAt: s("2026-12-15T14:36:02Z"), Latitude: f(39), Longitude: f(-76)})
	if !ok || r.Unit != "usv" || r.Tube != "" {
		t.Fatalf("bad usv row: %+v", r)
	}
	if _, ok = convertFixed(1, "x", apiMeasurement{Value: f(0), Unit: "cpm", CapturedAt: s("2026-12-15T14:36:02Z"), Latitude: f(1), Longitude: f(1)}); ok {
		t.Fatal("zero value should be dropped")
	}
	if _, ok = convertFixed(1, "x", apiMeasurement{Value: f(1), Unit: "usv", CapturedAt: s("2030-03-15T17:55:35.000Z"), Latitude: f(1), Longitude: f(1)}); ok {
		t.Fatal("future timestamp should be dropped")
	}
}
