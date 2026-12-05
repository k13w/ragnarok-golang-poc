package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	stdmaps "maps"
	"net"
	"strings"
	"sync"
	"time"
)

// Char-server packets for PACKETVER 20211103 (renewal), from rathena src/char/char_clif.cpp.
var charPacketLen = map[uint16]int{
	0x0065: 17, // CH_ENTER
	0x0066: 3,  // CH_SELECT_CHAR
	0x0a39: 36, // CH_MAKE_CHAR
	0x0827: 6,  // CH_DELETE_CHAR3_RESERVED
	0x0829: 12, // CH_DELETE_CHAR3
	0x082b: 6,  // CH_DELETE_CHAR3_CANCEL
	0x0187: 6,  // PING
	0x09a1: 2,  // CH_CHARLIST_REQ
	0x08c5: 6,  // CH_AVAILABLE_SECOND_PASSWD
	0x08b8: 10, // CH_SECOND_PASSWD_ACK
	0x08ba: 10, // CH_MAKE_SECOND_PASSWD
	0x08be: 14, // CH_EDIT_SECOND_PASSWD
	0x08d4: 8,  // CH_REQ_CHANGE_CHARACTER_SLOT
	0x028d: 34, // CH_REQ_IS_VALID_CHARNAME
	0x08fc: 30, // CH_REQ_CHANGE_CHARNAME
	0x0841: 4,  // CH_SELECT_ACCESSIBLE_MAPNAME
}

const (
	maxChars        = 15 // MAX_CHARS for PACKETVER >= 20180124, no VIP slots
	charInfoSize    = 175
	charNameMin     = 4
	startCharID     = 150000 // rathena start_char_num
	startStatPoints = 48
	jobNovice       = 0
	jobSummoner     = 4218
	walkSpeed       = 150
)

type startPoint struct {
	Map  string
	X, Y int
}

// rathena renewal defaults (char_athena.conf start_point / start_point_doram).
var (
	startPointHuman = startPoint{"iz_int", 18, 26}
	startPointDoram = startPoint{"lasa_fild01", 48, 297}
)

type Character struct {
	ID, AccountID        uint32
	Slot                 byte
	Name                 string
	Class                uint16
	BaseLevel, JobLevel  uint16
	BaseExp, JobExp      int64 // toward the next level
	Zeny                 int32
	Str, Agi, Vit        byte
	Int, Dex, Luk        byte
	HP, MaxHP, SP, MaxSP int64
	StatusPoint          uint16
	SkillPoint           uint16
	Hair, HairColor      uint16
	Sex                  byte // 0 female, 1 male
	Map                  string
	X, Y                 int
	Save                 startPoint // where the char returns after dying (save_map, save_x, save_y)
	DeleteDate           int64      // unix time, 0 = not queued
	Items                []Item
	Skills               map[uint16]int // learned skill levels by skill ID (rathena's skill table, flag 0)
}

// MapAuth is what the map-server will verify a client against after char select.
type MapAuth struct {
	AccountID, CharID, LoginID1, LoginID2 uint32
	Sex                                   byte
	Login                                 AuthNode // given back to the login server on return to char select
}

type CharServer struct {
	Login   *LoginServer
	MapIP   net.IP
	MapPort uint16
	Store   Store // nil = characters live only in memory

	mu      sync.Mutex
	nextID  uint32
	chars   map[uint32]*Character // by char ID
	names   map[string]bool       // taken names, lower-cased
	mapAuth map[uint32]MapAuth    // by account ID
}

func NewCharServer(login *LoginServer) *CharServer {
	return &CharServer{Login: login, nextID: startCharID, chars: map[uint32]*Character{},
		names: map[string]bool{}, mapAuth: map[uint32]MapAuth{}}
}

// TakeMapAuth returns and removes the pending map-server auth for an account.
func (s *CharServer) TakeMapAuth(accountID uint32) (MapAuth, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.mapAuth[accountID]
	delete(s.mapAuth, accountID)
	return a, ok
}

