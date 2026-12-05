package main

import (
	"encoding/binary"
	"log"
	"time"
)

// battle_config battle.conf defaults for many attackers on one player: from the 3rd one on, each takes 10% of
// the player's flee (agi_penalty) and 5% of its defense (vit_penalty).
const (
	agiPenaltyCount = 3
	agiPenaltyNum   = 10
	vitPenaltyCount = 3
	vitPenaltyNum   = 5
	dmgLuckyDodge   = 11 // DMG_LUCY_DODGE
)

// mobCombat is a monster's fighting state, guarded by MapServer.mu.
type mobCombat struct {
	target       *mapSession // who it is after (target_id)
	attackedBy   *mapSession // last player that hit it, checked on its next think (attacked_id)
	attackableAt time.Time   // end of its attack delay
}

// mobThink is the target part of mob_ai_sub_hard for a monster players can see: it drops a target that is gone,
// turns on whoever hit it, looks for players if it is aggressive, and then attacks a target in range or walks
// up to it. With no target it walks around at random. Caller holds s.mu.
// shortcut: no skills, looting, assist, slaves, target changing modes or rude-attacked handling.
func (s *MapServer) mobThink(mb *mob, mapName string, m *gameMap, now time.Time, viewers []*mapSession) {
	d := mb.def()
	if t := mb.target; t != nil && !s.canTarget(mb, t, mapName) {
		mb.target = nil
	}
	if a := mb.attackedBy; a != nil {
		mb.attackedBy = nil
		if d.Mode&mdCanAttack != 0 && mb.target == nil && s.canTarget(mb, a, mapName) {
			mb.target = a
		}
	}
	if mb.target == nil && d.Mode&mdAggressive != 0 && d.Mode&mdCanAttack != 0 {
		mb.target = s.searchTarget(mb, mapName, m)
	}
	if mb.target == nil {
		if mb.randomWalk(m, now) {
			s.toSessions(viewers, s.moveUnit(mb.ID, &mb.walker))
		}
		return
	}

	t := mb.target
	mx, my := mb.pos()
	tx, ty := t.pos()
	reach := max(d.Range, 1)
	if chebyshev(mx-tx, my-ty) <= reach {
		if mb.walking() { // unit_stop_walking(USW_FIXPOS)
			mb.standAt(mx, my)
			s.toSessions(viewers, fixPos(mb.ID, mx, my))
		}
		if !now.Before(mb.attackableAt) {
			s.mobAttack(mb, t, now, viewers)
		}
		return
	}
	if d.Mode&mdCanMove == 0 || m == nil {
		return // shortcut: immobile monsters keep their target until it leaves sight (mob_unlock_time)
	}
	// keep walking while the walk ends near the target, or the target is beyond the chase range
	if mb.walking() && (chebyshev(mb.toX-tx, mb.toY-ty) <= reach || chebyshev(mx-tx, my-ty) > d.ChaseRange) {
		return
	}
	path, ok := m.findPath(mx, my, tx, ty)
	if !ok {
		mb.target = nil // unit_walktobl failed: mob_unlocktarget
		return
	}
	// unit_walktobl(md, tbl, range, 2): stop at the first cell within attack range of the target
	for i, c := range path {
		if chebyshev(c.X-tx, c.Y-ty) <= reach {
			path = path[:i+1]
			break
		}
	}
	mb.walkTo(path)
	s.toSessions(viewers, s.moveUnit(mb.ID, &mb.walker))
}

func chebyshev(dx, dy int) int { return max(abs(dx), abs(dy)) }

// canTarget is the target check of mob_ai_sub_hard and status_check_skilluse: a living player on the
// monster's map, not between maps, within sight. Caller holds s.mu.
func (s *MapServer) canTarget(mb *mob, sess *mapSession, mapName string) bool {
	if _, on := s.sessions[sess]; !on || sess.dead || sess.warping || sess.char.Map != mapName {
		return false
	}
	mx, my := mb.pos()
	x, y := sess.pos()
	return chebyshev(mx-x, my-y) <= areaSize
}

// searchTarget is mob_ai_sub_hard_activesearch: the closest living player within the view range (SkillRange)
// that it can walk to. Caller holds s.mu.
func (s *MapServer) searchTarget(mb *mob, mapName string, m *gameMap) *mapSession {
	d := mb.def()
	mx, my := mb.pos()
	var best *mapSession
	bestDist := 0
	for sess := range s.sessions {
		if !s.canTarget(mb, sess, mapName) {
			continue
		}
		x, y := sess.pos()
		dist := chebyshev(mx-x, my-y)
		if dist > d.ViewRange || (best != nil && dist >= bestDist) {
			continue
		}
		if m != nil && dist > max(d.Range, 1) { // ACTIVEPATHSEARCH: it must be able to walk there
			if path, ok := m.findPath(mx, my, x, y); !ok || len(path) > d.ViewRange {
				continue
			}
		}
		best, bestDist = sess, dist
	}
	return best
}

