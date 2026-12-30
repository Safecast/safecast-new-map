package airborne

import (
	"context"
	"math"
	"slices"
	"testing"
)

func TestGround(t *testing.T) {
	tr := NewTerrain()
	k, i := locate(35.68, 139.76)
	tile := make([]int16, 256*256)
	tile[i] = 42
	tr.tiles[k] = tile
	if g, err := tr.Ground(context.Background(), 35.68, 139.76); err != nil || g != 42 {
		t.Fatalf("got %v %v", g, err)
	}
	tile[i] = -3000
	if g, _ := tr.Ground(context.Background(), 35.68, 139.76); g != 0 {
		t.Fatalf("sea floor must read as sea level, got %v", g)
	}
}

// A flight with a train ride before it must be judged in two parts.
func TestFlyingByStretch(t *testing.T) {
	var dates []int64
	var heights []float64
	add := func(from, to int, height float64) {
		for s := from; s < to; s += 10 {
			dates, heights = append(dates, int64(s)), append(heights, height)
		}
	}
	add(0, 1000, 35)      // viaduct
	add(1000, 1050, 400)  // short altitude glitch
	add(1050, 2000, 35)   // viaduct
	add(2000, 3000, 9000) // flight
	add(5000, 5010, 9000) // lone reading
	got := flying(dates, heights)
	at := func(s int64) *bool { return got[slices.Index(dates, s)] }
	for s, want := range map[int64]bool{500: false, 1020: false, 1500: false, 2500: true} {
		if v := at(s); v == nil || *v != want {
			t.Errorf("t=%d: got %v, want %v", s, v, want)
		}
	}
	if v := at(5000); v != nil {
		t.Errorf("lone reading must stay unjudged, got %v", *v)
	}
}

// A train whose altitude drifts up and snaps back after a tunnel is not a flight.
func TestDistrustAfterGap(t *testing.T) {
	var dates []int64
	var heights []float64
	add := func(from, to int, height float64) {
		for s := from; s < to; s += 5 {
			dates, heights = append(dates, int64(s)), append(heights, height)
		}
	}
	add(0, 100, 5)
	add(400, 500, 30)     // signal back after a long loss
	add(500, 1300, 250)   // drifted
	add(1340, 1500, 5)    // snaps back after a tunnel
	add(2000, 2100, 5)    //
	add(2100, 3000, 9000) // a real flight
	add(3040, 3100, 10)   // jump to the ground after a gap
	alts := slices.Clone(heights)
	distrust(dates, alts, heights)
	at := func(s int64) float64 { return heights[slices.Index(dates, s)] }
	for _, s := range []int64{400, 900, 1295} {
		if !math.IsNaN(at(s)) {
			t.Errorf("t=%d: drifted reading kept: %v", s, at(s))
		}
	}
	for _, s := range []int64{0, 1340, 2500, 3040} {
		if math.IsNaN(at(s)) {
			t.Errorf("t=%d: good reading discarded", s)
		}
	}
}

// A train in a tunnel stays on the ground; a jet without altitude does not.
func TestInheritGround(t *testing.T) {
	yes, no := true, false
	dates := []int64{0, 5, 1000, 2000, 3000, 3005}
	speeds := []float64{70, 70, 250, 70, 70, 70}
	up := []*bool{&no, nil, nil, nil, &yes, nil}
	inheritGround(dates, speeds, up)
	if up[1] == nil || *up[1] {
		t.Error("fast point beside a ground point must be ground")
	}
	if up[2] != nil {
		t.Error("too fast for a train: leave to the speed rule")
	}
	if up[3] != nil || up[5] != nil {
		t.Error("nearest judged point is in the air: leave to the speed rule")
	}
}

// Altitude that is wrong by a few hundred metres is not a flight; the climb and
// descent of a real one are.
func TestFlyingNeedsPeak(t *testing.T) {
	var dates []int64
	var heights []float64
	add := func(from, to int, height float64) {
		for s := from; s < to; s += 10 {
			dates, heights = append(dates, int64(s)), append(heights, height)
		}
	}
	add(0, 600, 10)
	add(600, 1400, 250) // drift
	add(1400, 2000, 10)
	add(2000, 2600, 250)  // climb
	add(2600, 3200, 9000) // cruise
	add(3200, 3800, 250)  // descent
	got := flying(dates, heights)
	at := func(s int64) bool { return *got[slices.Index(dates, s)] }
	if at(1000) {
		t.Error("a stretch that never gets high is not a flight")
	}
	for _, s := range []int64{2300, 2900, 3500} {
		if !at(s) {
			t.Errorf("t=%d: part of a flight judged as ground", s)
		}
	}
}
