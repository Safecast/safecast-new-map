package tiles

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"safecast-new-map/pkg/database"
)

const (
	maxConcurrentRenders      = 6
	readOnlyConcurrentRenders = 3
	renderTimeout             = 60 * time.Second
	renderRetryDelay          = 250 * time.Millisecond
	slowRenderLogFloor        = 500 * time.Millisecond
)

// Service caches processor output and limits how many cold tiles generate at once.
type Service struct {
	cache         *Cache
	procs         map[string]Processor
	agg           *Aggregate
	flight        flight
	pyramidFlight flight
	slots         chan struct{}
}

// New builds a service that serves the aggregate processor from db.
// cacheDir is created if it does not exist. It is not a database file.
func New(db *database.Database, dbType, cacheDir string) (*Service, error) {
	cache, err := OpenCache(cacheDir)
	if err != nil {
		return nil, err
	}
	agg := &Aggregate{DB: db, DBType: dbType}
	limit := maxConcurrentRenders
	if db != nil && db.ReadOnly {
		// Leave one connection in the 4-connection read-only pool free for
		// fast probes, date spans, and watermark checks.
		limit = readOnlyConcurrentRenders
	}
	s := &Service{
		cache: cache,
		procs: map[string]Processor{agg.Name(): agg},
		agg:   agg,
		slots: make(chan struct{}, limit),
	}
	return s, nil
}

// RegisterProcessor adds or replaces a processor. Tests use it to avoid a database.
func (s *Service) RegisterProcessor(p Processor) {
	if s.procs == nil {
		s.procs = map[string]Processor{}
	}
	s.procs[p.Name()] = p
}

// Render returns the cached tile, derives it from cached ancestor/child grids
// when mathematically exact, or generates it once for this key. The shared
// render context stays alive while any caller is still waiting, and cancels
// immediately once all callers abandon the tile (e.g. during rapid zooms).
func (s *Service) Render(ctx context.Context, name string, req Request) (Result, error) {
	p, ok := s.procs[name]
	if !ok {
		return Result{}, ErrUnknownProcessor
	}
	req = normalizeRequest(req)
	key := cacheKey(name, p.Version(), req)
	if body, ok := s.cache.Get(key); ok {
		return Result{Body: body, ContentType: p.ContentType()}, nil
	}
	gp, isGrid := p.(GridProcessor)
	if isGrid {
		if res, ok := s.tryGridFastPath(name, gp, req, key); ok {
			return res, nil
		}
	}

	// Country/continent/world zooms (z <= PyramidZoom) use a single coalesced
	// sequential pass when cold, and surgical child rollups when warm.
	if pp, isPyramid := p.(PyramidProcessor); isPyramid && pp.PyramidZoom() >= 0 && req.Tile.Z <= pp.PyramidZoom() {
		if !s.hasPyramid(name, p.Version(), req) {
			if err := s.ensurePyramid(ctx, name, pp, req); err != nil {
				return s.staleOrError(key, p.ContentType(), err)
			}
			if res, ok := s.tryGridFastPath(name, gp, req, key); ok {
				return res, nil
			}
		} else if req.Tile.Z < pp.PyramidZoom() {
			return s.renderSurgicalRollup(ctx, name, gp, req, key)
		}
	}

	return s.flight.Do(ctx, key, func(runCtx context.Context) (Result, error) {
		if body, ok := s.cache.Get(key); ok {
			return Result{Body: body, ContentType: p.ContentType()}, nil
		}
		if isGrid {
			if res, ok := s.tryGridFastPath(name, gp, req, key); ok {
				return res, nil
			}
		}

		renderCtx, cancel := context.WithTimeout(runCtx, renderTimeout)
		defer cancel()

		select {
		case s.slots <- struct{}{}:
		case <-renderCtx.Done():
			return s.staleOrError(key, p.ContentType(), renderCtx.Err())
		}
		defer func() { <-s.slots }()

		start := time.Now()
		res, grid, err := s.renderWithRetry(renderCtx, p, gp, req)
		if err != nil {
			return s.staleOrError(key, p.ContentType(), err)
		}
		if elapsed := time.Since(start); elapsed >= slowRenderLogFloor {
			cells := 0
			if grid != nil {
				cells = len(grid.Entries)
			}
			log.Printf("tiles: slow render %d/%d/%d speed=%s took=%s cells=%d",
				req.Tile.Z, req.Tile.X, req.Tile.Y, req.Speed, elapsed.Round(time.Millisecond), cells)
		}
		if res.ContentType == "" {
			res.ContentType = p.ContentType()
		}
		if grid != nil {
			_ = s.cache.PutGrid(key, grid)
		}
		if err := s.cache.Put(key, res.Body); err != nil {
			return Result{}, err
		}
		return res, nil
	})
}

