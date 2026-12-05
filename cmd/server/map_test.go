package main

import (
	"net"
	"strings"
	"testing"
	"time"
)

func TestMapEnter(t *testing.T) {
	cs, c, aid := loginAndEnter(t)
	c.Write(makeChar("Hero", 0))
	cid := le.Uint32(read(t, c, 177)[2:])
	c.Write([]byte{0x66, 0x00, 0})
	read(t, c, 156)
	cs.mu.Lock()
	auth := cs.mapAuth[aid]
	cs.mu.Unlock()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go NewMapServer(cs).Serve(l)

	enter := make([]byte, 23)
	le.PutUint16(enter, 0x436)
	le.PutUint32(enter[2:], aid)
	le.PutUint32(enter[6:], cid)
	le.PutUint32(enter[10:], auth.LoginID1)
	enter[22] = auth.Sex
	m := roundTrip(t, l.Addr().String(), enter)
	if b := read(t, m, 6); le.Uint16(b) != 0x283 || le.Uint32(b[2:]) != aid {
		t.Fatalf("aid: % x", b)
	}
	b := read(t, m, 13)
	if le.Uint16(b) != 0x2eb {
		t.Fatalf("accept: % x", b)
	}
	if got := encodePosDir(startPointHuman.X, startPointHuman.Y, 4); string(b[6:9]) != string(got) {
		t.Fatalf("pos % x want % x", b[6:9], got)
	}
	m.Write([]byte{0x7d, 0x00, 0x60, 0x03, 1, 2, 3, 4}) // loaded + ping
	st := read(t, m, 332)
	if le.Uint16(st) != 0xbd || le.Uint16(st[44:]) != 0x141 {
		t.Fatalf("status: % x", st[:6])
	}
	cs.mu.Lock()
	want := string(statusPackets(cs.chars[cid], true))
	cs.mu.Unlock()
	if string(st) != want {
		t.Fatalf("status packets differ")
	}
	if b := read(t, m, 10); le.Uint16(b) != 0xb08 || le.Uint16(b[6:]) != 0xb0b { // empty inventory: start + end
		t.Fatalf("inventory: % x", b)
	}
	// a new Novice sees Basic Skill at level 0, raisable
	if b := read(t, m, 4+37); le.Uint16(b) != 0x10f || le.Uint16(b[4:]) != skNVBasic || b[4+36] != 1 {
		t.Fatalf("skill list: % x", b)
	}
	if b := read(t, m, 2); le.Uint16(b) != 0xb1b {
		t.Fatalf("actorinit: % x", b)
	}

	if b := read(t, m, 6); le.Uint16(b) != 0x7f {
		t.Fatalf("time: % x", b)
	}
	m.Write([]byte{0xbb, 0x00, spStr, 0x00, 1})
	if b := read(t, m, 6); le.Uint16(b) != 0xbc || b[4] != 1 || b[5] != 2 {
		t.Fatalf("status up: % x", b)
	}
	read(t, m, 44+5*8)
	m.Write([]byte{0xbb, 0x00, spZeny, 0x00, 1})
	if b := read(t, m, 6); le.Uint16(b) != 0xbc || b[4] != 0 {
		t.Fatalf("bad status up: % x", b)
	}

	walk := []byte{0x5f, 0x03, 0, 0, 0}
	copy(walk[2:], encodePosDir(20, 30, 0))
	m.Write(walk)
	if b := read(t, m, 12); le.Uint16(b) != 0x87 || string(b[6:]) != string(encodeMove(18, 26, 20, 30)) {
		t.Fatalf("move: % x", b)
	}

	// auth is single-use
	m2 := roundTrip(t, l.Addr().String(), enter)
	if b := read(t, m2, 3); le.Uint16(b) != 0x74 {
		t.Fatalf("reuse: % x", b)
	}
}

func TestEncodePosDir(t *testing.T) {
	// x=18 y=26 dir=4 -> rathena WBUFPOS
	if got := encodePosDir(18, 26, 4); got[0] != 4 || got[1] != 0x81 || got[2] != 0xa4 {
		t.Fatalf("% x", got)
	}
}

