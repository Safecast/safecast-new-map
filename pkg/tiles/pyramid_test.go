package tiles

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPyramidQueryPGXFlagsAndSQL(t *testing.T) {
	q, args, forceSeq := pyramidQueryPGX(6, 0, 0, "cw")
	if !forceSeq {
		t.Fatal("expected forceSeqScan=true for unfiltered cw pyramid")
	}
	if len(args) != 4 {
		t.Fatalf("args len = %d, want 4", len(args))
	}
	for _, want := range []string{
		"MAX(doserate)",
		"COUNT(*)",
		"GROUP BY 1, 2",
		"(airborne = FALSE OR (airborne IS NULL AND (speed < $4 OR speed IS NULL)))",
	} {
		if !bytes.Contains([]byte(q), []byte(want)) {
			t.Fatalf("pyramidQueryPGX missing %q:\n%s", want, q)
		}
	}

	// Wide date filter still forces sequential scan and avoids idx_markers_date.
	wq, _, forceSeqWide := pyramidQueryPGX(6, 1_350_000_000, 1_796_000_000, "cw")
	if !forceSeqWide {
		t.Fatal("expected forceSeqScan=true for multi-year date filter")
	}
	if !bytes.Contains([]byte(wq), []byte("(date + 0) >= $4")) {
		t.Fatalf("expected (date + 0) for wide date filter:\n%s", wq)
	}

	// Narrow <=7d date filter or plane-only query allows PostgreSQL index scan.
	nq, _, forceSeqNarrow := pyramidQueryPGX(6, 1_700_000_000, 1_700_086_400, "cw")
	if forceSeqNarrow {
		t.Fatal("expected forceSeqScan=false for 1-day date filter")
	}
	if !bytes.Contains([]byte(nq), []byte("AND date >= $4 AND date <= $5")) {
		t.Fatalf("expected indexed date predicate for narrow filter:\n%s", nq)
	}

	_, _, forceSeqPlane := pyramidQueryPGX(6, 0, 0, "a")
	if forceSeqPlane {
		t.Fatal("expected forceSeqScan=false for plane-only filter")
	}
}

func TestRollupPyramidMatchesDirectBinning(t *testing.T) {
	points := []Point{
		{ID: 1, Lat: 35.675, Lon: 139.745, Dose: 0.42, Date: 100, TrackID: "tokyo"},
		{ID: 2, Lat: 37.750, Lon: 140.470, Dose: 1.85, Date: 101, TrackID: "fukushima"},
		{ID: 3, Lat: 52.520, Lon: 13.405, Dose: 0.12, Date: 102, TrackID: "berlin"},
	}
	const baseZ = 6
	base := map[TileID]*CellGrid{}
	for _, p := range points {
		tid, ok := TileAt(p.Lat, p.Lon, baseZ)
		if !ok {
			t.Fatalf("TileAt failed for %+v", p)
		}
		if base[tid] == nil {
			base[tid] = CellGridFromGrid(Bin(points, tid))
		}
	}

	all := RollupPyramid(base, baseZ)

	// Every zoom 0..baseZ containing Tokyo must match direct binning byte-for-byte.
	for z := 0; z <= baseZ; z++ {
		tid, _ := TileAt(35.675, 139.745, z)
		got, ok := all[tid]
		if !ok {
			t.Fatalf("missing pyramid tile %+v", tid)
		}
		gotPNG, err := EncodeCellGridPNG(got)
		if err != nil {
			t.Fatal(err)
		}
		wantPNG, err := EncodePNG(Bin(points, tid))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotPNG, wantPNG) {
			t.Fatalf("z=%d tile %+v rolled PNG differs from direct binning", z, tid)
		}
	}

	// Empty base still populates 0/0/0 as empty.
	emptyAll := RollupPyramid(nil, baseZ)
	if g, ok := emptyAll[TileID{Z: 0, X: 0, Y: 0}]; !ok || !g.Empty() {
		t.Fatalf("expected empty 0/0/0 grid, got ok=%v grid=%+v", ok, g)
	}
}

