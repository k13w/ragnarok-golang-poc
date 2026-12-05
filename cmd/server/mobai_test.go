package main

import (
	"strings"
	"testing"
	"time"
)

func TestMobWeaponAttack(t *testing.T) {
	withMobDB(t, map[int]*mobDef{1: {Level: 10, Atk1: 10, Atk2: 20, Stats: [6]int{1, 1, 1, 1, 20, 1}, ElementLevel: 1}})
	mb := &mob{Spawn: &mobSpawn{MobID: 1}}
	// FLEE 20, lucky dodge 1.0%, DEF 10, VIT 10
	st := status{flee: 20, flee2: 10, def: 10, def2: 10}

	// hit 10 + 20 = 30: 80 + 30 - 20 = 90%; ATK 10 + 5; DEF 10% -> 13, - VIT (3 + 0 + 5) = 5
	fixRNG(t, 999, 0, 5, 0)
	if dmg, typ := mobWeaponAttack(mb, st, 1); dmg != 5 || typ != dmgNormal {
		t.Fatalf("hit: %d type %d", dmg, typ)
	}
	fixRNG(t, 999, 90)
	if dmg, _ := mobWeaponAttack(mb, st, 1); dmg != 0 {
		t.Fatalf("miss: %d", dmg)
	}
	fixRNG(t, 9)
	if dmg, typ := mobWeaponAttack(mb, st, 1); dmg != 0 || typ != dmgLuckyDodge {
		t.Fatalf("lucky dodge: %d type %d", dmg, typ)
	}
	// four monsters on the player: FLEE 20 - 20% = 16, so 94% hits; DEF and VIT lose 10%: 9 and 9
	fixRNG(t, 999, 93, 0, 0)
	if dmg, _ := mobWeaponAttack(mb, st, 4); dmg != 10*91/100-(2+4) {
		t.Fatalf("penalties: %d", dmg)
	}
}

