package tiles

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeProc struct {
	name    string
	version string
	delay   time.Duration
	calls   atomic.Int32
	current atomic.Int32
	max     atomic.Int32
}

func (f *fakeProc) Name() string        { return f.name }
func (f *fakeProc) ContentType() string { return "image/png" }
func (f *fakeProc) Version() string     { return f.version }
func (f *fakeProc) Render(ctx context.Context, req Request) (Result, error) {
	f.calls.Add(1)
	now := f.current.Add(1)
	for {
		old := f.max.Load()
		if now <= old || f.max.CompareAndSwap(old, now) {
			break
		}
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			f.current.Add(-1)
			return Result{}, ctx.Err()
		}
	}
	f.current.Add(-1)
	return Result{Body: []byte{byte(req.Tile.X), byte(req.Tile.Y)}, ContentType: "image/png"}, nil
}

func TestSingleflightAndConcurrencyLimit(t *testing.T) {
	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	slow := &fakeProc{name: "aggregate", version: "1", delay: 40 * time.Millisecond}
	s := &Service{
		cache: cache,
		procs: map[string]Processor{slow.Name(): slow},
		slots: make(chan struct{}, maxConcurrentRenders),
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Render(context.Background(), "aggregate", Request{Tile: TileID{Z: 1, X: 1, Y: 1}})
			if err != nil {
				t.Errorf("render: %v", err)
			}
		}()
	}
	wg.Wait()
	if slow.calls.Load() != 1 {
		t.Fatalf("cold tile rendered %d times, want 1", slow.calls.Load())
	}

	other := &fakeProc{name: "other", version: "1", delay: 30 * time.Millisecond}
	s.RegisterProcessor(other)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.Render(context.Background(), "other", Request{Tile: TileID{Z: 2, X: i, Y: 0}})
			if err != nil {
				t.Errorf("render: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if other.max.Load() > maxConcurrentRenders {
		t.Fatalf("concurrent renders %d, limit %d", other.max.Load(), maxConcurrentRenders)
	}
	if other.calls.Load() != 6 {
		t.Fatalf("distinct tiles rendered %d times, want 6", other.calls.Load())
	}
}

func TestInvalidateLeavesNeighbor(t *testing.T) {
	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keep := TileID{Z: 4, X: 1, Y: 1}
	drop := TileID{Z: 4, X: 3, Y: 3}
	keepKey := cacheKey("aggregate", "1", Request{Tile: keep, Speed: "all"})
	dropKey := cacheKey("aggregate", "1", Request{Tile: drop, Speed: "all"})
	if err := cache.Put(keepKey, []byte("keep")); err != nil {
		t.Fatal(err)
	}
	if err := cache.Put(dropKey, []byte("drop")); err != nil {
		t.Fatal(err)
	}
	bounds, ok := TileBounds(drop)
	if !ok {
		t.Fatal("bounds")
	}
	if err := cache.InvalidateBounds(bounds); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.Get(dropKey); ok {
		t.Fatal("invalidated tile is still cached")
	}
	body, ok := cache.Get(keepKey)
	if !ok || string(body) != "keep" {
		t.Fatalf("neighbor cache = %q, ok=%v", body, ok)
	}
}

type fakeGridProc struct {
	name    string
	version string
	calls   atomic.Int32
	grids   map[TileID]*CellGrid
}

