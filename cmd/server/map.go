package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"time"
)

// Map-server packets for PACKETVER 20211103 (no shuffle), from rathena src/map/clif_shuffle.hpp / clif_packetdb.hpp.
var mapPacketLen = map[uint16]int{
	0x0436: 23, // CZ_ENTER2
	0x007d: 2,  // CZ_NOTIFY_ACTORINIT (map loaded)
	0x0360: 6,  // CZ_REQUEST_TIME2
	0x0b1c: 2,  // CZ_PING_LIVE
	0x035f: 5,  // CZ_REQUEST_MOVE2
	0x0361: 5,  // CZ_CHANGE_DIRECTION2
	0x0368: 6,  // CZ_REQNAME2
	0x0437: 7,  // CZ_REQUEST_ACT2
	0x0362: 6,  // CZ_ITEM_PICKUP2
	0x0447: 2,  // CZ_BLOCKING_PLAY_CANCEL
	0x018a: 4,  // CZ_REQ_DISCONNECT
	0x00b2: 3,  // CZ_RESTART
	0x0112: 4,  // CZ_UPGRADE_SKILLLEVEL
	0x0438: 10, // CZ_USE_SKILL2
	0x00bb: 5,  // CZ_STATUS_CHANGE
	0x0998: 8,  // CZ_REQ_WEAR_EQUIP
	0x00ab: 4,  // CZ_REQ_TAKEOFF_EQUIP
	0x0439: 8,  // CZ_USE_ITEM2
	0x00f3: -1, // CZ_REQUEST_CHAT
	0x08c9: 2,  // CZ_REQ_SE_CASH_TAB_CODE (cash shop list, sent on map load by 2025 clients): ignored
	0x0b6d: 6,  // CZ_SE_CASHSHOP_OPEN2 (cash shop button): ignored, no cash shop
	0x0ac0: 26, // CZ_REQ_OPEN_MAILBOX (RODEX): ignored, no mail yet
	0x09e9: 2,  // CZ_CLOSE_MAILBOX: ignored
}

type MapServer struct {
	Char  *CharServer
	start time.Time

	mu        sync.Mutex               // guards sessions, every session's walk and view fields, and the monsters
	sessions  map[*mapSession]struct{} // sessions whose client finished loading the map
	mobs      map[string][]*mob        // monsters by map, for maps that had a player
	items     map[uint32]*floorItem    // items on the ground, by object ID
	nextObjID uint32                   // monster and floor item IDs
}

func NewMapServer(char *CharServer) *MapServer {
	return &MapServer{Char: char, start: time.Now(), sessions: map[*mapSession]struct{}{},
		mobs: map[string][]*mob{}, items: map[uint32]*floorItem{}, nextObjID: firstObjID}
}

func (s *MapServer) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		go s.handle(c)
	}
}

// Autosave saves every loaded character each interval, like rathena's autosave_time, so a crash loses at most that much.
func (s *MapServer) Autosave(interval time.Duration) {
	for range time.Tick(interval) {
		s.SaveAll()
	}
}

// SaveAll saves every character currently on a map.
func (s *MapServer) SaveAll() {
	s.mu.Lock()
	chars := make([]*Character, 0, len(s.sessions))
	for sess := range s.sessions {
		chars = append(chars, sess.char)
	}
	s.mu.Unlock()
	for _, c := range chars {
		s.Char.SaveChar(c)
	}
}

// tick is the server clock the client syncs to, in milliseconds.
func (s *MapServer) tick() uint32 { return uint32(time.Since(s.start).Milliseconds()) }

func (s *MapServer) handle(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	sess := &mapSession{conn: c}
	defer s.leave(sess)
	defer func() { // runs before leave: save progress on logout, like rathena's map_quit
		if sess.char != nil {
			s.quit(sess)
		}
	}()
	for {
		pkt, err := readPacket(r, mapPacketLen)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			if sess.char == nil {
				log.Printf("map %s: %v", c.RemoteAddr(), err)
				return
			}
			// shortcut: unknown packet length, drop what is buffered and hope framing recovers; add lengths to mapPacketLen as they show up.
			log.Printf("map %s: %v (skipping %d buffered bytes)", c.RemoteAddr(), err, r.Buffered())
			r.Discard(r.Buffered())
			continue
		}
		if err := s.dispatch(sess, pkt); err != nil {
			log.Printf("map %s: %v", c.RemoteAddr(), err)
			return
		}
	}
}