func (s *CharServer) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		go s.handle(c)
	}
}

type charSession struct {
	conn net.Conn
	auth AuthNode
}

func (s *CharServer) handle(c net.Conn) {
	defer c.Close()
	sess := &charSession{conn: c}
	for {
		pkt, err := readPacket(c, charPacketLen)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("char %s: %v", c.RemoteAddr(), err)
			}
			return
		}
		if err := s.dispatch(sess, pkt); err != nil {
			log.Printf("char %s: %v", c.RemoteAddr(), err)
			return
		}
	}
}

func (s *CharServer) dispatch(sess *charSession, p []byte) error {
	le := binary.LittleEndian
	cmd := le.Uint16(p)
	if sess.auth.AccountID == 0 {
		if cmd != 0x65 {
			return fmt.Errorf("packet 0x%04x before CH_ENTER", cmd)
		}
		return s.enter(sess, p)
	}
	switch cmd {
	case 0x09a1:
		return s.sendCharPage(sess)
	case 0x0a39:
		return s.makeChar(sess, p)
	case 0x0066:
		return s.selectChar(sess, p[2])
	case 0x0827:
		return s.deleteReserve(sess, le.Uint32(p[2:]))
	case 0x0829:
		return s.deleteAccept(sess, le.Uint32(p[2:]))
	case 0x082b:
		return s.deleteCancel(sess, le.Uint32(p[2:]))
	}
	// ping, pincode (disabled), slot move, rename, map pick: ignored for now
	return nil
}

// enter handles CH_ENTER: <aid>.L <login_id1>.L <login_id2>.L <unknown>.W <sex>.B
func (s *CharServer) enter(sess *charSession, p []byte) error {
	le := binary.LittleEndian
	aid, id1, id2, sex := le.Uint32(p[2:]), le.Uint32(p[6:]), le.Uint32(p[10:]), p[16]
	log.Printf("char: connect request aid=%d", aid)

	if err := s.write(sess, le.AppendUint32(nil, aid)); err != nil {
		return err
	}
	node, ok := s.Login.TakeAuthNode(aid)
	wantSex := byte(0)
	if node.Sex == 'M' {
		wantSex = 1
	}
	if !ok || node.LoginID1 != id1 || node.LoginID2 != id2 || wantSex != sex {
		s.write(sess, []byte{0x6c, 0x00, 0}) // HC_REFUSE_ENTER: rejected from server
		return fmt.Errorf("auth failed for aid %d", aid)
	}
	sess.auth = node
	if err := s.loadChars(aid); err != nil {
		s.write(sess, []byte{0x6c, 0x00, 0})
		return fmt.Errorf("loading chars of aid %d: %w", aid, err)
	}
	if err := s.sendCharList(sess); err != nil {
		return err
	}
	// HC_SECOND_PASSWD_LOGIN: <seed>.L <aid>.L <state>.W, state 0 = PINCODE_OK (pincode disabled)
	out := make([]byte, 12)
	le.PutUint16(out, 0x8b9)
	le.PutUint32(out[2:], randUint32()%0xffff)
	le.PutUint32(out[6:], aid)
	return s.write(sess, out)
}

// loadChars reads an account's characters from the Store into memory. Characters already in memory win,
// since a map session may be holding (and changing) them.
func (s *CharServer) loadChars(aid uint32) error {
	if s.Store == nil {
		return nil
	}
	list, err := s.Store.LoadChars(aid)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range list {
		if _, ok := s.chars[c.ID]; !ok {
			s.chars[c.ID] = c
			s.names[strings.ToLower(c.Name)] = true
		}
	}
	return nil
}

// SaveChar writes c to the Store. It copies c under the lock, so callers must not hold s.mu.
func (s *CharServer) SaveChar(c *Character) {
	if s.Store == nil {
		return
	}
	s.mu.Lock()
	snap := *c
	snap.Items = append([]Item(nil), c.Items...)
	snap.Skills = stdmaps.Clone(c.Skills)
	s.mu.Unlock()
	if err := s.Store.SaveChar(&snap); err != nil {
		log.Printf("char: saving %q (id %d): %v", snap.Name, snap.ID, err)
	}
}