func (f *fakeGridProc) Name() string        { return f.name }
func (f *fakeGridProc) ContentType() string { return "image/png" }
func (f *fakeGridProc) Version() string     { return f.version }
func (f *fakeGridProc) Render(ctx context.Context, req Request) (Result, error) {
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
func (f *fakeGridProc) RenderGrid(ctx context.Context, req Request) (*CellGrid, error) {
	f.calls.Add(1)
	if g, ok := f.grids[req.Tile]; ok {
		return g, nil
	}
	return NewCellGrid(0), nil
}
func (f *fakeGridProc) EncodeGrid(g *CellGrid) ([]byte, error) {
	return EncodeCellGridPNG(g)
}

func TestEmptyParentQuadrantShortCircuitAndChildRollup(t *testing.T) {
	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent := TileID{Z: 8, X: 227, Y: 100}
	parentGrid := NewCellGrid(1)
	parentGrid.Set(2, 2, 0.5, 5) // Only NW quadrant (0,0) is occupied.

	proc := &fakeGridProc{
		name:    "aggregate",
		version: "4",
		grids:   map[TileID]*CellGrid{parent: parentGrid},
	}
	s := &Service{
		cache: cache,
		procs: map[string]Processor{proc.Name(): proc},
		slots: make(chan struct{}, maxConcurrentRenders),
	}

	// Render parent tile once -> caches its CellGrid.
	if _, err := s.Render(context.Background(), "aggregate", Request{Tile: parent, Speed: "cw"}); err != nil {
		t.Fatal(err)
	}
	if proc.calls.Load() != 1 {
		t.Fatalf("parent calls = %d, want 1", proc.calls.Load())
	}

	// Child in SE quadrant (1,1) must short-circuit without calling proc.RenderGrid.
	seChild := TileID{Z: 9, X: parent.X*2 + 1, Y: parent.Y*2 + 1}
	res, err := s.Render(context.Background(), "aggregate", Request{Tile: seChild, Speed: "cw"})
	if err != nil {
		t.Fatal(err)
	}
	if proc.calls.Load() != 1 {
		t.Fatalf("empty child quadrant hit backend: calls = %d, want 1", proc.calls.Load())
	}
	if string(res.Body) != string(EmptyTilePNG()) {
		t.Fatal("short-circuited empty child did not return static empty PNG")
	}

	// Deeper descendants inside unoccupied sub-blocks of parent (z+2 and z+5)
	// must also short-circuit directly from the z=8 ancestor without hitting DB.
	// parent has cell (2,2) occupied; at z+2 (shift=2, size=8), cell (2,2) is in
	// sub-block (0,0), so sub-block (1,0) at z=10 is empty.
	deepEmpty10 := TileID{Z: 10, X: parent.X*4 + 1, Y: parent.Y * 4}
	if _, err := s.Render(context.Background(), "aggregate", Request{Tile: deepEmpty10, Speed: "cw"}); err != nil {
		t.Fatal(err)
	}
	// At z+5 (shift=5, size=1), tile offset (3,2) maps to cell (3,2), which is empty.
	deepEmpty13 := TileID{Z: 13, X: parent.X*32 + 3, Y: parent.Y*32 + 2}
	if _, err := s.Render(context.Background(), "aggregate", Request{Tile: deepEmpty13, Speed: "cw"}); err != nil {
		t.Fatal(err)
	}
	if proc.calls.Load() != 1 {
		t.Fatalf("deep empty descendants hit backend: calls = %d, want 1", proc.calls.Load())
	}
	// Tile offset (2,2) at z+5 maps directly to occupied cell (2,2) -> must NOT short-circuit.
	deepOccupied13 := TileID{Z: 13, X: parent.X*32 + 2, Y: parent.Y*32 + 2}
	if !parentGrid.DescendantEmpty(parent, deepEmpty13) {
		t.Fatal("expected DescendantEmpty true for empty cell (3,2) at z+5")
	}
	if parentGrid.DescendantEmpty(parent, deepOccupied13) {
		t.Fatal("expected DescendantEmpty false for occupied cell (2,2) at z+5")
	}
	// Also test shift > 5: z=4 ancestor -> z=10 descendant (shift=6, extra=1).
	coarse := TileID{Z: 4, X: 8, Y: 5}
	coarseGrid := NewCellGrid(1)
	coarseGrid.Set(10, 12, 0.3, 4)
	if coarseGrid.DescendantEmpty(coarse, TileID{Z: 10, X: (coarse.X<<6) + 20, Y: (coarse.Y<<6) + 24}) {
		t.Fatal("expected DescendantEmpty false for z+6 tile inside occupied cell (10,12)")
	}
	if !coarseGrid.DescendantEmpty(coarse, TileID{Z: 10, X: (coarse.X<<6) + 22, Y: (coarse.Y<<6) + 24}) {
		t.Fatal("expected DescendantEmpty true for z+6 tile inside empty cell (11,12)")
	}

	// Now test 4-child rollup: populate all 4 children of a new parent at z=7.
	rollParent := TileID{Z: 7, X: 10, Y: 10}
	for q := 0; q < 4; q++ {
		child := TileID{Z: 8, X: rollParent.X*2 + (q & 1), Y: rollParent.Y*2 + (q >> 1)}
		cg := NewCellGrid(1)
		cg.Set(4, 4, 0.2*float64(q+1), 2)
		proc.grids[child] = cg
		if _, err := s.Render(context.Background(), "aggregate", Request{Tile: child, Speed: "cw"}); err != nil {
			t.Fatal(err)
		}
	}
	callsBefore := proc.calls.Load()
	rolledRes, err := s.Render(context.Background(), "aggregate", Request{Tile: rollParent, Speed: "cw"})
	if err != nil {
		t.Fatal(err)
	}
	if proc.calls.Load() != callsBefore {
		t.Fatalf("4-child rollup hit backend: calls %d -> %d", callsBefore, proc.calls.Load())
	}
	if len(rolledRes.Body) == 0 {
		t.Fatal("empty rolled PNG")
	}
}

func TestSingleflightCallerCancelDoesNotPoisonPeer(t *testing.T) {
	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	slow := &fakeProc{name: "aggregate", version: "1", delay: 80 * time.Millisecond}
	s := &Service{
		cache: cache,
		procs: map[string]Processor{slow.Name(): slow},
		slots: make(chan struct{}, maxConcurrentRenders),
	}
	req := Request{Tile: TileID{Z: 5, X: 3, Y: 4}}

	ctxA, cancelA := context.WithCancel(context.Background())
	errChA := make(chan error, 1)
	go func() {
		_, err := s.Render(ctxA, "aggregate", req)
		errChA <- err
	}()
	time.Sleep(10 * time.Millisecond)

	errChB := make(chan error, 1)
	go func() {
		_, err := s.Render(context.Background(), "aggregate", req)
		errChB <- err
	}()
	time.Sleep(10 * time.Millisecond)

	// Abort caller A mid-flight; caller B must still succeed cleanly.
	cancelA()
	if err := <-errChA; err != context.Canceled {
		t.Fatalf("caller A err = %v, want context.Canceled", err)
	}
	if err := <-errChB; err != nil {
		t.Fatalf("caller B poisoned by caller A cancel: %v", err)
	}
	if slow.calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", slow.calls.Load())
	}
}