func TestEncodeMove(t *testing.T) {
	// rathena WBUFPOS2(18,26 -> 20,30, 8,8)
	want := []byte{0x04, 0x81, 0xa0, 0x50, 0x1e, 0x88}
	if got := encodeMove(18, 26, 20, 30); string(got) != string(want) {
		t.Fatalf("% x want % x", got, want)
	}
}

func TestWalkPos(t *testing.T) {
	// no map data: diagonal first (210 ms a step), then straight (150 ms)
	s := &mapSession{fromX: 10, fromY: 10, toX: 20, toY: 15, walkStart: time.Now().Add(-(2*210 + 10) * time.Millisecond)}
	if x, y := s.pos(); x != 12 || y != 12 {
		t.Fatalf("mid diagonal %d,%d", x, y)
	}
	s.walkStart = time.Now().Add(-(5*210 + 2*150 + 10) * time.Millisecond)
	if x, y := s.pos(); x != 17 || y != 15 {
		t.Fatalf("mid straight %d,%d", x, y)
	}
	s.walkStart = time.Now().Add(-time.Minute)
	if x, y := s.pos(); x != 20 || y != 15 {
		t.Fatalf("done %d,%d", x, y)
	}
}

func TestStatusPackets(t *testing.T) {
	c := &Character{Str: 1, Agi: 1, Vit: 1, Int: 1, Dex: 1, Luk: 1, BaseLevel: 1, JobLevel: 1,
		HP: 40, MaxHP: 40, SP: 11, MaxSP: 11, StatusPoint: 48}
	b := statusPackets(c, true)
	if n := len(statusPackets(c, false)); n != len(b)-8 { // reloads skip SP_BASELEVEL
		t.Fatalf("reload status len %d", n)
	}
	if len(b) != 332 || le.Uint16(b[2:]) != 48 || b[4] != 1 || b[5] != 2 {
		t.Fatalf("zc_status: % x", b[:16])
	}
	// walk every packet by its known length and pick out HP / MaxWeight
	lens := map[uint16]int{0xbd: 44, 0x141: 14, 0xb0: 8, 0xb1: 8, 0xacb: 12, 0x13a: 4}
	got := map[uint16]int32{}
	for i := 0; i < len(b); {
		cmd := le.Uint16(b[i:])
		n, ok := lens[cmd]
		if !ok {
			t.Fatalf("unexpected 0x%04x at %d", cmd, i)
		}
		if cmd == 0xb0 {
			got[le.Uint16(b[i+2:])] = int32(le.Uint32(b[i+4:]))
		}
		i += n
	}
	if got[spHP] != 40 || got[spMaxSP] != 11 || got[spMaxWeight] != 20300 || got[spSpeed] != walkSpeed {
		t.Fatalf("par values %v", got)
	}
	if statCost(10) != 2 || statCost(11) != 3 || statCost(99) != 11 {
		t.Fatal("statCost")
	}
}

func TestStatusUp(t *testing.T) {
	cs := NewCharServer(nil)
	c := &Character{Str: 9, StatusPoint: 5}
	srv, cli := net.Pipe()
	defer cli.Close()
	sess := &mapSession{conn: srv, char: c}
	go NewMapServer(cs).statusUp(sess, spStr, 10) // costs 2,2,3 -> only 2 raises fit in 5 points
	if b := read(t, cli, 6); b[4] != 1 || b[5] != 11 {
		t.Fatalf("ack % x", b)
	}
	b := read(t, cli, 44+5*8) // ZC_STATUS + status point, ustr, max weight, max hp, max sp; no SP_BASELEVEL (level-up effect)
	if le.Uint16(b) != 0xbd || le.Uint16(b[44+2:]) != spStatusPoint || le.Uint16(b[52+2:]) != spUStr || le.Uint16(b[60+2:]) != spMaxWeight {
		t.Fatalf("update % x", b)
	}
	if c.Str != 11 || c.StatusPoint != 1 {
		t.Fatalf("str %d points %d", c.Str, c.StatusPoint)
	}
}