func (s *CharServer) accountChars(aid uint32) []*Character {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []*Character
	for _, c := range s.chars {
		if c.AccountID == aid {
			list = append(list, c)
		}
	}
	return list
}

// sendCharList mirrors chclif_mmo_char_send: 0x82d, 0x6b, 0x9a0, 0x20d.
func (s *CharServer) sendCharList(sess *charSession) error {
	le := binary.LittleEndian
	chars := s.accountChars(sess.auth.AccountID)

	enter2 := make([]byte, 29) // HC_ACCEPT_ENTER2
	le.PutUint16(enter2, 0x82d)
	le.PutUint16(enter2[2:], 29)
	enter2[4] = maxChars // normal
	enter2[7] = maxChars // producible
	enter2[8] = maxChars // total

	enter := make([]byte, 27, 27+len(chars)*charInfoSize) // HC_ACCEPT_ENTER
	le.PutUint16(enter, 0x6b)
	enter[4], enter[5], enter[6] = maxChars, maxChars, maxChars
	for _, c := range chars {
		enter = append(enter, charInfo(c)...)
	}
	le.PutUint16(enter[2:], uint16(len(enter)))

	notify := make([]byte, 6) // HC_CHARLIST_NOTIFY: pages of 3
	le.PutUint16(notify, 0x9a0)
	le.PutUint32(notify[2:], maxChars/3)

	block := []byte{0x0d, 0x02, 4, 0} // HC_BLOCK_CHARACTER: empty

	out := append(append(append(enter2, enter...), notify...), block...)
	return s.write(sess, out)
}

// sendCharPage mirrors chclif_mmo_send099d (0xb72 for this client).
func (s *CharServer) sendCharPage(sess *charSession) error {
	chars := s.accountChars(sess.auth.AccountID)
	out := make([]byte, 4, 4+len(chars)*charInfoSize)
	binary.LittleEndian.PutUint16(out, 0xb72)
	for _, c := range chars {
		out = append(out, charInfo(c)...)
	}
	binary.LittleEndian.PutUint16(out[2:], uint16(len(out)))
	if len(chars) == 3 { // client only finalizes on a page with count != 3
		out = append(out, 0x72, 0x0b, 4, 0)
	}
	return s.write(sess, out)
}

// charInfo encodes CHARACTER_INFO (175 bytes), see char_mmo_char_tobuf.
func charInfo(c *Character) []byte {
	b := make([]byte, charInfoSize)
	le := binary.LittleEndian
	le.PutUint32(b[0:], c.ID)
	le.PutUint64(b[4:], uint64(c.BaseExp))
	le.PutUint32(b[12:], uint32(c.Zeny))
	le.PutUint64(b[16:], uint64(c.JobExp))
	le.PutUint32(b[24:], uint32(c.JobLevel))
	// 28 bodystate, 32 healthstate, 36 effectstate, 40 virtue, 44 honor
	le.PutUint16(b[48:], c.StatusPoint)
	le.PutUint64(b[50:], uint64(c.HP))
	le.PutUint64(b[58:], uint64(c.MaxHP))
	le.PutUint64(b[66:], uint64(c.SP))
	le.PutUint64(b[74:], uint64(c.MaxSP))
	le.PutUint16(b[82:], walkSpeed)
	le.PutUint16(b[84:], c.Class)
	le.PutUint16(b[86:], c.Hair)
	// 88 body, 90 weapon
	le.PutUint16(b[92:], c.BaseLevel)
	le.PutUint16(b[94:], c.SkillPoint)
	// 96 head bottom, 98 shield, 100 head top, 102 head mid
	le.PutUint16(b[104:], c.HairColor)
	// 106 clothes color
	copy(b[108:131], c.Name)
	b[132], b[133], b[134], b[135], b[136], b[137] = c.Str, c.Agi, c.Vit, c.Int, c.Dex, c.Luk
	b[138] = c.Slot
	b[139] = byte(c.HairColor)
	le.PutUint16(b[140:], 1) // rename not used yet
	copy(b[142:157], c.Map+".gat")
	if c.DeleteDate != 0 { // remaining seconds (PACKETVER_CHAR_DELETEDATE)
		le.PutUint32(b[158:], uint32(max(c.DeleteDate-time.Now().Unix(), 0)))
	}
	// 162 robe, 166 slot change count, 170 rename count
	b[174] = c.Sex
	return b
}