// quit saves sess's char like map_quit: a dead char is saved revived at its save point (pc_setrestartvalue, pc_setpos).
func (s *MapServer) quit(sess *mapSession) {
	s.mu.Lock()
	dead := sess.dead
	sess.dead = false
	s.mu.Unlock()
	if dead {
		s.Char.mu.Lock()
		c := sess.char
		c.HP, c.SP = c.MaxHP, max(c.SP, c.MaxSP)
		save := savePoint(c)
		c.Map, c.X, c.Y = save.Map, save.X, save.Y
		s.Char.mu.Unlock()
	}
	s.Char.SaveChar(sess.char)
}

type mapSession struct {
	conn net.Conn
	char *Character
	auth MapAuth // from char select, kept to return there
	walker
	walkID  int  // bumped by each walk and map change, so stale warp timers do nothing
	warping bool // between a map change and the client's CZ_NOTIFY_ACTORINIT
	loaded  bool // the client finished its first map load
	dead    bool // HP reached 0; waiting for CZ_RESTART
	regenState
	seen map[uint32]bool // monsters the client has been shown on this map
	// attack state, guarded by MapServer.mu
	attackTarget   uint32
	attackContinue bool      // keep attacking (CZ_REQUEST_ACT2 action 7)
	attackableAt   time.Time // end of the last attack's delay
	attackSeq      int       // bumped by each attack request or cancel, so stale attack timers do nothing
	// skill state, guarded by MapServer.mu
	canActAt time.Time  // canact_tick: no skill before this
	cast     *skillCast // the skill being cast, nil when none
	castSeq  int        // numbers the casts
	step     *skillStep // a skill waiting for the walk to bring its target in range
}

// walker is a unit's current walk, guarded by MapServer.mu: the client finds the same path and animates it,
// the server follows it in time to know the position (and, for players, which warps are stepped on).
type walker struct {
	fromX, fromY, toX, toY int
	walkStart              time.Time
	path                   []point         // cells after (fromX, fromY), ending at (toX, toY)
	times                  []time.Duration // when each path cell is reached, from walkStart
	speed                  int             // ms per cell; 0 is a player's walkSpeed
}

func (w *walker) walkSpeed() int {
	if w.speed > 0 {
		return w.speed
	}
	return walkSpeed
}

// pos is where the unit is now along its walk: the last path cell already reached.
func (w *walker) pos() (int, int) {
	if w.path == nil { // set directly (tests): straight line
		w.path = straightPath(w.fromX, w.fromY, w.toX, w.toY)
		w.times = stepTimes(point{w.fromX, w.fromY}, w.path, w.walkSpeed())
	}
	elapsed := time.Since(w.walkStart)
	x, y := w.fromX, w.fromY
	for i, t := range w.times {
		if elapsed < t {
			break
		}
		x, y = w.path[i].X, w.path[i].Y
	}
	return x, y
}

// walking tells whether the unit has not reached the end of its walk yet.
func (w *walker) walking() bool {
	x, y := w.pos()
	return x != w.toX || y != w.toY
}

// walkTo starts a walk along path from the current cell.
func (w *walker) walkTo(path []point) {
	w.fromX, w.fromY = w.pos()
	w.toX, w.toY = w.fromX, w.fromY
	if len(path) > 0 {
		w.toX, w.toY = path[len(path)-1].X, path[len(path)-1].Y
	}
	w.path, w.times = path, stepTimes(point{w.fromX, w.fromY}, path, w.walkSpeed())
	w.walkStart = time.Now()
}

// standAt puts the unit at (x, y) with no walk.
func (w *walker) standAt(x, y int) {
	w.fromX, w.fromY, w.toX, w.toY = x, y, x, y
	w.path, w.times = []point{}, nil
}