func TestPlayersSeeEachOther(t *testing.T) {
	s := NewMapServer(NewCharServer(NewLoginServer()))
	join := func(aid uint32, name string) (*mapSession, net.Conn) {
		srv, cli := net.Pipe()
		t.Cleanup(func() { cli.Close() })
		ch := &Character{ID: aid + 100, AccountID: aid, Name: name, Map: "new_1-1", X: 50, Y: 60}
		sess := &mapSession{conn: srv, char: ch, fromX: 50, fromY: 60, toX: 50, toY: 60}
		go s.join(sess, []byte{0x1b, 0x0b}) // net.Pipe blocks on an empty Write
		return sess, cli
	}
	readCmd := func(c net.Conn, n int, cmd uint16) []byte {
		t.Helper()
		c.SetReadDeadline(time.Now().Add(time.Second))
		b := read(t, c, n)
		if le.Uint16(b) != cmd {
			t.Fatalf("got % x want cmd %#x", b[:2], cmd)
		}
		return b
	}

	a, ca := join(1, "Alpha")
	readCmd(ca, 2, 0xb1b)
	for { // wait until a is registered, so b's join finds it
		s.mu.Lock()
		_, ok := s.sessions[a]
		s.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	b, cb := join(2, "Beta")
	if p := readCmd(ca, 108, 0x9ff); le.Uint32(p[5:]) != 2 || cstr(p[84:]) != "Beta" {
		t.Fatalf("a sees % x", p)
	}
	readCmd(cb, 2, 0xb1b)
	if p := readCmd(cb, 108, 0x9ff); le.Uint32(p[5:]) != 1 || cstr(p[84:]) != "Alpha" || string(p[63:66]) != string(encodePosDir(50, 60, 4)) {
		t.Fatalf("b sees % x", p)
	}

	go s.walk(b, append([]byte{0x5f, 0x03}, encodePosDir(55, 60, 0)...))
	readCmd(cb, 12, 0x87)
	if p := readCmd(ca, 16, 0x86); le.Uint32(p[2:]) != 2 || string(p[6:12]) != string(encodeMove(50, 60, 55, 60)) {
		t.Fatalf("a sees move % x", p)
	}

	go s.leave(b)
	if p := readCmd(ca, 7, 0x80); le.Uint32(p[2:]) != 2 || p[6] != 2 {
		t.Fatalf("vanish % x", p)
	}
}

func TestStatusUpMaxHPSP(t *testing.T) {
	if hp, sp := maxHPSP(&Character{BaseLevel: 1, Vit: 1, Int: 1}); hp != 40 || sp != 11 {
		t.Fatalf("level 1: hp %d sp %d", hp, sp)
	}
	c := &Character{BaseLevel: 10, Vit: 1, Int: 1, HP: 50, StatusPoint: 10}
	srv, cli := net.Pipe()
	defer cli.Close()
	go NewMapServer(NewCharServer(nil)).statusUp(&mapSession{conn: srv, char: c}, spStr+2, 1) // VIT 1 -> 2
	b := read(t, cli, 6+44+5*8)
	if p := b[6+44+3*8:]; le.Uint16(p[2:]) != spMaxHP || le.Uint32(p[4:]) != 85*102/100 || le.Uint16(p[10:]) != spMaxSP || le.Uint32(p[12:]) != 20*101/100 {
		t.Fatalf("max hp/sp % x", p)
	}
	if c.MaxHP != 86 || c.HP != 50 {
		t.Fatalf("hp %d/%d", c.HP, c.MaxHP)
	}
}

func TestInventorySlots(t *testing.T) {
	c := &Character{}
	addItem(c, 1201, 2)
	addItem(c, 501, 1)
	removeItem(c, 0, 1) // the first knife leaves a hole; the others keep their index
	if len(c.Items) != 3 || c.Items[0].ID != 0 || c.Items[1].ID != 1201 || c.Items[2].ID != 501 {
		t.Fatalf("after removing slot 0: %+v", c.Items)
	}
	if inv := inventoryPackets(c); len(inv) != 6+5+34+5+68+4 || le.Uint16(inv[6+5:]) != 4 || le.Uint16(inv[6+39+5:]) != 3 {
		t.Fatalf("inventory with a hole % x", inv)
	}
	if out, n := addItem(c, 1207, 1); n != 1 || c.Items[0].ID != 1207 || le.Uint16(out[2:]) != 2 {
		t.Fatalf("hole not reused: %+v", c.Items)
	}
	removeItem(c, 2, 1) // emptying the last slot shrinks the list
	if len(c.Items) != 2 {
		t.Fatalf("after removing the last: %+v", c.Items)
	}
	c.Items = make([]Item, maxInventory)
	for i := range c.Items {
		c.Items[i] = newItem(1201, 1)
	}
	if _, n := addItem(c, 501, 1); n != 0 {
		t.Fatal("added to a full inventory")
	}
}

func TestItemsAndCommands(t *testing.T) {
	c := &Character{Name: "Hero", Str: 1, Agi: 1, Vit: 1, Int: 1, Dex: 1, Luk: 1, BaseLevel: 1, HP: 40, MaxHP: 40, SP: 11, MaxSP: 11}
	srv, cli := net.Pipe()
	defer cli.Close()
	s := NewMapServer(NewCharServer(nil))
	sess := &mapSession{conn: srv, char: c}
	chat := func(msg string) []byte {
		p := append([]byte{0xf3, 0, 0, 0}, "Hero : "+msg+"\x00"...)
		le.PutUint16(p[2:], uint16(len(p)))
		return p
	}
	readChat := func() string {
		t.Helper()
		h := read(t, cli, 4)
		if le.Uint16(h) != 0x8e {
			t.Fatalf("want chat, got % x", h)
		}
		return cstr(read(t, cli, int(le.Uint16(h[2:]))-4))
	}

	go s.chat(sess, chat("@item 1213 2"))
	for i := range 2 {
		if b := read(t, cli, 70); le.Uint16(b) != 0xb41 || le.Uint16(b[2:]) != uint16(i+2) || le.Uint32(b[6:]) != 1213 {
			t.Fatalf("pickup % x", b)
		}
	}
	read(t, cli, 8) // weight
	if got := readChat(); got != "Got 2 x Dagger." {
		t.Fatalf("reply %q", got)
	}
	// potions stack: a second @item adds to the same entry
	go s.chat(sess, chat("@item Red_Potion 3"))
	if b := read(t, cli, 70); le.Uint16(b[2:]) != 4 || le.Uint16(b[4:]) != 3 || le.Uint32(b[6:]) != 501 || b[32] != itHealing {
		t.Fatalf("potion pickup % x", b)
	}
	read(t, cli, 8)
	readChat()
	go s.chat(sess, chat("@item 501 2"))
	if b := read(t, cli, 70); le.Uint16(b[2:]) != 4 || le.Uint16(b[4:]) != 2 {
		t.Fatalf("stacked pickup % x", b)
	}
	if w := read(t, cli, 8); le.Uint32(w[4:]) != 2*600+5*70 {
		t.Fatalf("weight % x", w)
	}
	if got := readChat(); got != "Got 2 x Red Potion." || len(c.Items) != 3 || c.Items[2].Amount != 5 {
		t.Fatalf("reply %q items %+v", got, c.Items)
	}
	go s.chat(sess, chat("@item Nonexistent"))
	if got := readChat(); !strings.HasPrefix(got, "Usage: @item") {
		t.Fatalf("unknown item reply %q", got)
	}
	inv := inventoryPackets(c)
	if len(inv) != 6+5+34+5+2*68+4 || le.Uint16(inv[6:]) != 0xb09 || le.Uint16(inv[8:]) != 5+34 || le.Uint16(inv[6+39:]) != 0xb39 {
		t.Fatalf("inventory % x", inv[:12])
	}
	if p := inv[6+5:]; le.Uint16(p) != 4 || le.Uint32(p[2:]) != 501 || le.Uint16(p[7:]) != 5 || p[33] != 1 {
		t.Fatalf("potion entry % x", p[:34])
	}

	go s.equip(sess, 2, eqpHandR) // Dagger needs base level 12
	if b := read(t, cli, 11); le.Uint16(b) != 0x999 || b[10] != 1 {
		t.Fatalf("level check % x", b)
	}
	c.BaseLevel = 12
	baseAtk := le.Uint16(zcStatus(c)[16:])
	go s.equip(sess, 2, eqpHandR)
	if b := read(t, cli, 11); le.Uint16(b) != 0x999 || b[10] != 0 || le.Uint32(b[4:]) != eqpHandR || le.Uint16(b[8:]) != 0 {
		t.Fatalf("equip ack % x", b)
	}
	if st := read(t, cli, 44); le.Uint16(st[16:]) != baseAtk+73 || le.Uint16(st[18:]) != 0 { // pre-re: weapon ATK joins the left side
		t.Fatalf("dagger atk: status %d equip %d", le.Uint16(st[16:]), le.Uint16(st[18:]))
	}
	if b := read(t, cli, 4); le.Uint16(b) != 0x13a || le.Uint16(b[2:]) != 1 {
		t.Fatalf("attack range % x", b)
	}
	if b := read(t, cli, 15); le.Uint16(b) != 0x1d7 || b[6] != 2 || le.Uint32(b[7:]) != 1213 {
		t.Fatalf("sprite % x", b)
	}
	go s.equip(sess, 3, eqpHandR) // second dagger takes the first one off
	if b := read(t, cli, 9); le.Uint16(b) != 0x99a || le.Uint16(b[2:]) != 2 {
		t.Fatalf("swap takeoff % x", b)
	}
	read(t, cli, 11+44+4+15)
	go s.unequip(sess, 3)
	if b := read(t, cli, 9+44+4); le.Uint16(b) != 0x99a || b[8] != 0 || le.Uint16(b[9+18:]) != 0 || le.Uint16(b[9+44:]) != 0x13a {
		t.Fatalf("unequip % x", b)
	}
	if b := read(t, cli, 15); le.Uint32(b[7:]) != 0 {
		t.Fatalf("bare hand sprite % x", b)
	}
	c.BaseLevel = 1

	go s.chat(sess, chat("@damage 30"))
	if b := read(t, cli, 8); le.Uint32(b[4:]) != 10 {
		t.Fatalf("hp after damage % x", b)
	}
	readChat()
	go s.useItem(sess, 4) // Red Potion: 45-65 HP, +2% for VIT 1
	if b := read(t, cli, 15); le.Uint16(b) != 0x1c8 || le.Uint16(b[2:]) != 4 || le.Uint32(b[4:]) != 501 || le.Uint16(b[12:]) != 4 || b[14] != 1 {
		t.Fatalf("use ack % x", b)
	}
	if b := read(t, cli, 8); le.Uint16(b[2:]) != spHP || le.Uint32(b[4:]) != 40 { // 10 + at least 45, capped at max HP
		t.Fatalf("hp after potion % x", b)
	}
	if w := read(t, cli, 8); le.Uint32(w[4:]) != 2*600+4*70 {
		t.Fatalf("weight after potion % x", w)
	}
	go s.useItem(sess, 2) // a Dagger cannot be used
	if b := read(t, cli, 15); le.Uint16(b) != 0x1c8 || b[14] != 0 || c.Items[0].Amount != 1 {
		t.Fatalf("dagger use % x", b)
	}
	c.HP = 10
	go s.chat(sess, chat("@heal"))
	if b := read(t, cli, 16); le.Uint32(b[4:]) != 40 {
		t.Fatalf("hp after heal % x", b)
	}
	readChat()
	go s.chat(sess, chat("@levelup 2"))
	read(t, cli, 44+6*8)
	if got := readChat(); got != "Base level 3." || c.StatusPoint != 3+3 || c.HP != c.MaxHP || c.MaxHP != 50 {
		t.Fatalf("levelup %q points %d hp %d/%d", got, c.StatusPoint, c.HP, c.MaxHP)
	}
}
