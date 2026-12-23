package tiles

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
)

const (
	maxMemoryTiles = 4096
	maxMemoryGrids = 8192
	maxStaleTiles  = 1024
	maxDiskTiles   = 20000
	watermarkFile  = "watermark.json"
	gridSuffix     = ".grid"
)

// Watermark records the last observed database state so restarts can catch up
// on external writes that happened while the server was offline.
type Watermark struct {
	MaxID   int64 `json:"maxID"`
	Deletes int64 `json:"deletes"`
	Updates int64 `json:"updates"`
	Tracks  int64 `json:"tracks"`
}

// Cache stores rendered tiles and compact CellGrids in memory and on disk.
// The directory is not part of the source database. Entries stay until
// invalidation removes them or the disk cap evicts the oldest files.
type Cache struct {
	dir       string
	mem       *lru.Cache[string, []byte]
	grids     *lru.Cache[string, *CellGrid]
	stale     *lru.Cache[string, []byte]
	diskCount int
	mu        sync.Mutex
}

// OpenCache creates dir if needed and returns a cache rooted there.
func OpenCache(dir string) (*Cache, error) {
	if dir == "" {
		return nil, fmt.Errorf("tiles: cache directory is empty")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("tiles: create cache dir: %w", err)
	}
	mem, err := lru.New[string, []byte](maxMemoryTiles)
	if err != nil {
		return nil, fmt.Errorf("tiles: memory cache: %w", err)
	}
	grids, err := lru.New[string, *CellGrid](maxMemoryGrids)
	if err != nil {
		return nil, fmt.Errorf("tiles: grid cache: %w", err)
	}
	stale, err := lru.New[string, []byte](maxStaleTiles)
	if err != nil {
		return nil, fmt.Errorf("tiles: stale cache: %w", err)
	}
	c := &Cache{
		dir:       dir,
		mem:       mem,
		grids:     grids,
		stale:     stale,
		diskCount: countTileFiles(dir),
	}
	return c, nil
}

// DiskCount returns the tracked number of cached tile PNGs on disk.
func (c *Cache) DiskCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.diskCount
}

// Get returns a copy of the cached PNG bytes.
func (c *Cache) Get(key string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if body, ok := c.mem.Get(key); ok {
		return append([]byte(nil), body...), true
	}
	body, err := os.ReadFile(c.path(key))
	if err != nil {
		return nil, false
	}
	c.mem.Add(key, append([]byte(nil), body...))
	return body, true
}

// GetStale returns a previously invalidated copy of key for last-resort
// fallback when a live re-render fails during a transient database outage.
func (c *Cache) GetStale(key string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	body, ok := c.stale.Get(key)
	if !ok {
		return nil, false
	}
	return append([]byte(nil), body...), true
}

