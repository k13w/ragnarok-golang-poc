package main

import (
	"bytes"
	"compress/zlib"
	"container/heap"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// gameMap is one map's cell grid from rathena's map cache. Cells are decompressed on first use.
type gameMap struct {
	Name string
	W, H int

	once       sync.Once
	compressed []byte
	cells      []byte // gat type per cell, x + y*W; see walkable
	err        error
}

// maps holds every map from the map cache, by name without ".gat". Empty when no cache was loaded,
// in which case walking is not checked (the old behavior).
var maps = map[string]*gameMap{}

// LoadMapCache reads db/map_cache.dat, db/<mode>/map_cache.dat and db/import/map_cache.dat below root,
// later files replacing maps of earlier ones, like rathena's map_readallmaps.
func LoadMapCache(root, mode string) (map[string]*gameMap, error) {
	all := map[string]*gameMap{}
	for _, rel := range []string{"map_cache.dat", filepath.Join(mode, "map_cache.dat"), filepath.Join("import", "map_cache.dat")} {
		data, err := os.ReadFile(filepath.Join(root, "db", rel))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := parseMapCache(data, all); err != nil {
			return nil, fmt.Errorf("db/%s: %w", filepath.ToSlash(rel), err)
		}
	}
	return all, nil
}

// parseMapCache reads rathena's map cache: map_cache_main_header (file size, map count, 2 bytes padding),
// then per map a map_cache_map_info (name[12], xs, ys int16, len int32) and len bytes of zlib-compressed cells.
func parseMapCache(data []byte, into map[string]*gameMap) error {
	le := binary.LittleEndian
	if len(data) < 8 {
		return fmt.Errorf("too short")
	}
	count := int(le.Uint16(data[4:]))
	p := data[8:]
	for i := range count {
		if len(p) < 20 {
			return fmt.Errorf("map %d: truncated header", i)
		}
		name := cstr(p[:12])
		w, h, n := int(int16(le.Uint16(p[12:]))), int(int16(le.Uint16(p[14:]))), int(int32(le.Uint32(p[16:])))
		if n < 0 || len(p) < 20+n {
			return fmt.Errorf("map %s: truncated cells", name)
		}
		if w > 0 && h > 0 {
			into[name] = &gameMap{Name: name, W: w, H: h, compressed: p[20 : 20+n]}
		}
		p = p[20+n:]
	}
	return nil
}

func (m *gameMap) load() error {
	m.once.Do(func() {
		r, err := zlib.NewReader(bytes.NewReader(m.compressed))
		if err != nil {
			m.err = err
			return
		}
		cells, err := io.ReadAll(r)
		if err == nil && len(cells) != m.W*m.H {
			err = fmt.Errorf("%d cells, want %dx%d", len(cells), m.W, m.H)
		}
		m.cells, m.err, m.compressed = cells, err, nil
	})
	return m.err
}

// walkable is map_gat2cell: gat 1 (wall) and 5 (gap) block walking; outside the map is not walkable.
func (m *gameMap) walkable(x, y int) bool {
	if x < 0 || y < 0 || x >= m.W || y >= m.H || m.load() != nil {
		return false
	}
	gat := m.cells[x+y*m.W]
	return gat != 1 && gat != 5
}

// randomCell is map_search_freecell for a whole map: a random walkable cell.
func (m *gameMap) randomCell() (int, int, bool) {
	for range 1000 {
		if x, y := rand.IntN(m.W), rand.IntN(m.H); m.walkable(x, y) {
			return x, y, true
		}
	}
	var free []point // sparse map: random tries missed, pick from every walkable cell
	for y := range m.H {
		for x := range m.W {
			if m.walkable(x, y) {
				free = append(free, point{x, y})
			}
		}
	}
	if len(free) == 0 {
		return 0, 0, false
	}
	p := free[rand.IntN(len(free))]
	return p.X, p.Y, true
}

type point struct{ X, Y int }

const (
	maxWalkPath      = 32 // rathena MAX_WALKPATH: longest path and the A* node table width
	moveCost         = 10
	moveDiagonalCost = 14
)

// pathNode is a node of path_search's A*.
type pathNode struct {
	point
	g, f   int
	parent *pathNode
	closed bool
	index  int // position in the open heap
	seq    int // push order, so ties pop in a fixed order
}

type openSet []*pathNode

func (h openSet) Len() int { return len(h) }
func (h openSet) Less(i, j int) bool {
	if h[i].f != h[j].f {
		return h[i].f < h[j].f
	}
	return h[i].seq < h[j].seq
}
func (h openSet) Swap(i, j int) { h[i], h[j] = h[j], h[i]; h[i].index = i; h[j].index = j }
func (h *openSet) Push(x any)   { n := x.(*pathNode); n.index = len(*h); *h = append(*h, n) }
func (h *openSet) Pop() any     { old := *h; n := old[len(old)-1]; *h = old[:len(old)-1]; return n }

// findPath is rathena's path_search (A*, the same search the client does): the cells walked from
// (x0,y0) to (x1,y1), excluding the start, or false if there is no path of at most maxWalkPath steps.
// Diagonal steps need both side cells free, so paths never cut a wall's corner. Like rathena, nodes are
// kept in a maxWalkPath x maxWalkPath table indexed by coordinates mod 32, and a clash fails the search.
func (m *gameMap) findPath(x0, y0, x1, y1 int) ([]point, bool) {
	if x0 < 0 || y0 < 0 || x0 >= m.W || y0 >= m.H || !m.walkable(x1, y1) {
		return nil, false
	}
	heuristic := func(x, y int) int { return moveCost * (abs(x1-x) + abs(y1-y)) }
	var table [maxWalkPath * maxWalkPath]*pathNode
	index := func(x, y int) int { return (x + y*maxWalkPath) & (maxWalkPath*maxWalkPath - 1) }
	var open openSet
	seq := 0
	push := func(n *pathNode) { seq++; n.seq = seq; heap.Push(&open, n) }
	start := &pathNode{point: point{x0, y0}, f: heuristic(x0, y0)}
	table[index(x0, y0)] = start
	push(start)
	// add is add_path: false when the node table clashes
	add := func(x, y, g int, parent *pathNode) bool {
		i := index(x, y)
		if n := table[i]; n != nil {
			if n.X != x || n.Y != y {
				return false
			}
			if g < n.g {
				n.g, n.parent, n.f = g, parent, g+heuristic(x, y)
				if n.closed {
					n.closed = false
					push(n)
				} else {
					heap.Fix(&open, n.index)
				}
			}
			return true
		}
		n := &pathNode{point: point{x, y}, g: g, f: g + heuristic(x, y), parent: parent}
		table[i] = n
		push(n)
		return true
	}
	var cur *pathNode
	for {
		if open.Len() == 0 {
			return nil, false
		}
		cur = heap.Pop(&open).(*pathNode)
		cur.closed = true
		x, y, g := cur.X, cur.Y, cur.g
		if x == x1 && y == y1 {
			break
		}
		n, s := m.walkable(x, y+1), m.walkable(x, y-1)
		e, w := m.walkable(x+1, y), m.walkable(x-1, y)
		ok := true
		// same neighbor order as rathena: SE, E, NE, N, NW, W, SW, S (north is +y)
		if s && e && m.walkable(x+1, y-1) {
			ok = add(x+1, y-1, g+moveDiagonalCost, cur) && ok
		}
		if e {
			ok = add(x+1, y, g+moveCost, cur) && ok
		}
		if n && e && m.walkable(x+1, y+1) {
			ok = add(x+1, y+1, g+moveDiagonalCost, cur) && ok
		}
		if n {
			ok = add(x, y+1, g+moveCost, cur) && ok
		}
		if n && w && m.walkable(x-1, y+1) {
			ok = add(x-1, y+1, g+moveDiagonalCost, cur) && ok
		}
		if w {
			ok = add(x-1, y, g+moveCost, cur) && ok
		}
		if s && w && m.walkable(x-1, y-1) {
			ok = add(x-1, y-1, g+moveDiagonalCost, cur) && ok
		}
		if s {
			ok = add(x, y-1, g+moveCost, cur) && ok
		}
		if !ok {
			return nil, false
		}
	}
	var path []point
	for n := cur; n.parent != nil; n = n.parent {
		path = append(path, n.point)
	}
	if len(path) > maxWalkPath {
		return nil, false
	}
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	return path, true
}

// straightPath is the path used on maps without cell data: diagonal first, then straight, ignoring walls
// (rathena's "easy path").
func straightPath(x0, y0, x1, y1 int) []point {
	var path []point
	for x0 != x1 || y0 != y1 {
		x0 += sign(x1 - x0)
		y0 += sign(y1 - y0)
		path = append(path, point{x0, y0})
	}
	return path
}

func sign(v int) int {
	switch {
	case v > 0:
		return 1
	case v < 0:
		return -1
	}
	return 0
}

// stepTimes are the cumulative times at which each cell of path is reached starting from from,
// like unit_walktoxy_timer: a step takes speed ms, a diagonal one speed*14/10.
func stepTimes(from point, path []point, speed int) []time.Duration {
	times := make([]time.Duration, len(path))
	var t time.Duration
	prev := from
	for i, p := range path {
		d := speed
		if p.X != prev.X && p.Y != prev.Y {
			d = speed * moveDiagonalCost / moveCost
		}
		t += time.Duration(d) * time.Millisecond
		times[i], prev = t, p
	}
	return times
}

// lookupMap returns the cell data of a map, or nil if the cache does not have it.
func lookupMap(name string) *gameMap {
	return maps[strings.TrimSuffix(name, ".gat")]
}