// mobAttack is unit_attack_timer_sub for a monster: one normal attack on its target, shown to everyone who sees
// either, the damage landing after its attack motion; the next one comes after its attack delay. Caller holds s.mu.
func (s *MapServer) mobAttack(mb *mob, t *mapSession, now time.Time, viewers []*mapSession) {
	d := mb.def()
	attackers := 0
	for _, list := range s.mobs {
		for _, o := range list {
			if o.target == t && !o.dead {
				attackers++
			}
		}
	}
	s.Char.mu.Lock()
	st := calcStatus(t.char)
	s.Char.mu.Unlock()
	dmg, typ := mobWeaponAttack(mb, st, attackers)
	act := notifyAct(mb.ID, t.char.AccountID, s.tick(), d.AttackMotion, st.dmotion, dmg, typ)
	if typ == dmgLuckyDodge {
		binary.LittleEndian.PutUint16(act[27:], 0)
	}
	sent := false
	for _, v := range viewers {
		v.conn.Write(act)
		sent = sent || v == t
	}
	if !sent {
		t.conn.Write(act)
	}
	mb.attackableAt = now.Add(time.Duration(max(d.AttackDelay, 100)) * time.Millisecond)
	if dmg > 0 {
		time.AfterFunc(time.Duration(d.AttackMotion)*time.Millisecond, func() { s.damagePlayer(mb, t, dmg) })
	}
}

// mobWeaponAttack is battle_calc_weapon_attack for a monster's normal attack on a player, pre-renewal: lucky
// dodge (flee2), hit (80 + HIT - FLEE), damage between ATK1 and ATK2 (monsters have no status ATK or size fix),
// the player's DEF as a percent and its VIT reduction, then a neutral attack on neutral armor. attackers is how
// many monsters are after the player, for the agi and vit penalties. A miss is 0 damage.
// shortcut: no criticals (enable_critical leaves monsters out), cards, skills or armor elements.
func mobWeaponAttack(mb *mob, st status, attackers int) (damage int, typ byte) {
	d := mb.def()
	if st.flee2 > 0 && rng(1000) < st.flee2 {
		return 0, dmgLuckyDodge
	}
	flee := st.flee
	if attackers >= agiPenaltyCount {
		flee = max(flee*(100-(attackers-(agiPenaltyCount-1))*agiPenaltyNum)/100, 1)
	}
	hit := mb.level() + d.Stats[4]
	if rng(100) >= min(max(80+hit-flee, minHitRate), maxHitRate) {
		return 0, dmgNormal
	}

	atkMin, atkMax := min(d.Atk1, d.Atk2), d.Atk2
	dmg := atkMin
	if atkMax > atkMin {
		dmg += rng(atkMax - atkMin)
	}

	def1, def2 := min(st.def, 100), st.def2
	if n := min(attackers, 100/vitPenaltyNum+vitPenaltyCount-1); n >= vitPenaltyCount {
		cut := (n - (vitPenaltyCount - 1)) * vitPenaltyNum
		def1, def2 = def1*(100-cut)/100, max(def2*(100-cut)/100, 1)
	}
	// [VIT*0.3] + rnd(0, [VIT^2/150] - [VIT*0.3] - 1) + [VIT*0.5]
	vitDef := 3*def2/10 + rng(max(0, def2*def2/150-3*def2/10-1)+1) + def2/2
	dmg = max(dmg*(100-def1)/100-vitDef, 1)
	dmg = max(dmg*attrFix[0][elNeutral][elNeutral]/100, 0)
	return dmg, dmgNormal
}

// damagePlayer is status_damage on a player (pc_damage): HP goes down, and at 0 the player dies.
func (s *MapServer) damagePlayer(mb *mob, sess *mapSession, dmg int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mb.dead || sess.dead || sess.warping {
		return
	}
	if _, on := s.sessions[sess]; !on {
		return
	}
	sess.sitting = false // pc_damage: a hit stands the player up
	s.Char.mu.Lock()
	c := sess.char
	c.HP = max(c.HP-int64(dmg), 0)
	hp := parChange(spHP, int32(c.HP))
	s.Char.mu.Unlock()
	sess.conn.Write(hp)
	if c.HP == 0 {
		s.playerDie(sess)
		return
	}
	// pc_damage: a hit interrupts a cast that can be interrupted
	if sess.cast != nil && skillDB[sess.cast.id].CastCancel {
		s.castCancel(sess, true)
	}
}