func (s *Service) renderWithRetry(ctx context.Context, p Processor, gp GridProcessor, req Request) (Result, *CellGrid, error) {
	res, grid, err := renderOnce(ctx, p, gp, req)
	// Never retry timeouts or caller cancellations — retrying a slow 45s query
	// doubles DB load and starves subsequent tiles on small connection pools.
	if err == nil ||
		errors.Is(err, ErrUnknownProcessor) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		ctx.Err() != nil {
		return res, grid, err
	}
	timer := time.NewTimer(renderRetryDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return Result{}, nil, err
	}
	return renderOnce(ctx, p, gp, req)
}

func renderOnce(ctx context.Context, p Processor, gp GridProcessor, req Request) (Result, *CellGrid, error) {
	if gp != nil {
		grid, err := gp.RenderGrid(ctx, req)
		if err != nil {
			return Result{}, nil, err
		}
		body, err := gp.EncodeGrid(grid)
		if err != nil {
			return Result{}, nil, err
		}
		return Result{Body: body, ContentType: gp.ContentType()}, grid, nil
	}
	res, err := p.Render(ctx, req)
	return res, nil, err
}

func (s *Service) staleOrError(key, contentType string, err error) (Result, error) {
	if errors.Is(err, context.Canceled) {
		return Result{}, err
	}
	if staleBody, ok := s.cache.GetStale(key); ok {
		return Result{Body: staleBody, ContentType: contentType, Stale: true}, nil
	}
	return Result{}, err
}

// tryGridFastPath resolves req without touching the database when either:
// 0. The tile's own CellGrid is already cached (e.g. populated by a pyramid),
// 1. A cached ancestor tile proves req's area has zero occupied cells, or
// 2. All four z+1 child tiles have cached CellGrids that roll up exactly.
func (s *Service) tryGridFastPath(name string, gp GridProcessor, req Request, key string) (Result, bool) {
	if s.cache == nil {
		return Result{}, false
	}

	// Fast path 0: own cached CellGrid (PNG encoded on demand).
	if cg, ok := s.cache.GetGrid(key); ok {
		if body, err := gp.EncodeGrid(cg); err == nil {
			_ = s.cache.Put(key, body)
			return Result{Body: body, ContentType: gp.ContentType()}, true
		}
	}

	// Fast path 1: empty ancestor / empty ancestor sub-region short-circuit.
	// Walks from immediate parent upward so a single cached coarse tile proves
	// emptiness for every unpopulated descendant down to MaxOverviewZoom.
	if req.Tile.Z > 0 {
		cur := req.Tile
		for cur.Z > 0 {
			parent := TileID{Z: cur.Z - 1, X: cur.X >> 1, Y: cur.Y >> 1}
			parentReq := req
			parentReq.Tile = parent
			parentKey := cacheKey(name, gp.Version(), parentReq)
			if pg, ok := s.cache.GetGrid(parentKey); ok {
				if pg.DescendantEmpty(parent, req.Tile) {
					empty := NewCellGrid(0)
					body := EmptyTilePNG()
					_ = s.cache.PutGrid(key, empty)
					_ = s.cache.Put(key, body)
					return Result{Body: body, ContentType: gp.ContentType()}, true
				}
				break
			}
			cur = parent
		}
	}

	// Fast path 2: exact 4-child parent rollup.
	if req.Tile.Z < MaxOverviewZoom {
		var children [4]*CellGrid
		allPresent := true
		for q := 0; q < 4; q++ {
			childReq := req
			childReq.Tile = TileID{
				Z: req.Tile.Z + 1,
				X: req.Tile.X*2 + (q & 1),
				Y: req.Tile.Y*2 + (q >> 1),
			}
			childKey := cacheKey(name, gp.Version(), childReq)
			cg, ok := s.cache.GetGrid(childKey)
			if !ok {
				allPresent = false
				break
			}
			children[q] = cg
		}
		if allPresent {
			rolled := RollupChildren(children)
			body, err := gp.EncodeGrid(rolled)
			if err == nil {
				_ = s.cache.PutGrid(key, rolled)
				_ = s.cache.Put(key, body)
				return Result{Body: body, ContentType: gp.ContentType()}, true
			}
		}
	}

	return Result{}, false
}

// hasPyramid reports whether the z=0..PyramidZoom() pyramid for this filter
// already exists in cache. Checking 0/0/0 and all four z=1 tiles stays true
// even after a surgical single-track invalidation removes one dirty branch.
func (s *Service) hasPyramid(name, version string, req Request) bool {
	if s.cache == nil {
		return false
	}
	probe := req
	for _, id := range [...]TileID{
		{Z: 0, X: 0, Y: 0},
		{Z: 1, X: 0, Y: 0},
		{Z: 1, X: 1, Y: 0},
		{Z: 1, X: 0, Y: 1},
		{Z: 1, X: 1, Y: 1},
	} {
		probe.Tile = id
		if _, ok := s.cache.GetGrid(cacheKey(name, version, probe)); ok {
			return true
		}
	}
	return false
}