// Put stores PNG bytes under key. Eviction only walks disk when diskCount
// exceeds maxDiskTiles instead of walking the cache directory on every write.
func (c *Cache) Put(key string, body []byte) error {
	if c == nil {
		return fmt.Errorf("tiles: cache is nil")
	}
	stored := append([]byte(nil), body...)
	path := c.path(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	_, statErr := os.Stat(path)
	isNew := os.IsNotExist(statErr)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("tiles: create tile dir: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, stored, 0o644); err != nil {
		return fmt.Errorf("tiles: write tile: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("tiles: rename tile: %w", err)
	}
	if isNew {
		c.diskCount++
	}
	c.mem.Add(key, stored)
	c.stale.Remove(key)
	if c.diskCount > maxDiskTiles {
		c.evictOldestLocked()
	}
	return nil
}

// GetGrid returns the cached compact CellGrid for key from memory or disk.
func (c *Cache) GetGrid(key string) (*CellGrid, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if g, ok := c.grids.Get(key); ok {
		return g, true
	}
	raw, err := os.ReadFile(c.path(key) + gridSuffix)
	if err != nil {
		return nil, false
	}
	g, ok := DecodeGridBinary(raw)
	if !ok {
		return nil, false
	}
	c.grids.Add(key, g)
	return g, true
}

// PutGrid stores a compact CellGrid under key in memory and beside the PNG on disk.
func (c *Cache) PutGrid(key string, g *CellGrid) error {
	if c == nil || g == nil {
		return nil
	}
	raw := EncodeGridBinary(g)
	path := c.path(key) + gridSuffix
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("tiles: create grid dir: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("tiles: write grid: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("tiles: rename grid: %w", err)
	}
	c.grids.Add(key, g)
	return nil
}

// InvalidateTiles drops only the listed tiles and all of their ancestors up to
// zoom 0 in O(T * (MaxOverviewZoom + 1)) without walking unrelated cache dirs.
func (c *Cache) InvalidateTiles(tiles []TileID) error {
	if c == nil || len(tiles) == 0 {
		return nil
	}
	affected := make(map[TileID]struct{}, len(tiles)*4)
	for _, t := range tiles {
		if t.Z < 0 || t.Z > MaxOverviewZoom {
			continue
		}
		cur := t
		for cur.Z >= 0 {
			if _, seen := affected[cur]; seen {
				break
			}
			affected[cur] = struct{}{}
			if cur.Z == 0 {
				break
			}
			cur = TileID{Z: cur.Z - 1, X: cur.X >> 1, Y: cur.Y >> 1}
		}
	}
	if len(affected) == 0 {
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range c.mem.Keys() {
		id, ok := tileIDFromKey(key)
		if !ok {
			continue
		}
		if _, hit := affected[id]; hit {
			if body, exists := c.mem.Peek(key); exists {
				c.stale.Add(key, body)
			}
			c.mem.Remove(key)
		}
	}
	for _, key := range c.grids.Keys() {
		id, ok := tileIDFromKey(key)
		if !ok {
			continue
		}
		if _, hit := affected[id]; hit {
			c.grids.Remove(key)
		}
	}
	for id := range affected {
		tileDir := filepath.Join(c.dir, strconv.Itoa(id.Z), strconv.Itoa(id.X), strconv.Itoa(id.Y))
		removed := countTileFilesInDir(tileDir)
		if err := os.RemoveAll(tileDir); err != nil {
			return fmt.Errorf("tiles: remove tile %d/%d/%d: %w", id.Z, id.X, id.Y, err)
		}
		c.diskCount -= removed
		if c.diskCount < 0 {
			c.diskCount = 0
		}
	}
	return nil
}

// InvalidateBounds drops every cached variant whose tile meets b.
// Variants differ by day window and speed, so the whole tile directory goes.
func (c *Cache) InvalidateBounds(b Bounds) error {
	// An inverted box means the caller had no points. A single-point upload
	// has equal edges and still has to drop the tile under that point.
	if c == nil || b.MinLat > b.MaxLat || b.MinLon > 180 || b.MaxLon < -180 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range c.mem.Keys() {
		id, ok := tileIDFromKey(key)
		if !ok {
			continue
		}
		tb, ok := TileBounds(id)
		if ok && Overlaps(tb, b) {
			if body, exists := c.mem.Peek(key); exists {
				c.stale.Add(key, body)
			}
			c.mem.Remove(key)
		}
	}
	for _, key := range c.grids.Keys() {
		id, ok := tileIDFromKey(key)
		if !ok {
			continue
		}
		tb, ok := TileBounds(id)
		if ok && Overlaps(tb, b) {
			c.grids.Remove(key)
		}
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return fmt.Errorf("tiles: read cache: %w", err)
	}
	for _, zent := range entries {
		if !zent.IsDir() {
			continue
		}
		z, err := strconv.Atoi(zent.Name())
		if err != nil {
			continue
		}
		xs, err := os.ReadDir(filepath.Join(c.dir, zent.Name()))
		if err != nil {
			return fmt.Errorf("tiles: read zoom dir: %w", err)
		}
		for _, xent := range xs {
			if !xent.IsDir() {
				continue
			}
			x, err := strconv.Atoi(xent.Name())
			if err != nil {
				continue
			}
			ys, err := os.ReadDir(filepath.Join(c.dir, zent.Name(), xent.Name()))
			if err != nil {
				return fmt.Errorf("tiles: read x dir: %w", err)
			}
			for _, yent := range ys {
				if !yent.IsDir() {
					continue
				}
				y, err := strconv.Atoi(yent.Name())
				if err != nil {
					continue
				}
				id := TileID{Z: z, X: x, Y: y}
				tb, ok := TileBounds(id)
				if !ok || !Overlaps(tb, b) {
					continue
				}
				tileDir := filepath.Join(c.dir, zent.Name(), xent.Name(), yent.Name())
				removed := countTileFilesInDir(tileDir)
				if err := os.RemoveAll(tileDir); err != nil {
					return fmt.Errorf("tiles: remove tile: %w", err)
				}
				c.diskCount -= removed
				if c.diskCount < 0 {
					c.diskCount = 0
				}
			}
		}
	}
	return nil
}

// InvalidateAll drops every cached tile and CellGrid while retaining memory
// entries in the last-resort stale cache and leaving watermark.json untouched.
func (c *Cache) InvalidateAll() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range c.mem.Keys() {
		if body, exists := c.mem.Peek(key); exists {
			c.stale.Add(key, body)
		}
	}
	c.mem.Purge()
	c.grids.Purge()
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return fmt.Errorf("tiles: read cache: %w", err)
	}
	for _, zent := range entries {
		if !zent.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(zent.Name()); err != nil {
			continue
		}
		if err := os.RemoveAll(filepath.Join(c.dir, zent.Name())); err != nil {
			return fmt.Errorf("tiles: remove zoom dir %s: %w", zent.Name(), err)
		}
	}
	c.diskCount = 0
	return nil
}

// LoadWatermark reads watermark.json from the cache directory if present.
func (c *Cache) LoadWatermark() (Watermark, bool) {
	if c == nil {
		return Watermark{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, err := os.ReadFile(filepath.Join(c.dir, watermarkFile))
	if err != nil {
		return Watermark{}, false
	}
	var w Watermark
	if err := json.Unmarshal(raw, &w); err != nil {
		return Watermark{}, false
	}
	return w, true
}

// SaveWatermark atomically writes watermark.json to the cache directory.
func (c *Cache) SaveWatermark(w Watermark) error {
	if c == nil {
		return nil
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return fmt.Errorf("tiles: marshal watermark: %w", err)
	}
	path := filepath.Join(c.dir, watermarkFile)
	tmp := path + ".tmp"
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("tiles: write watermark: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("tiles: rename watermark: %w", err)
	}
	return nil
}

func (c *Cache) path(key string) string {
	return filepath.Join(c.dir, filepath.FromSlash(key))
}

func isTilePayloadFile(name string) bool {
	if name == watermarkFile || strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, gridSuffix) {
		return false
	}
	return true
}

func countTileFiles(dir string) int {
	n := 0
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !isTilePayloadFile(d.Name()) {
			return nil
		}
		n++
		return nil
	})
	return n
}

