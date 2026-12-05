package main

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// buildMapCache makes a map_cache.dat from ASCII grids: '#' is a wall (gat 1), anything else walkable.
// Row 0 of the grid is y = 0.
func buildMapCache(t *testing.T, grids map[string][]string) []byte {
	t.Helper()
	le := binary.LittleEndian
	out := make([]byte, 8)
	le.PutUint16(out[4:], uint16(len(grids)))
	for name, rows := range grids {
		w, h := len(rows[0]), len(rows)
		cells := make([]byte, 0, w*h)
		for _, row := range rows {
			for _, c := range row {
				if c == '#' {
					cells = append(cells, 1)
				} else {
					cells = append(cells, 0)
				}
			}
		}
		var z bytes.Buffer
		zw := zlib.NewWriter(&z)
		zw.Write(cells)
		zw.Close()
		info := make([]byte, 20)
		copy(info, name)
		le.PutUint16(info[12:], uint16(w))
		le.PutUint16(info[14:], uint16(h))
		le.PutUint32(info[16:], uint32(z.Len()))
		out = append(append(out, info...), z.Bytes()...)
	}
	le.PutUint32(out, uint32(len(out)))
	return out
}

func testMaps(t *testing.T, grids map[string][]string) map[string]*gameMap {
	t.Helper()
	m := map[string]*gameMap{}
	if err := parseMapCache(buildMapCache(t, grids), m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRandomCellSparse(t *testing.T) {
	row := strings.Repeat("#", 200)
	grid := make([]string, 200)
	for i := range grid {
		grid[i] = row
	}
	grid[150] = row[:77] + "." + row[78:] // one free cell in 40000: random tries miss, the scan finds it
	m := testMaps(t, map[string][]string{"sparse": grid})["sparse"]
	if x, y, ok := m.randomCell(); !ok || x != 77 || y != 150 {
		t.Fatalf("randomCell = %d,%d,%v", x, y, ok)
	}
	if _, _, ok := testMaps(t, map[string][]string{"wall": {"##", "##"}})["wall"].randomCell(); ok {
		t.Fatal("randomCell found a cell on an all-wall map")
	}
}

func TestGoTown(t *testing.T) {
	for in, want := range map[string]string{"0": "prontera", "1": "morocc", "morroc": "morocc", "MOROCC.gat": "morocc", "juno": "yuno", "36": "lasagna"} {
		if got, ok := goTown([]string{"@go", in}); !ok || got.Map != want {
			t.Errorf("goTown(%q) = %v %v, want %s", in, got, ok, want)
		}
	}
	for _, in := range []string{"-1", "37", "nowhere"} {
		if _, ok := goTown([]string{"@go", in}); ok {
			t.Errorf("goTown(%q) found a town", in)
		}
	}
}

func TestFindPath(t *testing.T) {
	m := testMaps(t, map[string][]string{"field": {
		"..........",
		"..........",
		"....#.....",
		"....#.....",
		"....#.....",
		"..........",
	}})["field"]
	if m.W != 10 || m.H != 6 || m.walkable(4, 3) || !m.walkable(3, 3) || m.walkable(-1, 0) || m.walkable(10, 0) {
		t.Fatalf("cells: %dx%d", m.W, m.H)
	}
	path, ok := m.findPath(2, 3, 6, 3)
	if !ok || path[len(path)-1] != (point{6, 3}) {
		t.Fatalf("around the wall: %v %v", path, ok)
	}
	prev := point{2, 3}
	for _, p := range path {
		if !m.walkable(p.X, p.Y) || abs(p.X-prev.X) > 1 || abs(p.Y-prev.Y) > 1 {
			t.Fatalf("bad step %v -> %v in %v", prev, p, path)
		}
		// no corner cutting: a diagonal step needs both side cells free
		if p.X != prev.X && p.Y != prev.Y && (!m.walkable(p.X, prev.Y) || !m.walkable(prev.X, p.Y)) {
			t.Fatalf("cut a corner %v -> %v", prev, p)
		}
		prev = p
	}
	// straight down the gap is 6 steps via y=1 or y=5, the shortest the A* can do
	if len(path) != 6 {
		t.Fatalf("path length %d: %v", len(path), path)
	}
	if _, ok := m.findPath(2, 3, 4, 3); ok {
		t.Fatal("path into a wall")
	}
	if p, ok := m.findPath(2, 3, 2, 3); !ok || len(p) != 0 {
		t.Fatalf("path to self %v %v", p, ok)
	}

	long := testMaps(t, map[string][]string{"long": {strings.Repeat(".", 60)}})["long"]
	if _, ok := long.findPath(0, 0, 32, 0); !ok {
		t.Fatal("32 steps should be allowed")
	}
	if _, ok := long.findPath(0, 0, 40, 0); ok {
		t.Fatal("paths longer than MAX_WALKPATH must fail")
	}

	times := stepTimes(point{0, 0}, []point{{1, 1}, {2, 1}}, walkSpeed)
	if times[0] != 210*time.Millisecond || times[1] != 360*time.Millisecond {
		t.Fatalf("step times %v", times)
	}
	if times := stepTimes(point{0, 0}, []point{{1, 1}, {2, 1}}, 400); times[1] != 960*time.Millisecond { // a Poring
		t.Fatalf("slow step times %v", times)
	}
}

func TestLoadWarps(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "npc", "scripts_warps.conf"), `
// a comment
npc: npc/warps/a.txt
npc: npc/warps/old.txt
import: npc/missing.conf
`)
	writeFile(t, filepath.Join(root, "npc", "pre-re", "scripts_warps.conf"), "delnpc: npc/warps/old.txt\r\nnpc: npc/pre-re/warps/b.txt\r\n")
	writeFile(t, filepath.Join(root, "npc", "warps", "a.txt"), "//===== header\r\n"+
		"prontera,156,22,0\twarp\tprt_fild08\t2,1,prt_fild08,170,375\r\n"+
		"/*\r\nprontera,1,1,0\twarp\tcommented\t1,1,x,1,1\r\n*/\r\n"+
		"prontera,10,10,0\twarp(DISABLED)\toff\t1,1,x,1,1\r\n"+
		"-\twarp\tfloating\t1,1,x,1,1\r\n"+
		"prontera,20,20,0\tscript\tnot a warp\t-1,{\r\n"+
		"izlude,128,47,0\twarp2(CLOAKED)\tizl\t3,3,prontera,156,191 // trailing\r\n")
	writeFile(t, filepath.Join(root, "npc", "warps", "old.txt"), "prontera,1,1,0\twarp\tgone\t1,1,x,1,1\n")
	writeFile(t, filepath.Join(root, "npc", "pre-re", "warps", "b.txt"), "geffen,119,38,0\twarp\tgef\t1,1,gef_fild07,9,9\n")

	all, err := LoadWarps(root, "pre-re")
	if err != nil {
		t.Fatal(err)
	}
	if len(all["prontera"]) != 1 || len(all["izlude"]) != 1 || len(all["geffen"]) != 1 || len(all) != 3 {
		t.Fatalf("warps %+v", all)
	}
	w := all["prontera"][0]
	if w != (warpNPC{ID: firstNPCID, Name: "prt_fild08", Map: "prontera", X: 156, Y: 22, XS: 2, YS: 1, ToMap: "prt_fild08", ToX: 170, ToY: 375}) {
		t.Fatalf("warp %+v", w)
	}
	if !w.covers(158, 23) || w.covers(159, 22) || w.covers(156, 24) {
		t.Fatal("covers")
	}
	if iz := all["izlude"][0]; iz.ToMap != "prontera" || iz.ToY != 191 || !iz.Cloaked || iz.ID != firstNPCID+1 {
		t.Fatalf("izlude %+v", iz)
	}

	// the client draws portals from ZC_NOTIFY_STANDENTRY; cloaked ones are not sent
	old := warps
	t.Cleanup(func() { warps = old })
	warps = all
	if b := warpUnits("izlude"); len(b) != 0 {
		t.Fatalf("cloaked warp sent % x", b)
	}
	b := warpUnits("prontera")
	if len(b) != 108 || le.Uint16(b) != 0x9ff || b[4] != 6 || le.Uint32(b[5:]) != firstNPCID || le.Uint16(b[23:]) != jtWarpNPC ||
		cstr(b[84:108]) != "prt_fild08" {
		t.Fatalf("portal unit % x", b)
	}
	if x, y := int(b[63])<<2|int(b[64]>>6), int(b[64]&0x3f)<<4|int(b[65]>>4); x != 156 || y != 22 {
		t.Fatalf("portal at %d,%d", x, y)
	}
}