// ensurePyramid runs a single coalesced world-pyramid build for req's filter
// and stores all z=0..PyramidZoom() CellGrids into the cache (deepest zooms
// first so concurrent callers never observe hasPyramid==true before z=2..base
// grids are written).
func (s *Service) ensurePyramid(ctx context.Context, name string, pp PyramidProcessor, req Request) error {
	pKey := fmt.Sprintf("pyramid:%s:%s:%d:%d:%s", name, pp.Version(), req.From, req.To, req.Speed)
	_, err := s.pyramidFlight.DoDetached(ctx, pKey, func(runCtx context.Context) (Result, error) {
		if s.hasPyramid(name, pp.Version(), req) {
			return Result{}, nil
		}
		buildCtx, cancel := context.WithTimeout(runCtx, renderTimeout)
		defer cancel()

		select {
		case s.slots <- struct{}{}:
		case <-buildCtx.Done():
			return Result{}, buildCtx.Err()
		}
		defer func() { <-s.slots }()

		grids, err := pp.RenderPyramid(buildCtx, req.From, req.To, req.Speed)
		if err != nil {
			return Result{}, err
		}
		baseZoom := pp.PyramidZoom()
		tileReq := req
		for z := baseZoom; z >= 0; z-- {
			for id, g := range grids {
				if id.Z != z {
					continue
				}
				tileReq.Tile = id
				_ = s.cache.PutGrid(cacheKey(name, pp.Version(), tileReq), g)
			}
		}
		return Result{}, nil
	})
	return err
}

// renderSurgicalRollup rebuilds an invalidated coarse tile (z < PyramidZoom) by
// refreshing only its missing z+1 children down to PyramidZoom and rolling up
// in memory. It deliberately does not acquire s.slots so recursive child renders
// cannot deadlock the slot pool.
func (s *Service) renderSurgicalRollup(ctx context.Context, name string, gp GridProcessor, req Request, key string) (Result, error) {
	return s.flight.Do(ctx, key, func(runCtx context.Context) (Result, error) {
		if body, ok := s.cache.Get(key); ok {
			return Result{Body: body, ContentType: gp.ContentType()}, nil
		}
		if res, ok := s.tryGridFastPath(name, gp, req, key); ok {
			return res, nil
		}

		var children [4]*CellGrid
		for q := 0; q < 4; q++ {
			childReq := req
			childReq.Tile = TileID{
				Z: req.Tile.Z + 1,
				X: req.Tile.X*2 + (q & 1),
				Y: req.Tile.Y*2 + (q >> 1),
			}
			childKey := cacheKey(name, gp.Version(), childReq)
			if cg, ok := s.cache.GetGrid(childKey); ok {
				children[q] = cg
				continue
			}
			if _, err := s.Render(runCtx, name, childReq); err != nil {
				return s.staleOrError(key, gp.ContentType(), err)
			}
			cg, ok := s.cache.GetGrid(childKey)
			if !ok {
				cg = NewCellGrid(0)
			}
			children[q] = cg
		}

		rolled := RollupChildren(children)
		body, err := gp.EncodeGrid(rolled)
		if err != nil {
			return Result{}, err
		}
		_ = s.cache.PutGrid(key, rolled)
		if err := s.cache.Put(key, body); err != nil {
			return Result{}, err
		}
		return Result{Body: body, ContentType: gp.ContentType()}, nil
	})
}

// InvalidateBounds drops cached overview tiles that meet b.
// Tiles that do not meet b stay on disk.
func (s *Service) InvalidateBounds(b Bounds) error {
	if s == nil {
		return nil
	}
	if s.agg != nil {
		s.agg.ResetSpanCache()
	}
	if s.cache == nil {
		return nil
	}
	return s.cache.InvalidateBounds(b)
}

// InvalidateTiles drops only the listed tiles and their z=0..z-1 ancestors.
func (s *Service) InvalidateTiles(tiles []TileID) error {
	if s == nil {
		return nil
	}
	if s.agg != nil {
		s.agg.ResetSpanCache()
	}
	if s.cache == nil {
		return nil
	}
	return s.cache.InvalidateTiles(tiles)
}

// InvalidateAll drops every cached overview tile and CellGrid.
func (s *Service) InvalidateAll() error {
	if s == nil {
		return nil
	}
	if s.agg != nil {
		s.agg.ResetSpanCache()
	}
	if s.cache == nil {
		return nil
	}
	return s.cache.InvalidateAll()
}