func countTileFilesInDir(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && isTilePayloadFile(e.Name()) {
			n++
		}
	}
	return n
}

func (c *Cache) evictOldestLocked() {
	type aged struct {
		path string
		mod  time.Time
	}
	var files []aged
	_ = filepath.WalkDir(c.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !isTilePayloadFile(d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		files = append(files, aged{path: path, mod: info.ModTime()})
		return nil
	})
	c.diskCount = len(files)
	if len(files) <= maxDiskTiles {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	keep := maxDiskTiles * 9 / 10
	for i := 0; i < len(files)-keep; i++ {
		_ = os.Remove(files[i].path)
		_ = os.Remove(files[i].path + gridSuffix)
		rel, err := filepath.Rel(c.dir, files[i].path)
		if err == nil {
			key := filepath.ToSlash(rel)
			c.mem.Remove(key)
			c.grids.Remove(key)
		}
	}
	c.diskCount = keep
}

func tileIDFromKey(key string) (TileID, bool) {
	parts := strings.Split(key, "/")
	if len(parts) < 3 {
		return TileID{}, false
	}
	z, err1 := strconv.Atoi(parts[0])
	x, err2 := strconv.Atoi(parts[1])
	y, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return TileID{}, false
	}
	return TileID{Z: z, X: x, Y: y}, true
}
