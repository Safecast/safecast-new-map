package tiles

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"sync"
)

const totalCells = cellsPerAxis * cellsPerAxis

// CellEntry is one occupied cell in a tile's 32x32 aggregation grid.
type CellEntry struct {
	Index uint16
	Dose  float64
	Count int
}

// CellGrid holds the compact aggregation of one tile: only occupied cells plus
// a 128-byte occupancy bitmask for O(1) quadrant emptiness checks.
type CellGrid struct {
	Mask    [totalCells / 8]byte
	Entries []CellEntry
}

// NewCellGrid creates an empty CellGrid with optional preallocated capacity.
func NewCellGrid(capHint int) *CellGrid {
	g := &CellGrid{}
	if capHint > 0 {
		g.Entries = make([]CellEntry, 0, capHint)
	}
	return g
}

// Empty reports whether the tile has zero occupied cells.
func (g *CellGrid) Empty() bool {
	return g == nil || len(g.Entries) == 0
}

// Set marks local cell (lx, ly) as occupied with dose and count.
// Callers must pass each (lx, ly) at most once.
func (g *CellGrid) Set(lx, ly int, dose float64, count int) {
	if lx < 0 || ly < 0 || lx >= cellsPerAxis || ly >= cellsPerAxis || count <= 0 {
		return
	}
	idx := uint16(ly*cellsPerAxis + lx)
	g.Mask[idx>>3] |= 1 << (idx & 7)
	g.Entries = append(g.Entries, CellEntry{Index: idx, Dose: dose, Count: count})
}

// Has reports whether local cell (lx, ly) is occupied.
func (g *CellGrid) Has(lx, ly int) bool {
	if g == nil || lx < 0 || ly < 0 || lx >= cellsPerAxis || ly >= cellsPerAxis {
		return false
	}
	idx := ly*cellsPerAxis + lx
	return g.Mask[idx>>3]&(1<<(idx&7)) != 0
}

// QuadrantEmpty reports whether all 16x16 cells in child quadrant (qx, qy)
// are unoccupied, where qx and qy are 0 or 1 (child.X&1, child.Y&1).
// If true, the corresponding child tile at z+1 is guaranteed to have zero points.
func (g *CellGrid) QuadrantEmpty(qx, qy int) bool {
	if g == nil {
		return false
	}
	if len(g.Entries) == 0 {
		return true
	}
	if qx < 0 || qx > 1 || qy < 0 || qy > 1 {
		return false
	}
	// Each row of 32 cells occupies 4 bytes (bytes 0..1 for qx=0, bytes 2..3 for qx=1).
	yStart := qy * (cellsPerAxis / 2)
	yEnd := yStart + (cellsPerAxis / 2)
	byteOff := qx * 2
	for ly := yStart; ly < yEnd; ly++ {
		base := ly*4 + byteOff
		if g.Mask[base] != 0 || g.Mask[base+1] != 0 {
			return false
		}
	}
	return true
}

// DescendantEmpty reports whether the sub-region of ancestor covered by
// descendant has zero occupied cells. Because CellPixels divides TileSize by
// 32 (2^5), an ancestor's 32x32 bitmask proves emptiness for every descendant
// down to z+5 (sub-blocks of 16, 8, 4, 2, 1 cells) and beyond z+5 (where the
// entire descendant tile lies inside a single ancestor cell).
func (g *CellGrid) DescendantEmpty(ancestor, descendant TileID) bool {
	if g == nil {
		return false
	}
	if len(g.Entries) == 0 {
		return true
	}
	if descendant.Z <= ancestor.Z {
		return false
	}
	shift := uint(descendant.Z - ancestor.Z)
	if (descendant.X>>shift) != ancestor.X || (descendant.Y>>shift) != ancestor.Y {
		return false
	}
	if shift == 1 {
		return g.QuadrantEmpty(descendant.X&1, descendant.Y&1)
	}
	if shift <= 5 {
		size := cellsPerAxis >> shift
		x0 := (descendant.X - (ancestor.X << shift)) * size
		y0 := (descendant.Y - (ancestor.Y << shift)) * size
		for ly := y0; ly < y0+size; ly++ {
			for lx := x0; lx < x0+size; lx++ {
				if g.Has(lx, ly) {
					return false
				}
			}
		}
		return true
	}
	extra := shift - 5
	lx := (descendant.X >> extra) - (ancestor.X << 5)
	ly := (descendant.Y >> extra) - (ancestor.Y << 5)
	return !g.Has(lx, ly)
}

// CellGridFromGrid extracts a compact CellGrid from a full binned Grid.
func CellGridFromGrid(g Grid) *CellGrid {
	out := NewCellGrid(64)
	for ly := 0; ly < cellsPerAxis; ly++ {
		for lx := 0; lx < cellsPerAxis; lx++ {
			c := g.Cells[ly*cellsPerAxis+lx]
			if c.Occupied {
				out.Set(lx, ly, c.Dose, c.Count)
			}
		}
	}
	return out
}