// TestWarpOnWalk walks a char across a warp cell: the server stops it there and sends it to the warp's map.
func TestWarpOnWalk(t *testing.T) {
	oldMaps, oldWarps := maps, warps
	t.Cleanup(func() { maps, warps = oldMaps, oldWarps })
	maps = testMaps(t, map[string][]string{
		"town": {
			"..........",
			"..........",
			"..........",
			"......#...",
			"..........",
			"..........",
		},
		"field": {"....", "....", "....", "#..."},
	})
	warps = map[string][]warpNPC{"town": {{Name: "out", Map: "town", X: 5, Y: 1, ToMap: "field", ToX: 0, ToY: 3}}}

	s := NewMapServer(NewCharServer(nil))
	srv, cli := net.Pipe()
	defer cli.Close()
	c := &Character{AccountID: 2000000, Name: "Hero", Map: "town", X: 5, Y: 5}
	sess := &mapSession{conn: srv, char: c}
	sess.stand(5, 5)
	walkTo := func(x, y int) []byte {
		return []byte{0x5f, 0x03, byte(x >> 2), byte(x&3)<<6 | byte(y>>4)&0x3f, byte(y&0xf) << 4}
	}

	// a wall cell: no reply, no walk
	if err := s.walk(sess, walkTo(6, 3)); err != nil || sess.toX != 5 || sess.toY != 5 {
		t.Fatalf("walked into a wall: %v to %d,%d", err, sess.toX, sess.toY)
	}

	start := time.Now()
	go s.walk(sess, walkTo(5, 0))
	if b := read(t, cli, 12); le.Uint16(b) != 0x87 {
		t.Fatalf("move % x", b)
	}
	// (5,4) (5,3) (5,2) (5,1): the warp is reached after 4 steps of 150 ms
	b := read(t, cli, 22)
	if le.Uint16(b) != 0x91 || cstr(b[2:18]) != "field.gat" {
		t.Fatalf("map move % x", b)
	}
	if d := time.Since(start); d < 550*time.Millisecond || d > 2*time.Second {
		t.Fatalf("warped after %s", d)
	}
	// (0,3) is a wall on field, so pc_setpos picks a random free cell
	x, y := le.Uint16(b[18:]), le.Uint16(b[20:])
	if c.Map != "field" || int(x) != c.X || int(y) != c.Y || !maps["field"].walkable(c.X, c.Y) {
		t.Fatalf("char on %s (%d,%d), packet (%d,%d)", c.Map, c.X, c.Y, x, y)
	}
	if !sess.warping {
		t.Fatal("not waiting for the map to load")
	}
	if err := s.walk(sess, walkTo(1, 1)); err != nil || sess.toX != c.X { // walking while loading is ignored
		t.Fatalf("walked while loading: %v", err)
	}
}

// TestRathenaMaps loads the real map cache and warps when RATHENA_DIR points at a rathena folder.
func TestRathenaMaps(t *testing.T) {
	root := os.Getenv("RATHENA_DIR")
	if root == "" {
		t.Skip("set RATHENA_DIR to a rathena folder to run")
	}
	all, err := LoadMapCache(root, "pre-re")
	if err != nil {
		t.Fatal(err)
	}
	ws, err := LoadWarps(root, "pre-re")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, list := range ws {
		n += len(list)
	}
	t.Logf("%d maps, %d warps on %d maps", len(all), n, len(ws))
	prt := all["prontera"]
	if prt == nil || !prt.walkable(156, 191) {
		t.Fatalf("prontera: %+v", prt)
	}
	if path, ok := prt.findPath(156, 191, 156, 180); !ok || len(path) != 11 {
		t.Fatalf("prontera walk: %v %v", path, ok)
	}
	missing := 0
	for _, list := range ws {
		for _, w := range list {
			if all[w.ToMap] == nil {
				missing++
			}
		}
	}
	if missing > n/20 {
		t.Fatalf("%d of %d warps lead to maps missing from the cache", missing, n)
	}
}