// makeChar handles CH_MAKE_CHAR: <name>.24B <slot>.B <hair color>.W <hair style>.W <job>.L <sex>.B
func (s *CharServer) makeChar(sess *charSession, p []byte) error {
	le := binary.LittleEndian
	name := strings.TrimSpace(cstr(p[2:26]))
	slot, hairColor, hair := p[26], le.Uint16(p[27:]), le.Uint16(p[29:])
	job, sex := le.Uint32(p[31:]), p[35]

	refuse := func(code byte) error { return s.write(sess, []byte{0x6e, 0x00, code}) }
	if len(name) < charNameMin || name[0] == '#' || strings.IndexFunc(name, func(r rune) bool { return r < 32 }) >= 0 {
		return refuse(0xff) // char creation denied
	}
	if slot >= maxChars {
		return refuse(0x03) // not eligible to open the slot
	}
	if sex > 1 || (job != jobNovice && job != jobSummoner) {
		return refuse(0xff)
	}
	start := startPointHuman
	if job == jobSummoner {
		start = startPointDoram
	}

	s.mu.Lock()
	key := strings.ToLower(name)
	taken := s.names[key]
	if !taken && s.Store != nil {
		var err error
		if taken, err = s.Store.NameTaken(name); err != nil {
			s.mu.Unlock()
			log.Printf("char: checking name %q: %v", name, err)
			return refuse(0xff)
		}
	}
	if taken {
		s.mu.Unlock()
		return refuse(0x00) // name already exists
	}
	for _, c := range s.chars {
		if c.AccountID == sess.auth.AccountID && c.Slot == slot {
			s.mu.Unlock()
			return refuse(0xff) // slot in use
		}
	}
	c := &Character{
		AccountID: sess.auth.AccountID, Slot: slot, Name: name, Class: uint16(job),
		BaseLevel: 1, JobLevel: 1, Str: 1, Agi: 1, Vit: 1, Int: 1, Dex: 1, Luk: 1,
		StatusPoint: startStatPoints, Hair: hair, HairColor: hairColor, Sex: sex,
		Map: start.Map, X: start.X, Y: start.Y, Save: start,
	}
	c.MaxHP, c.MaxSP = maxHPSP(c)
	c.HP, c.SP = c.MaxHP, c.MaxSP
	if s.Store != nil {
		if err := s.Store.CreateChar(c); err != nil { // the database assigns the char ID
			s.mu.Unlock()
			log.Printf("char: creating %q: %v", name, err)
			return refuse(0xff)
		}
	} else {
		c.ID = s.nextID
		s.nextID++
	}
	s.chars[c.ID] = c
	s.names[key] = true
	s.mu.Unlock()

	log.Printf("char: created %q (id %d) for aid %d in slot %d", name, c.ID, c.AccountID, slot)
	return s.write(sess, append([]byte{0x6f, 0x0b}, charInfo(c)...)) // HC_ACCEPT_MAKECHAR
}

func (s *CharServer) ownedChar(sess *charSession, cid uint32) *Character {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.chars[cid]; c != nil && c.AccountID == sess.auth.AccountID {
		return c
	}
	return nil
}