type fakePyramidProc struct {
	name         string
	version      string
	baseZoom     int
	delay        time.Duration
	pyramidCalls atomic.Int32
	gridCalls    atomic.Int32
	baseGrids    map[TileID]*CellGrid
	mu           sync.Mutex
}

func (f *fakePyramidProc) Name() string        { return f.name }
func (f *fakePyramidProc) ContentType() string { return "image/png" }
func (f *fakePyramidProc) Version() string     { return f.version }
func (f *fakePyramidProc) PyramidZoom() int    { return f.baseZoom }
func (f *fakePyramidProc) Render(ctx context.Context, req Request) (Result, error) {
	g, err := f.RenderGrid(ctx, req)
	if err != nil {
		return Result{}, err
	}
	b, err := f.EncodeGrid(g)
	if err != nil {
		return Result{}, err
	}
	return Result{Body: b, ContentType: "image/png"}, nil
}
func (f *fakePyramidProc) RenderGrid(ctx context.Context, req Request) (*CellGrid, error) {
	f.gridCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if g, ok := f.baseGrids[req.Tile]; ok {
		return g, nil
	}
	return NewCellGrid(0), nil
}
func (f *fakePyramidProc) EncodeGrid(g *CellGrid) ([]byte, error) {
	return EncodeCellGridPNG(g)
}
func (f *fakePyramidProc) RenderPyramid(ctx context.Context, from, to int64, speed string) (map[TileID]*CellGrid, error) {
	f.pyramidCalls.Add(1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	cp := make(map[TileID]*CellGrid, len(f.baseGrids))
	for k, v := range f.baseGrids {
		cp[k] = v
	}
	f.mu.Unlock()
	return RollupPyramid(cp, f.baseZoom), nil
}

func TestServiceWorldPyramidCoalescingAndSurgicalRefresh(t *testing.T) {
	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	berlinZ6, _ := TileAt(52.52, 13.405, 6)
	berlinGrid := NewCellGrid(1)
	berlinGrid.Set(5, 5, 0.25, 10)

	proc := &fakePyramidProc{
		name:      "aggregate",
		version:   "4",
		baseZoom:  6,
		delay:     40 * time.Millisecond,
		baseGrids: map[TileID]*CellGrid{berlinZ6: berlinGrid},
	}
	s := &Service{
		cache: cache,
		procs: map[string]Processor{proc.Name(): proc},
		slots: make(chan struct{}, readOnlyConcurrentRenders),
	}

	// 8 concurrent cold requests across z=0..6 must trigger exactly ONE pyramid scan.
	tiles := []TileID{
		{Z: 0, X: 0, Y: 0},
		{Z: 2, X: 2, Y: 1},
		{Z: 4, X: berlinZ6.X >> 2, Y: berlinZ6.Y >> 2},
		{Z: 5, X: berlinZ6.X >> 1, Y: berlinZ6.Y >> 1},
		berlinZ6,
		{Z: 4, X: 0, Y: 8},  // empty ocean
		{Z: 6, X: 0, Y: 30}, // empty ocean
		{Z: 3, X: 4, Y: 2},
	}
	var wg sync.WaitGroup
	for _, tid := range tiles {
		wg.Add(1)
		go func(id TileID) {
			defer wg.Done()
			res, err := s.Render(context.Background(), "aggregate", Request{Tile: id, Speed: "cw"})
			if err != nil {
				t.Errorf("render %+v: %v", id, err)
			}
			if len(res.Body) == 0 {
				t.Errorf("empty body for %+v", id)
			}
		}(tid)
	}
	wg.Wait()

	if proc.pyramidCalls.Load() != 1 {
		t.Fatalf("pyramidCalls = %d, want 1", proc.pyramidCalls.Load())
	}
	if proc.gridCalls.Load() != 0 {
		t.Fatalf("gridCalls = %d, want 0 during cold pyramid", proc.gridCalls.Load())
	}

	// Deep empty tile at z=12 over ocean must short-circuit via pyramid without any DB call.
	if res, err := s.Render(context.Background(), "aggregate", Request{Tile: TileID{Z: 12, X: 10, Y: 2048}, Speed: "cw"}); err != nil {
		t.Fatal(err)
	} else if !bytes.Equal(res.Body, EmptyTilePNG()) {
		t.Fatal("expected static empty PNG for ocean z=12 tile")
	}
	if proc.gridCalls.Load() != 0 {
		t.Fatalf("ocean z=12 hit DB: gridCalls = %d", proc.gridCalls.Load())
	}

	// Surgically invalidate a single z=13 tile inside Berlin and update Berlin's z=6 data.
	berlinZ13, _ := TileAt(52.52, 13.405, 13)
	updatedBerlin := NewCellGrid(1)
	updatedBerlin.Set(5, 5, 1.50, 20)
	proc.mu.Lock()
	proc.baseGrids[berlinZ6] = updatedBerlin
	proc.mu.Unlock()
	if err := s.InvalidateTiles([]TileID{berlinZ13}); err != nil {
		t.Fatal(err)
	}

	// Requesting z=4 over Europe must NOT re-scan the whole planet; it must
	// refresh ONLY the single dirty z=6 tile and roll up z=6 -> 5 -> 4.
	europeZ4 := TileID{Z: 4, X: berlinZ6.X >> 2, Y: berlinZ6.Y >> 2}
	if _, err := s.Render(context.Background(), "aggregate", Request{Tile: europeZ4, Speed: "cw"}); err != nil {
		t.Fatal(err)
	}
	if proc.pyramidCalls.Load() != 1 {
		t.Fatalf("surgical refresh triggered full world pyramid: pyramidCalls = %d, want 1", proc.pyramidCalls.Load())
	}
	if proc.gridCalls.Load() != 1 {
		t.Fatalf("surgical refresh gridCalls = %d, want 1 (only dirty z=6 tile)", proc.gridCalls.Load())
	}

	// Full InvalidateAll clears the pyramid; next coarse request runs a fresh pyramid.
	if err := s.InvalidateAll(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Render(context.Background(), "aggregate", Request{Tile: europeZ4, Speed: "cw"}); err != nil {
		t.Fatal(err)
	}
	if proc.pyramidCalls.Load() != 2 {
		t.Fatalf("post-InvalidateAll pyramidCalls = %d, want 2", proc.pyramidCalls.Load())
	}
}

func TestPyramidDetachedFromSingleCallerAbort(t *testing.T) {
	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	proc := &fakePyramidProc{
		name:     "aggregate",
		version:  "4",
		baseZoom: 6,
		delay:    60 * time.Millisecond,
	}
	s := &Service{
		cache: cache,
		procs: map[string]Processor{proc.Name(): proc},
		slots: make(chan struct{}, readOnlyConcurrentRenders),
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	errChA := make(chan error, 1)
	go func() {
		_, err := s.Render(ctxA, "aggregate", Request{Tile: TileID{Z: 4, X: 8, Y: 5}, Speed: "cw"})
		errChA <- err
	}()
	time.Sleep(10 * time.Millisecond)
	cancelA()
	if err := <-errChA; err != context.Canceled {
		t.Fatalf("aborted caller err = %v, want context.Canceled", err)
	}

	// Immediately zooming to z=3 joins the still-running pyramid instead of restarting it.
	if _, err := s.Render(context.Background(), "aggregate", Request{Tile: TileID{Z: 3, X: 4, Y: 2}, Speed: "cw"}); err != nil {
		t.Fatalf("peer z=3 render failed: %v", err)
	}
	if proc.pyramidCalls.Load() != 1 {
		t.Fatalf("pyramid restarted after zoom change: pyramidCalls = %d, want 1", proc.pyramidCalls.Load())
	}
}