func TestMobAI(t *testing.T) {
	rows := make([]string, 30)
	for i := range rows {
		rows[i] = strings.Repeat(".", 30)
	}
	maps["arena"] = testMaps(t, map[string][]string{"arena": rows})["arena"]
	t.Cleanup(func() { delete(maps, "arena") })
	fight := func(mode uint32) *mobDef {
		return &mobDef{Name: "Poring", Level: 1, HP: 50, Atk1: 10, Atk2: 10, Range: 1, ViewRange: 10, ChaseRange: 12,
			WalkSpeed: 100, AttackDelay: 1000, AttackMotion: 50, Stats: [6]int{1, 1, 1, 1, 1, 1}, ElementLevel: 1,
			Mode: mode}
	}
	withMobDB(t, map[int]*mobDef{1: fight(mdCanMove | mdAggressive | mdCanAttack), 2: fight(mdCanMove | mdCanAttack)})
	s := NewMapServer(NewCharServer(nil))
	angry := &mob{ID: 5, Spawn: &mobSpawn{Map: "arena", MobID: 1}, HP: 50}
	calm := &mob{ID: 6, Spawn: &mobSpawn{Map: "arena", MobID: 2}, HP: 50}
	angry.speed, calm.speed = 100, 100
	angry.standAt(20, 25)
	calm.standAt(22, 20)
	s.mobs["arena"] = []*mob{angry, calm}
	c := &Character{ID: 1, AccountID: 2000001, Name: "Hero", Class: jobIDs["SWORDMAN"], Map: "arena",
		Str: 1, Agi: 1, Vit: 1, Int: 1, Dex: 1, Luk: 1, BaseLevel: 10, JobLevel: 1, BaseExp: 100, HP: 30, MaxHP: 30,
		Save: startPoint{"arena", 5, 5}}
	sess := drained(t, c, 20, 20)
	sess.seen[5], sess.seen[6] = true, true
	s.sessions[sess] = struct{}{}
	think := func() {
		t.Helper()
		s.mu.Lock()
		s.mobAI(time.Now())
		s.mu.Unlock()
	}

	// the aggressive one comes for the player, the passive one leaves it alone
	think()
	if angry.target != sess || !angry.walking() || chebyshev(angry.toX-20, angry.toY-20) != 1 || calm.target != nil {
		t.Fatalf("targets: angry %v walking to %d,%d, calm %v", angry.target != nil, angry.toX, angry.toY, calm.target != nil)
	}

	// next to the player it attacks; the hit lands after the attack motion
	fixRNG(t, 999, 0) // no lucky dodge, hit: ATK 10, no DEF
	s.mu.Lock()
	angry.standAt(20, 21)
	s.mu.Unlock()
	think()
	if !angry.attackableAt.After(time.Now().Add(900 * time.Millisecond)) {
		t.Fatalf("attack delay until %v", angry.attackableAt)
	}
	time.Sleep(150 * time.Millisecond)
	if c.HP != 20 {
		t.Fatalf("hp %d after a hit", c.HP)
	}
	think() // still in its attack delay
	time.Sleep(150 * time.Millisecond)
	if c.HP != 20 {
		t.Fatalf("hp %d: attacked during its delay", c.HP)
	}

	// the passive one turns on whoever hits it and walks up
	s.damageMob(sess, calm, 1)
	think()
	if calm.target != sess || !calm.walking() {
		t.Fatalf("calm: target %v walking %v", calm.target != nil, calm.walking())
	}

	// a deadly hit: the player falls, loses 1% of the exp to the next level, and the monsters let go
	s.damagePlayer(angry, sess, 25)
	if !sess.dead || c.HP != 0 || angry.target != nil || calm.target != nil {
		t.Fatalf("death: dead %v hp %d targets %v %v", sess.dead, c.HP, angry.target != nil, calm.target != nil)
	}
	if c.BaseExp != 100-320/100 {
		t.Fatalf("exp after death %d", c.BaseExp)
	}
	think()
	if angry.target != nil {
		t.Fatal("a dead player was targeted")
	}
	s.walk(sess, []byte{0x5f, 0x03, 0, 0, 0}) // ignored while dead
	s.mu.Lock()
	walking := sess.walking()
	s.mu.Unlock()
	if walking {
		t.Fatal("walked while dead")
	}

	// "return to save point": full HP, at the save point
	if err := s.restart(sess, 0); err != nil {
		t.Fatal(err)
	}
	if sess.dead || c.HP != c.MaxHP || c.Map != "arena" || c.X != 5 || c.Y != 5 || !sess.warping {
		t.Fatalf("restart: dead %v hp %d/%d at %s %d,%d", sess.dead, c.HP, c.MaxHP, c.Map, c.X, c.Y)
	}

	// dead again: @go revives it on the new map
	c.Map, c.X, c.Y = "arena", 20, 20
	sess.warping = false
	s.sessions[sess] = struct{}{}
	s.damagePlayer(angry, sess, 100)
	if err := s.command(sess, "@go prontera"); err != nil || c.Map != "prontera" || sess.dead || c.HP != c.MaxHP {
		t.Fatalf("@go while dead: %v, on %s, dead %v hp %d", err, c.Map, sess.dead, c.HP)
	}

	// dead once more: "character select" saves it revived at its save point and lets it back into the char-server
	c.Map, c.X, c.Y = "arena", 20, 20
	sess.warping = false
	s.sessions[sess] = struct{}{}
	s.damagePlayer(angry, sess, 100)
	if !sess.dead {
		t.Fatal("not dead")
	}
	s.Char.Login = NewLoginServer()
	sess.auth.Login = AuthNode{AccountID: c.AccountID, LoginID1: 7}
	if err := s.restart(sess, 1); err != nil {
		t.Fatal(err)
	}
	if _, on := s.sessions[sess]; on || sess.dead || c.HP != c.MaxHP || c.X != 5 || c.Y != 5 {
		t.Fatalf("char select: on map %v dead %v hp %d at %d,%d", on, sess.dead, c.HP, c.X, c.Y)
	}
	if n, ok := s.Char.Login.TakeAuthNode(c.AccountID); !ok || n.LoginID1 != 7 {
		t.Fatal("login IDs not handed back")
	}
}