// shortcut: char_del_delay is 0 and the birthdate is not checked; add both if this ever leaves localhost.
func (s *CharServer) deleteReserve(sess *charSession, cid uint32) error {
	result := uint32(3) // database error / not found
	c := s.ownedChar(sess, cid)
	if c != nil {
		s.mu.Lock()
		if c.DeleteDate != 0 {
			result = 0
		} else {
			c.DeleteDate = time.Now().Unix()
			result = 1
		}
		s.mu.Unlock()
		if result == 1 {
			s.SaveChar(c)
		}
	}
	out := make([]byte, 14) // HC_DELETE_CHAR3_RESERVED, date = remaining seconds = 0
	binary.LittleEndian.PutUint16(out, 0x828)
	binary.LittleEndian.PutUint32(out[2:], cid)
	binary.LittleEndian.PutUint32(out[6:], result)
	return s.write(sess, out)
}

func (s *CharServer) deleteAccept(sess *charSession, cid uint32) error {
	result := uint32(3)
	if c := s.ownedChar(sess, cid); c != nil {
		s.mu.Lock()
		if c.DeleteDate == 0 || c.DeleteDate > time.Now().Unix() {
			result = 4 // not queued or delay not passed
		} else if err := s.deleteStored(cid); err != nil {
			log.Printf("char: deleting %q (id %d): %v", c.Name, cid, err)
			result = 3
		} else {
			delete(s.chars, cid)
			delete(s.names, strings.ToLower(c.Name))
			result = 1
			log.Printf("char: deleted %q (id %d)", c.Name, cid)
		}
		s.mu.Unlock()
	}
	if result == 1 {
		if err := s.sendCharList(sess); err != nil {
			return err
		}
	}
	return s.write(sess, deleteAck(0x82a, cid, result))
}

func (s *CharServer) deleteCancel(sess *charSession, cid uint32) error {
	result := uint32(2)
	if c := s.ownedChar(sess, cid); c != nil {
		s.mu.Lock()
		c.DeleteDate = 0
		s.mu.Unlock()
		s.SaveChar(c)
		result = 1
	}
	return s.write(sess, deleteAck(0x82c, cid, result))
}

func (s *CharServer) deleteStored(cid uint32) error {
	if s.Store == nil {
		return nil
	}
	return s.Store.DeleteChar(cid)
}

func deleteAck(cmd uint16, cid, result uint32) []byte {
	out := make([]byte, 10)
	binary.LittleEndian.PutUint16(out, cmd)
	binary.LittleEndian.PutUint32(out[2:], cid)
	binary.LittleEndian.PutUint32(out[6:], result)
	return out
}

// selectChar sends the client to the map-server (HC_NOTIFY_ZONESVR 0xac5).
func (s *CharServer) selectChar(sess *charSession, slot byte) error {
	s.mu.Lock()
	var c *Character
	for _, x := range s.chars {
		if x.AccountID == sess.auth.AccountID && x.Slot == slot && x.DeleteDate == 0 {
			c = x
		}
	}
	if c != nil {
		s.mapAuth[c.AccountID] = MapAuth{AccountID: c.AccountID, CharID: c.ID,
			LoginID1: sess.auth.LoginID1, LoginID2: sess.auth.LoginID2, Sex: c.Sex, Login: sess.auth}
	}
	s.mu.Unlock()
	if c == nil {
		return s.write(sess, []byte{0x6c, 0x00, 0})
	}

	log.Printf("char: aid %d selected %q, sending to %s:%d", c.AccountID, c.Name, s.MapIP, s.MapPort)
	out := make([]byte, 156)
	le := binary.LittleEndian
	le.PutUint16(out, 0xac5)
	le.PutUint32(out[2:], c.ID)
	copy(out[6:21], c.Map+".gat")
	copy(out[22:26], s.MapIP.To4()) // network byte order
	le.PutUint16(out[26:], s.MapPort)
	// 28..155 domain: empty
	return s.write(sess, out)
}

func (s *CharServer) write(sess *charSession, b []byte) error {
	_, err := sess.conn.Write(b)
	return err
}