// stand puts sess at (x, y) with no walk.
func (sess *mapSession) stand(x, y int) {
	sess.standAt(x, y)
	sess.walkID++
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func (s *MapServer) dispatch(sess *mapSession, p []byte) error {
	le := binary.LittleEndian
	cmd := le.Uint16(p)
	if sess.char == nil {
		if cmd != 0x0436 {
			return fmt.Errorf("packet 0x%04x before CZ_ENTER2", cmd)
		}
		char, auth, err := s.enter(sess.conn, p)
		if err != nil {
			return err
		}
		sess.char, sess.auth = char, auth
		s.mu.Lock()
		sess.stand(char.X, char.Y)
		s.mu.Unlock()
		return nil
	}
	switch cmd {
	case 0x007d:
		log.Printf("map: %q loaded %s", sess.char.Name, sess.char.Map)
		s.mu.Lock()
		sess.warping = false
		firstLoad := !sess.loaded
		sess.loaded = true
		s.mu.Unlock()
		s.Char.mu.Lock()
		out := append(statusPackets(sess.char, firstLoad), inventoryPackets(sess.char)...)
		out = append(out, skillListPacket(sess.char)...)
		out = append(out, warpUnits(sess.char.Map)...)
		s.Char.mu.Unlock()
		// ZC_NOTIFY_ACTORINIT: 2019+ clients keep the UI (hotkeys like alt+a) locked until this arrives.
		out = append(out, 0x1b, 0x0b)
		return s.join(sess, out)
	case 0x0360: // ZC_NOTIFY_TIME
		out := make([]byte, 6)
		le.PutUint16(out, 0x007f)
		le.PutUint32(out[2:], s.tick())
		_, err := sess.conn.Write(out)
		return err
	case 0x035f:
		return s.walk(sess, p)
	case 0x00bb:
		return s.statusUp(sess, le.Uint16(p[2:]), int(p[4]))
	case 0x0998:
		return s.equip(sess, int(le.Uint16(p[2:])), le.Uint32(p[4:]))
	case 0x00ab:
		return s.unequip(sess, int(le.Uint16(p[2:])))
	case 0x0439:
		return s.useItem(sess, int(le.Uint16(p[2:])))
	case 0x00f3:
		return s.chat(sess, p)
	case 0x0368:
		return s.reqName(sess, le.Uint32(p[2:]))
	case 0x0437:
		return s.requestAct(sess, le.Uint32(p[2:]), p[6])
	case 0x0362:
		return s.pickup(sess, le.Uint32(p[2:]))
	case 0x00b2:
		return s.restart(sess, p[2])
	case 0x0112:
		return s.skillUp(sess, le.Uint16(p[2:]))
	case 0x0438:
		return s.useSkill(sess, int(le.Uint16(p[2:])), le.Uint16(p[4:]), le.Uint32(p[6:]))
	case 0x018a:
		return errors.New("client quit")
	}
	return nil
}

// walk handles CZ_REQUEST_MOVE2 like unit_walktoxy: it finds the path from the current cell, replies
// ZC_NOTIFY_PLAYERMOVE and, if the path steps on a warp, moves the char to the warp's map when it gets there.
// An unreachable destination gets no reply, like rathena, and the client stays where it is.
func (s *MapServer) walk(sess *mapSession, p []byte) error {
	x := int(p[2])<<2 | int(p[3]>>6)
	y := int(p[3]&0x3f)<<4 | int(p[4]>>4)
	s.mu.Lock()
	// unit_can_move: not while sitting; unit_walktoxy: not while casting
	if sess.warping || sess.dead || sess.sitting || sess.cast != nil {
		s.mu.Unlock()
		return nil
	}
	fx, fy := sess.pos()
	var path []point
	if m := lookupMap(sess.char.Map); m != nil {
		var ok bool
		if path, ok = m.findPath(fx, fy, x, y); !ok {
			s.mu.Unlock()
			return nil
		}
	} else {
		path = straightPath(fx, fy, x, y)
	}
	sess.walkTo(path)
	sess.toX, sess.toY = x, y // the client's target, even when the path is empty
	sess.walkID++
	sess.stopAttack() // walking away ends the attack
	move := s.movePacket(sess)
	// the first warp cell on the path ends the walk there (npc_touch_area on each step)
	for i, c := range path {
		if w, ok := warpAt(sess.char.Map, c.X, c.Y); ok {
			id := sess.walkID
			time.AfterFunc(sess.times[i], func() { s.warpTouched(sess, id, w) })
			break
		}
	}
	s.mu.Unlock()
	s.Char.mu.Lock()
	sess.char.X, sess.char.Y = x, y // shortcut: saved as destination, so relogging mid-walk spawns at the target.
	s.Char.mu.Unlock()

	out := make([]byte, 12)
	binary.LittleEndian.PutUint16(out, 0x0087)
	binary.LittleEndian.PutUint32(out[2:], s.tick())
	copy(out[6:], encodeMove(fx, fy, x, y))
	_, err := sess.conn.Write(out)
	s.broadcast(sess, move)
	return err
}

// warpTouched runs when a walk reaches a warp cell, unless another walk or map change came first.
func (s *MapServer) warpTouched(sess *mapSession, walkID int, w warpNPC) {
	s.mu.Lock()
	stale := sess.walkID != walkID || sess.warping
	s.mu.Unlock()
	if stale {
		return
	}
	log.Printf("map: %q took warp %s: %s (%d,%d) -> %s (%d,%d)", sess.char.Name, w.Name, w.Map, w.X, w.Y, w.ToMap, w.ToX, w.ToY)
	if err := s.changeMap(sess, w.ToMap, w.ToX, w.ToY); err != nil {
		sess.conn.Close() // the read loop ends the session
	}
}

// changeMap is pc_setpos for a map on this server: the char vanishes from its map and the client is told to
// load the new one with ZC_NPCACK_MAPMOVE; it rejoins when it sends CZ_NOTIFY_ACTORINIT.
// A cell that is not walkable (or 0,0) is replaced by a random one, like pc_setpos.
// A dead char arrives alive with full HP and SP (pc_setrestartvalue), so @go and @warp also revive.
func (s *MapServer) changeMap(sess *mapSession, mapName string, x, y int) error {
	mapName = strings.TrimSuffix(mapName, ".gat")
	m := lookupMap(mapName)
	if m != nil && !m.walkable(x, y) {
		var ok bool
		if x, y, ok = m.randomCell(); !ok {
			return fmt.Errorf("no free cell on %s", mapName)
		}
	}
	s.mu.Lock()
	if _, on := s.sessions[sess]; on {
		delete(s.sessions, sess)
		s.broadcastLocked(sess, vanish(sess.char.AccountID, 0)) // CLR_OUTSIGHT
	}
	sess.stand(x, y)
	sess.warping = true
	sess.sitting = false
	sess.seen = nil // the client forgets every unit when it loads a map
	sess.stopAttack()
	s.castCancel(sess, false) // unit_remove_map: no one on the old map needs to see it
	sess.step = nil
	s.Char.mu.Lock() // order s.mu -> Char.mu, as in idleUnit; Map is read under either
	var out []byte
	if sess.dead {
		sess.dead = false
		c := sess.char
		c.HP, c.SP = c.MaxHP, max(c.SP, c.MaxSP)
		// ZC_RESURRECTION (clif_resurrection, as @alive): the client still thinks its char is dead unless told
		// it stood up, and lags on the new map after @go or @warp (harmless after "return to save point").
		out = binary.LittleEndian.AppendUint16(out, 0x0148)
		out = binary.LittleEndian.AppendUint32(out, sess.char.AccountID)
		out = binary.LittleEndian.AppendUint16(out, 1)
	}
	sess.char.Map, sess.char.X, sess.char.Y = mapName, x, y
	s.Char.mu.Unlock()
	s.mu.Unlock()

	move := make([]byte, 22)
	binary.LittleEndian.PutUint16(move, 0x0091)
	copy(move[2:17], mapName+".gat") // MAP_NAME_LENGTH_EXT 16, keep a NUL
	binary.LittleEndian.PutUint16(move[18:], uint16(x))
	binary.LittleEndian.PutUint16(move[20:], uint16(y))
	_, err := sess.conn.Write(append(out, move...))
	return err
}

// vanish is ZC_NOTIFY_VANISH: type 0 out of sight, 1 died, 2 logged out, 3 teleported.
func vanish(aid uint32, typ byte) []byte {
	out := make([]byte, 7)
	binary.LittleEndian.PutUint16(out, 0x0080)
	binary.LittleEndian.PutUint32(out[2:], aid)
	out[6] = typ
	return out
}

// join registers a loaded session: it gets out plus every player already on its map, and they get it.
func (s *MapServer) join(sess *mapSession, out []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for o := range s.sessions {
		if o.char.Map == sess.char.Map {
			out = append(out, s.idleUnit(o)...)
			if x, y := o.pos(); x != o.toX || y != o.toY {
				out = append(out, s.movePacket(o)...)
			}
		}
	}
	s.sessions[sess] = struct{}{}
	s.broadcastLocked(sess, s.idleUnit(sess))
	s.spawnMap(sess.char.Map)
	out = append(out, s.viewPackets(sess)...)
	_, err := sess.conn.Write(out)
	return err
}

// leave unregisters sess and tells the others it logged out (ZC_NOTIFY_VANISH, type 2).
func (s *MapServer) leave(sess *mapSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[sess]; !ok {
		return
	}
	delete(s.sessions, sess)
	s.broadcastLocked(sess, vanish(sess.char.AccountID, 2))
}

func (s *MapServer) broadcast(sess *mapSession, b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.broadcastLocked(sess, b)
}

// broadcastLocked sends b to every other loaded session on sess's map. Caller holds s.mu.
// shortcut: whole map, no view range, and a slow client stalls everyone; add range checks and per-session send queues when maps get busy.
func (s *MapServer) broadcastLocked(sess *mapSession, b []byte) {
	for o := range s.sessions {
		if o != sess && o.char.Map == sess.char.Map {
			o.conn.Write(b) // a dead peer's own read loop will clean it up
		}
	}
}

// movePacket is ZC_NOTIFY_MOVE for sess's current walk. Caller holds s.mu.
func (s *MapServer) movePacket(sess *mapSession) []byte {
	return s.moveUnit(sess.char.AccountID, &sess.walker)
}

// moveUnit is ZC_NOTIFY_MOVE (0x86) for any unit's current walk. Caller holds s.mu.
func (s *MapServer) moveUnit(id uint32, w *walker) []byte {
	out := make([]byte, 16)
	binary.LittleEndian.PutUint16(out, 0x0086)
	binary.LittleEndian.PutUint32(out[2:], id)
	copy(out[6:], encodeMove(w.fromX, w.fromY, w.toX, w.toY))
	binary.LittleEndian.PutUint32(out[12:], uint32(w.walkStart.Sub(s.start).Milliseconds()))
	return out
}

// idleUnit is ZC_NOTIFY_STANDENTRY (0x09ff, packet_idle_unit in rathena packets_struct.hpp) for sess standing at pos(). Caller holds s.mu.
func (s *MapServer) idleUnit(sess *mapSession) []byte {
	le := binary.LittleEndian
	x, y := sess.pos()
	s.Char.mu.Lock()
	defer s.Char.mu.Unlock()
	c := sess.char
	b := make([]byte, 108)
	le.PutUint16(b, 0x09ff)
	le.PutUint16(b[2:], 108)
	b[4] = 0 // objecttype: PC
	le.PutUint32(b[5:], c.AccountID)
	le.PutUint32(b[9:], c.ID)
	le.PutUint16(b[13:], walkSpeed)
	// 15 bodyState, 17 healthState, 19 effectState: 0
	le.PutUint16(b[23:], c.Class)
	le.PutUint16(b[25:], c.Hair)
	le.PutUint32(b[27:], look(c, eqpHandR))
	le.PutUint32(b[31:], look(c, eqpHandL))
	le.PutUint16(b[35:], uint16(look(c, eqpHeadLow)))
	le.PutUint16(b[37:], uint16(look(c, eqpHeadTop)))
	le.PutUint16(b[39:], uint16(look(c, eqpHeadMid)))
	le.PutUint16(b[41:], c.HairColor)
	le.PutUint16(b[47:], uint16(look(c, eqpGarment)))
	// 43 bodypalette, 45 headDir, 49 guild, 53 emblem, 55 honor, 57 virtue, 61 pk: 0
	b[62] = c.Sex
	copy(b[63:66], encodePosDir(x, y, 4))
	b[66], b[67] = 5, 5
	switch { // 68 state: vd->dead_sit
	case sess.dead:
		b[68] = 1
	case sess.sitting:
		b[68] = 2
	}
	le.PutUint16(b[69:], c.BaseLevel)
	// 71 font: 0
	le.PutUint32(b[73:], uint32(c.MaxHP))
	le.PutUint32(b[77:], uint32(c.HP))
	// 81 isBoss, 82 body: 0
	copy(b[84:107], c.Name) // NAME_LENGTH 24, keep a NUL
	return b
}

// encodeMove packs src/dst like rathena WBUFPOS2, with sub-cell offsets 8,8 (cell center).
func encodeMove(x0, y0, x1, y1 int) []byte {
	return []byte{byte(x0 >> 2), byte(x0<<6) | byte(y0>>4&0x3f), byte(y0<<4) | byte(x1>>6&0x0f),
		byte(x1<<2) | byte(y1>>8&0x03), byte(y1), 8<<4 | 8}
}

// enter verifies the client against the auth left by char select and sends the spawn point.
func (s *MapServer) enter(c net.Conn, p []byte) (*Character, MapAuth, error) {
	le := binary.LittleEndian
	aid, cid, loginID1, sex := le.Uint32(p[2:]), le.Uint32(p[6:]), le.Uint32(p[10:]), p[22]
	a, ok := s.Char.TakeMapAuth(aid)
	if !ok || a.CharID != cid || a.LoginID1 != loginID1 || a.Sex != sex {
		c.Write([]byte{0x74, 0x00, 1}) // ZC_REFUSE_ENTER: ID mismatch
		return nil, a, fmt.Errorf("auth failed for aid %d cid %d", aid, cid)
	}
	s.Char.mu.Lock()
	char := s.Char.chars[cid]
	if char != nil {
		// a saved spot on a wall (or a map edited since) spawns on a random free cell, like pc_setpos
		if m := lookupMap(char.Map); m != nil && !m.walkable(char.X, char.Y) {
			if x, y, ok := m.randomCell(); ok {
				char.X, char.Y = x, y
			}
		}
		// max HP/SP are derived, so recompute them like status_calc_pc on login (the job DB may have changed)
		char.MaxHP, char.MaxSP = maxHPSP(char)
		char.HP, char.SP = min(char.HP, char.MaxHP), min(char.SP, char.MaxSP)
		if char.HP <= 0 { // saved dead (it should not be, see map_quit): back on its feet
			char.HP = char.MaxHP
		}
	}
	s.Char.mu.Unlock()
	if char == nil {
		c.Write([]byte{0x74, 0x00, 1})
		return nil, a, fmt.Errorf("char %d gone", cid)
	}

	aidPkt := make([]byte, 6) // ZC_AID
	le.PutUint16(aidPkt, 0x0283)
	le.PutUint32(aidPkt[2:], aid)

	accept := make([]byte, 13) // ZC_ACCEPT_ENTER2
	le.PutUint16(accept, 0x02eb)
	le.PutUint32(accept[2:], s.tick())
	copy(accept[6:9], encodePosDir(char.X, char.Y, 4)) // dir 4 = facing south
	accept[9], accept[10] = 5, 5                       // x/y size, ignored by client
	// 11..12 font: 0

	log.Printf("map: %q entering %s (%d,%d)", char.Name, char.Map, char.X, char.Y)
	_, err := c.Write(append(aidPkt, accept...))
	return char, a, err
}

// encodePosDir packs x, y (10 bits each) and dir (4 bits) like rathena WBUFPOS.
func encodePosDir(x, y int, dir byte) []byte {
	return []byte{byte(x >> 2), byte(x<<6) | byte(y>>4&0x3f), byte(y<<4) | dir&0xf}
}