// playerDie is pc_dead: the player falls (ZC_NOTIFY_VANISH type 1 to everyone, itself included, which brings up
// the client's death window), stops walking and attacking, and loses 1% of the exp to its next base and job level
// (death_penalty_type 1, 100/10000), unless it is a novice. Caller holds s.mu.
// shortcut: no insurance items, zeny penalty or kill/death scripts.
func (s *MapServer) playerDie(sess *mapSession) {
	sess.dead, sess.sitting = true, false
	x, y := sess.pos()
	sess.stand(x, y)
	sess.stopAttack()
	s.castCancel(sess, true) // status_damage on death: unit_skillcastcancel
	sess.step = nil
	for _, list := range s.mobs {
		for _, mb := range list {
			if mb.target == sess {
				mb.target = nil
			}
			if mb.attackedBy == sess {
				mb.attackedBy = nil
			}
		}
	}
	dead := vanish(sess.char.AccountID, 1)
	sess.conn.Write(dead)
	s.broadcastLocked(sess, dead)

	s.Char.mu.Lock()
	c := sess.char
	c.X, c.Y = x, y
	out := deathPenalty(c)
	s.Char.mu.Unlock()
	if len(out) > 0 {
		sess.conn.Write(out)
	}
	log.Printf("map: %q died on %s (%d,%d)", c.Name, c.Map, x, y)
}

// Death penalty, battle_config death_penalty_base and death_penalty_job: percent of the next level's exp, in 1/100.
const (
	deathPenaltyBase = 100
	deathPenaltyJob  = 100
)

// deathPenalty is pc_dead's exp loss with pc_lostexp's packets. Caller holds Char.mu.
func deathPenalty(c *Character) []byte {
	switch c.Class { // (class_ & MAPID_SECONDMASK) == MAPID_NOVICE: novice, high novice and baby novice
	case jobNovice, jobIDs["NOVICE_HIGH"], jobIDs["BABY"]:
		return nil
	}
	j := job(c.Class)
	var out []byte
	if next := nextExp(j.BaseExp, int(c.BaseLevel), j.MaxBaseLevel); next > 0 {
		if lost := min(int64(float64(next)*deathPenaltyBase/10000), c.BaseExp); lost > 0 {
			c.BaseExp -= lost
			out = append(out, displayExp(c.AccountID, -lost, spBaseExp)...)
			out = append(out, expPar(c, spBaseExp)...)
		}
	}
	if next := nextExp(j.JobExp, int(c.JobLevel), j.MaxJobLevel); next > 0 {
		if lost := min(int64(float64(next)*deathPenaltyJob/10000), c.JobExp); lost > 0 {
			c.JobExp -= lost
			out = append(out, displayExp(c.AccountID, -lost, spJobExp)...)
			out = append(out, expPar(c, spJobExp)...)
		}
	}
	return out
}

// restart handles CZ_RESTART: type 0 is the death window's "return to save point" (pc_respawn), which brings the
// player back with full HP and SP (pc_setrestartvalue) at its save point. Type 1 is "character select"
// (chrif_charselectreq, clif_charselectok): the char leaves the map and is saved like map_quit, the login IDs
// become valid again for CH_ENTER, and ZC_RESTART_ACK tells the client to reconnect to the char-server.
// shortcut: no prevent_logout delay after combat.
func (s *MapServer) restart(sess *mapSession, typ byte) error {
	if typ == 1 {
		s.leave(sess)
		s.quit(sess)
		s.mu.Lock()
		sess.warping = true // off the map: ignore its packets until the client hangs up
		s.mu.Unlock()
		s.Char.Login.PutAuthNode(sess.auth.Login)
		// ZC_RESTART_ACK: ok. The client closes the connection itself; closing it here first shows "disconnected".
		_, err := sess.conn.Write([]byte{0xb3, 0x00, 1})
		return err
	}
	if typ != 0 {
		return nil
	}
	s.mu.Lock()
	dead := sess.dead
	s.mu.Unlock()
	if !dead {
		return nil
	}
	s.Char.mu.Lock()
	save := savePoint(sess.char)
	s.Char.mu.Unlock()
	return s.changeMap(sess, save.Map, save.X, save.Y) // revives
}

// savePoint is where c returns to after dying: its save point, or the start point if it has none.
func savePoint(c *Character) startPoint {
	if c.Save.Map != "" {
		return c.Save
	}
	if c.Class == jobSummoner {
		return startPointDoram
	}
	return startPointHuman
}

// toSessions sends b to each session.
func (s *MapServer) toSessions(list []*mapSession, b []byte) {
	for _, v := range list {
		v.conn.Write(b)
	}
}