func TestSingleflightCancelsImmediatelyWhenAllCallersAbort(t *testing.T) {
	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	canceled := make(chan struct{}, 1)
	proc := &cancelAwareProc{canceled: canceled}
	s := &Service{
		cache: cache,
		procs: map[string]Processor{proc.Name(): proc},
		slots: make(chan struct{}, maxConcurrentRenders),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.Render(ctx, "aggregate", Request{Tile: TileID{Z: 7, X: 2, Y: 3}})
		done <- err
	}()
	time.Sleep(15 * time.Millisecond)
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("caller err = %v, want context.Canceled", err)
	}
	select {
	case <-canceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("abandoned singleflight render was not canceled after last caller left")
	}
}

type cancelAwareProc struct {
	canceled chan struct{}
}

func (c *cancelAwareProc) Name() string        { return "aggregate" }
func (c *cancelAwareProc) ContentType() string { return "image/png" }
func (c *cancelAwareProc) Version() string     { return "1" }
func (c *cancelAwareProc) Render(ctx context.Context, req Request) (Result, error) {
	<-ctx.Done()
	select {
	case c.canceled <- struct{}{}:
	default:
	}
	return Result{}, ctx.Err()
}

type flakyProc struct {
	failUntil int32
	calls     atomic.Int32
}

func (f *flakyProc) Name() string        { return "aggregate" }
func (f *flakyProc) ContentType() string { return "image/png" }
func (f *flakyProc) Version() string     { return "1" }
func (f *flakyProc) Render(ctx context.Context, req Request) (Result, error) {
	n := f.calls.Add(1)
	if n <= f.failUntil {
		return Result{}, errors.New("transient connection reset")
	}
	return Result{Body: []byte("fresh-png"), ContentType: "image/png"}, nil
}

func TestTransientRetryAndStaleFallback(t *testing.T) {
	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// First call fails once, retry succeeds.
	proc := &flakyProc{failUntil: 1}
	s := &Service{
		cache: cache,
		procs: map[string]Processor{proc.Name(): proc},
		slots: make(chan struct{}, maxConcurrentRenders),
	}
	tile := TileID{Z: 6, X: 1, Y: 2}
	res, err := s.Render(context.Background(), "aggregate", Request{Tile: tile})
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if res.Stale || string(res.Body) != "fresh-png" {
		t.Fatalf("unexpected res: stale=%v body=%q", res.Stale, res.Body)
	}
	if proc.calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2 (1 failure + 1 retry)", proc.calls.Load())
	}

	// Invalidate tile (moves copy into stale fallback), then force persistent failures.
	if err := s.InvalidateTiles([]TileID{tile}); err != nil {
		t.Fatal(err)
	}
	proc.failUntil = 100
	staleRes, err := s.Render(context.Background(), "aggregate", Request{Tile: tile})
	if err != nil {
		t.Fatalf("stale fallback failed: %v", err)
	}
	if !staleRes.Stale || string(staleRes.Body) != "fresh-png" {
		t.Fatalf("expected stale fallback, got stale=%v body=%q", staleRes.Stale, staleRes.Body)
	}
}
