package tiles

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWatcherSurgicalInsertInvalidation(t *testing.T) {
	db := openTileDB(t)
	insertPoint(t, db, 1, 0.2, 1_700_000_000, 35.675, 139.745, "tokyo-1", false)
	insertPoint(t, db, 2, 0.3, 1_700_000_000, 51.507, -0.127, "london-1", false)

	svc, err := New(db, "sqlite", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Establish baseline watermark.
	if err := svc.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	tokyoTile, _ := TileAt(35.675, 139.745, 12)
	londonTile, _ := TileAt(51.507, -0.127, 12)

	beforeTokyo, err := svc.Render(context.Background(), "aggregate", Request{Tile: tokyoTile, Speed: "cw"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Render(context.Background(), "aggregate", Request{Tile: londonTile, Speed: "cw"}); err != nil {
		t.Fatal(err)
	}
	londonKey := cacheKey("aggregate", svc.agg.Version(), normalizeRequest(Request{Tile: londonTile, Speed: "cw"}))

	// External writer inserts a much hotter measurement in Tokyo only.
	insertPoint(t, db, 3, 5.0, 1_700_000_100, 35.675, 139.745, "tokyo-2", false)
	if err := svc.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	// London tile must still be cached untouched.
	if _, ok := svc.cache.Get(londonKey); !ok {
		t.Fatal("unrelated London tile was evicted by a Tokyo insert")
	}

	// Tokyo tile must re-render with the new hotter dose.
	afterTokyo, err := svc.Render(context.Background(), "aggregate", Request{Tile: tokyoTile, Speed: "cw"})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(beforeTokyo.Body, afterTokyo.Body) {
		t.Fatal("Tokyo tile did not update after external insert")
	}
}

func TestWatcherExternalDeleteInvalidatesCache(t *testing.T) {
	db := openTileDB(t)
	insertPoint(t, db, 1, 0.8, 1_700_000_000, 35.675, 139.745, "track-del", false)
	if _, err := db.DB.ExecContext(context.Background(), `INSERT INTO tracks (trackID) VALUES (?)`, "track-del"); err != nil {
		t.Fatal(err)
	}

	svc, err := New(db, "sqlite", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	id, _ := TileAt(35.675, 139.745, 12)
	before, err := svc.Render(context.Background(), "aggregate", Request{Tile: id, Speed: "cw"})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(before.Body, EmptyTilePNG()) {
		t.Fatal("expected non-empty tile before delete")
	}

	// Simulate an external server deleting the track.
	if _, err := db.DB.ExecContext(context.Background(), `DELETE FROM markers WHERE trackID = ?`, "track-del"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.ExecContext(context.Background(), `DELETE FROM tracks WHERE trackID = ?`, "track-del"); err != nil {
		t.Fatal(err)
	}
	if err := svc.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	after, err := svc.Render(context.Background(), "aggregate", Request{Tile: id, Speed: "cw"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after.Body, EmptyTilePNG()) {
		t.Fatal("tile was not cleared after external track delete")
	}
}

func TestInvalidateTilesRemovesAncestorsOnlyAndTracksDiskCount(t *testing.T) {
	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := TileID{Z: 13, X: 100, Y: 200}
	parent := TileID{Z: 12, X: 50, Y: 100}
	sibling := TileID{Z: 13, X: 101, Y: 200}

	targetKey := cacheKey("aggregate", "4", Request{Tile: target, Speed: "cw"})
	parentKey := cacheKey("aggregate", "4", Request{Tile: parent, Speed: "cw"})
	siblingKey := cacheKey("aggregate", "4", Request{Tile: sibling, Speed: "cw"})

	for _, k := range []string{targetKey, parentKey, siblingKey} {
		if err := cache.Put(k, []byte("png-"+k)); err != nil {
			t.Fatal(err)
		}
	}
	if got := cache.DiskCount(); got != 3 {
		t.Fatalf("DiskCount = %d, want 3", got)
	}
	if err := cache.InvalidateTiles([]TileID{target}); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.Get(targetKey); ok {
		t.Fatal("target tile remained cached")
	}
	if _, ok := cache.Get(parentKey); ok {
		t.Fatal("ancestor tile remained cached")
	}
	if _, ok := cache.Get(siblingKey); !ok {
		t.Fatal("sibling tile was unexpectedly evicted")
	}
	if got := cache.DiskCount(); got != 1 {
		t.Fatalf("DiskCount after invalidation = %d, want 1", got)
	}
}

func TestHandlerStaleFallbackSetsNoStore(t *testing.T) {
	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	proc := &flakyProc{failUntil: 0}
	svc := &Service{
		cache: cache,
		procs: map[string]Processor{proc.Name(): proc},
		slots: make(chan struct{}, maxConcurrentRenders),
	}
	mux := http.NewServeMux()
	svc.Register(mux)

	url := "/tiles/aggregate/6/1/2.png"
	rr1 := httptest.NewRecorder()
	mux.ServeHTTP(rr1, httptest.NewRequest(http.MethodGet, url, nil))
	if rr1.Code != http.StatusOK {
		t.Fatalf("first status %d", rr1.Code)
	}

	if err := svc.InvalidateTiles([]TileID{{Z: 6, X: 1, Y: 2}}); err != nil {
		t.Fatal(err)
	}
	proc.failUntil = 100

	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, httptest.NewRequest(http.MethodGet, url, nil))
	if rr2.Code != http.StatusOK {
		t.Fatalf("stale fallback status %d, want 200", rr2.Code)
	}
	if rr2.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("stale Cache-Control = %q, want no-store", rr2.Header().Get("Cache-Control"))
	}
}