// RollupChildren merges four child tiles at z+1 (ordered NW, NE, SW, SE:
// (2x,2y), (2x+1,2y), (2x,2y+1), (2x+1,2y+1)) into their exact parent CellGrid
// at zoom z. Because CellPixels divides TileSize, each parent cell is the
// exact disjoint union of a 2x2 block of child cells.
func RollupChildren(children [4]*CellGrid) *CellGrid {
	var doses [totalCells]float64
	var counts [totalCells]int
	var occupied [totalCells]bool
	occCount := 0

	for q, ch := range children {
		if ch == nil || len(ch.Entries) == 0 {
			continue
		}
		qx := q & 1
		qy := q >> 1
		for _, e := range ch.Entries {
			clx := int(e.Index) % cellsPerAxis
			cly := int(e.Index) / cellsPerAxis
			plx := qx*(cellsPerAxis/2) + clx/2
			ply := qy*(cellsPerAxis/2) + cly/2
			pidx := ply*cellsPerAxis + plx
			if !occupied[pidx] {
				occupied[pidx] = true
				doses[pidx] = e.Dose
				counts[pidx] = e.Count
				occCount++
			} else {
				if e.Dose > doses[pidx] {
					doses[pidx] = e.Dose
				}
				counts[pidx] += e.Count
			}
		}
	}

	out := NewCellGrid(occCount)
	if occCount == 0 {
		return out
	}
	for pidx := 0; pidx < totalCells; pidx++ {
		if !occupied[pidx] {
			continue
		}
		out.Set(pidx%cellsPerAxis, pidx/cellsPerAxis, doses[pidx], counts[pidx])
	}
	return out
}

var (
	emptyPNGOnce  sync.Once
	emptyPNGBytes []byte
)

// EmptyTilePNG returns a fresh copy of a pre-encoded fully transparent 256x256 PNG.
func EmptyTilePNG() []byte {
	emptyPNGOnce.Do(func() {
		pal := color.Palette{color.NRGBA{0, 0, 0, 0}}
		img := image.NewPaletted(image.Rect(0, 0, TileSize, TileSize), pal)
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			panic(fmt.Sprintf("tiles: encode static empty png: %v", err))
		}
		emptyPNGBytes = buf.Bytes()
	})
	return append([]byte(nil), emptyPNGBytes...)
}

// EncodeCellGridPNG paints each occupied cell in g as a solid CellPixels square.
// Empty grids return the pre-encoded transparent PNG without allocating an image.
func EncodeCellGridPNG(g *CellGrid) ([]byte, error) {
	if g.Empty() {
		return EmptyTilePNG(), nil
	}
	pal := color.Palette{color.NRGBA{0, 0, 0, 0}}
	indexOf := map[[4]uint8]uint8{}
	img := image.NewPaletted(image.Rect(0, 0, TileSize, TileSize), pal)
	for _, e := range g.Entries {
		cr, cg, cb := ColorForDose(e.Dose)
		ca := quantizeAlpha(alphaForCount(e.Count))
		key := [4]uint8{cr, cg, cb, ca}
		idx, ok := indexOf[key]
		if !ok {
			if len(img.Palette) >= 256 {
				idx = nearest(img.Palette, cr, cg, cb, ca)
			} else {
				idx = uint8(len(img.Palette))
				img.Palette = append(img.Palette, color.NRGBA{R: cr, G: cg, B: cb, A: ca})
				indexOf[key] = idx
			}
		}
		lx := int(e.Index) % cellsPerAxis
		ly := int(e.Index) / cellsPerAxis
		x0 := lx * CellPixels
		y0 := ly * CellPixels
		for y := y0; y < y0+CellPixels; y++ {
			for x := x0; x < x0+CellPixels; x++ {
				img.SetColorIndex(x, y, idx)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("tiles: encode png: %w", err)
	}
	return buf.Bytes(), nil
}

const gridBinaryVersion = 1

// EncodeGridBinary serializes a CellGrid into a compact binary representation
// (3 bytes for an empty tile, 3 + 14*N bytes for N occupied cells).
func EncodeGridBinary(g *CellGrid) []byte {
	n := 0
	if g != nil {
		n = len(g.Entries)
	}
	buf := make([]byte, 3+n*14)
	buf[0] = gridBinaryVersion
	binary.LittleEndian.PutUint16(buf[1:3], uint16(n))
	off := 3
	if g != nil {
		for _, e := range g.Entries {
			binary.LittleEndian.PutUint16(buf[off:off+2], e.Index)
			binary.LittleEndian.PutUint64(buf[off+2:off+10], math.Float64bits(e.Dose))
			cnt := e.Count
			if cnt < 0 {
				cnt = 0
			}
			binary.LittleEndian.PutUint32(buf[off+10:off+14], uint32(cnt))
			off += 14
		}
	}
	return buf
}

// DecodeGridBinary reconstructs a CellGrid from bytes written by EncodeGridBinary.
func DecodeGridBinary(b []byte) (*CellGrid, bool) {
	if len(b) < 3 || b[0] != gridBinaryVersion {
		return nil, false
	}
	n := int(binary.LittleEndian.Uint16(b[1:3]))
	if n > totalCells || len(b) != 3+n*14 {
		return nil, false
	}
	g := NewCellGrid(n)
	off := 3
	for i := 0; i < n; i++ {
		idx := binary.LittleEndian.Uint16(b[off : off+2])
		if int(idx) >= totalCells {
			return nil, false
		}
		dose := math.Float64frombits(binary.LittleEndian.Uint64(b[off+2 : off+10]))
		cnt := int(binary.LittleEndian.Uint32(b[off+10 : off+14]))
		g.Set(int(idx)%cellsPerAxis, int(idx)/cellsPerAxis, dose, cnt)
		off += 14
	}
	return g, true
}
