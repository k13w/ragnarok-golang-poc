package main

import "encoding/binary"

// Status var IDs, rathena map.hpp enum _sp.
const (
	spSpeed       = 0
	spBaseExp     = 1
	spJobExp      = 2
	spHP          = 5
	spMaxHP       = 6
	spSP          = 7
	spMaxSP       = 8
	spStatusPoint = 9
	spBaseLevel   = 11
	spSkillPoint  = 12
	spStr         = 13 // agi..luk follow
	spZeny        = 20
	spNextBaseExp = 22
	spNextJobExp  = 23
	spWeight      = 24
	spMaxWeight   = 25
	spUStr        = 32 // uagi..uluk follow
	spASPD        = 53
	spJobLevel    = 55
)

// status is a character's battle status, rathena's status_calc_pc and status_calc_misc with the
// pre-renewal formulas.
// shortcut: base stats, job bonuses and the ATK/DEF/weapon type of worn items only; no refine, cards,
// item scripts, skills or status changes yet.
type status struct {
	stats, bonus           [6]int // base STR..LUK and the job level bonus on top
	batk, watk             int    // status ATK and weapon ATK
	matkMin, matkMax       int
	def, def2, mdef, mdef2 int
	hit, flee, flee2, cri  int // flee2 and cri in tenths, as rathena keeps them
	amotion                int
	dmotion                int // how long being hit takes, ZC_NOTIFY_ACT's damage speed
	weaponType             int
	weaponLevel            int // 0 bare-handed
	attackRange            int
}

func (st status) total(i int) int { return st.stats[i] + st.bonus[i] }

func calcStatus(c *Character) status {
	var st status
	st.stats = [6]int{int(c.Str), int(c.Agi), int(c.Vit), int(c.Int), int(c.Dex), int(c.Luk)}
	st.bonus = job(c.Class).bonus(int(c.JobLevel))
	str, agi, vit, int_, dex, luk := st.total(0), st.total(1), st.total(2), st.total(3), st.total(4), st.total(5)
	lv := int(c.BaseLevel)

	st.weaponType = wFist
	for _, it := range c.Items {
		if it.Equip == 0 {
			continue
		}
		def := itemDB[it.ID]
		st.def += def.Def
		if it.Equip&eqpHandR != 0 && def.Type == itWeapon {
			st.weaponType = int(def.WeaponType)
			st.watk += def.Atk
			st.weaponLevel = def.WeaponLevel
			st.attackRange = def.Range
		}
	}

	// status_base_atk: ranged weapons swap STR and DEX
	s, d := str, dex
	switch st.weaponType {
	case wBow, wMusical, wWhip, wRevolver, wRifle, wGatling, wShotgun, wGrenade:
		s, d = dex, str
	}
	st.batk = s + (s/10)*(s/10) + d/5 + luk/5
	st.matkMin = int_ + (int_/7)*(int_/7)
	st.matkMax = int_ + (int_/5)*(int_/5)
	st.hit = lv + dex
	st.flee = lv + agi
	st.def2 = vit
	st.mdef2 = int_ + vit/2
	st.cri = 10 + luk*10/3
	st.flee2 = luk + 10

	// status_base_amotion_pc: the job's delay for the weapon, less (4*AGI + DEX)/1000 of it
	a := job(c.Class).BaseASPD[st.weaponType]
	a -= a * (4*agi + dex) / 1000
	st.amotion = min(max(a, minAmotion), amotionZeroASPD)
	st.dmotion = min(max(800-agi*4, 400), 800) // status_calc_bl_main for players
	st.attackRange = max(st.attackRange, 1)    // bare hands and weapons without a range reach 1 cell
	return st
}

// minAmotion is the fastest attack delay: battle_config max_aspd 190 -> (2000 - 190*10).
const minAmotion = amotionZeroASPD - 190*10

// statusPackets builds what rathena sends on map load so the status window is filled:
// ZC_STATUS (0xbd) then ZC_PAR_CHANGE/LONGPAR/LONGLONGPAR/COUPLESTATUS updates.
// firstLoad sends SP_BASELEVEL too: after the first load the client plays the level-up effect on it.
func statusPackets(c *Character, firstLoad bool) []byte {
	le := binary.LittleEndian
	st := calcStatus(c)

	out := zcStatus(c)
	par := func(id uint16, v int32) { out = append(out, parChange(id, v)...) }
	for i, v := range st.stats {
		out = append(out, coupleStatus(st, i)...)
		par(uint16(spUStr+i), int32(statCost(v)))
	}
	par(spHP, int32(c.HP))
	par(spMaxHP, int32(c.MaxHP))
	par(spSP, int32(c.SP))
	par(spMaxSP, int32(c.MaxSP))
	par(spSpeed, walkSpeed)
	par(spASPD, int32(st.amotion))
	out = append(out, attackRange(st.attackRange)...)
	if firstLoad {
		par(spBaseLevel, int32(c.BaseLevel))
	}
	par(spJobLevel, int32(c.JobLevel))
	par(spStatusPoint, int32(c.StatusPoint))
	par(spSkillPoint, int32(c.SkillPoint))
	par(spWeight, weight(c))
	par(spMaxWeight, maxWeight(c))

	zeny := make([]byte, 8) // ZC_LONGPAR_CHANGE
	le.PutUint16(zeny, 0x00b1)
	le.PutUint16(zeny[2:], spZeny)
	le.PutUint32(zeny[4:], uint32(c.Zeny))
	out = append(out, zeny...)

	for _, id := range []uint16{spBaseExp, spJobExp, spNextBaseExp, spNextJobExp} {
		out = append(out, expPar(c, id)...)
	}
	return out
}

// coupleStatus is ZC_COUPLESTATUS (0x141): stat i, base and job bonus.
func coupleStatus(st status, i int) []byte {
	b := make([]byte, 14)
	binary.LittleEndian.PutUint16(b, 0x0141)
	binary.LittleEndian.PutUint32(b[2:], uint32(spStr+i))
	binary.LittleEndian.PutUint32(b[6:], uint32(st.stats[i]))
	binary.LittleEndian.PutUint32(b[10:], uint32(st.bonus[i]))
	return b
}

// expPar is ZC_LONGLONGPAR_CHANGE (0xacb) for an exp value: SP_BASEEXP, SP_JOBEXP, SP_NEXTBASEEXP or SP_NEXTJOBEXP.
func expPar(c *Character, id uint16) []byte {
	j := job(c.Class)
	var v int64
	switch id {
	case spBaseExp:
		v = c.BaseExp
	case spJobExp:
		v = c.JobExp
	case spNextBaseExp:
		v = nextExp(j.BaseExp, int(c.BaseLevel), j.MaxBaseLevel)
	case spNextJobExp:
		v = nextExp(j.JobExp, int(c.JobLevel), j.MaxJobLevel)
	}
	b := make([]byte, 12)
	binary.LittleEndian.PutUint16(b, 0x0acb)
	binary.LittleEndian.PutUint16(b[2:], id)
	binary.LittleEndian.PutUint64(b[4:], uint64(v))
	return b
}

// maxWeight is the job's base weight plus 30 per STR, in tenths (status_calc_pc).
func maxWeight(c *Character) int32 { return int32(job(c.Class).MaxWeight + 300*int(c.Str)) }

// parChange is ZC_PAR_CHANGE (0xb0).
func parChange(id uint16, v int32) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint16(b, 0x00b0)
	binary.LittleEndian.PutUint16(b[2:], id)
	binary.LittleEndian.PutUint32(b[4:], uint32(v))
	return b
}

// zcStatus is ZC_STATUS (0xbd): stats, their raise costs, status points and the derived values in the
// pre-renewal "left + right" split of clif_initialstatus (pc_leftside_* / pc_rightside_*).
func zcStatus(c *Character) []byte {
	le := binary.LittleEndian
	st := calcStatus(c)

	b := make([]byte, 44) // ZC_STATUS
	le.PutUint16(b, 0x00bd)
	le.PutUint16(b[2:], c.StatusPoint)
	for i, v := range st.stats {
		cost := statCost(v)
		if v >= maxStat {
			cost = 0 // official servers show 0 once the cap is reached
		}
		b[4+2*i], b[5+2*i] = byte(v), byte(cost)
	}
	for i, v := range []int{
		st.batk + st.watk, 0, // atk: status + weapon, refine bonus
		st.matkMax, st.matkMin,
		st.def, st.def2, // def: equipment, VIT
		st.mdef, st.mdef2 - st.total(2)/2, // mdef: equipment, INT
		st.hit, st.flee, st.flee2 / 10, st.cri / 10,
		st.amotion, 0,
	} {
		le.PutUint16(b[16+2*i:], uint16(int16(v)))
	}
	return b
}

// statCost is PC_STATUS_POINT_COST for pre-renewal: points to raise a stat from v to v+1.
func statCost(v int) int { return 1 + (v+9)/10 }

const maxStat = 99 // battle_config max_parameter for normal classes

// maxHPSP is status_calc_maxhp_pc/maxsp_pc without gear or skills: the job's base HP/SP for the level
// times (1 + VIT or INT/100), VIT and INT counting the job bonus.
func maxHPSP(c *Character) (hp, sp int64) {
	j, st := job(c.Class), calcStatus(c)
	lv := int(c.BaseLevel)
	hp = int64(float64(j.baseHP(lv)) * (1 + float64(st.total(2))*0.01))
	sp = int64(float64(j.baseSP(lv)) * (1 + float64(st.total(3))*0.01))
	return max(hp, 1), max(sp, 1)
}

// statusUp raises one stat like rathena pc_statusup and answers ZC_STATUS_CHANGE_ACK (0xbc).
func (s *MapServer) statusUp(sess *mapSession, id uint16, amount int) error {
	s.Char.mu.Lock()
	c := sess.char
	stats := [6]*byte{&c.Str, &c.Agi, &c.Vit, &c.Int, &c.Dex, &c.Luk}
	ok := id >= spStr && id < spStr+6 && amount > 0
	var stat *byte
	if ok {
		stat = stats[id-spStr]
		// raise one point at a time while points last, like pc_maxparameterincrease
		raised := 0
		for ; raised < amount && int(*stat) < maxStat && statCost(int(*stat)) <= int(c.StatusPoint); raised++ {
			c.StatusPoint -= uint16(statCost(int(*stat)))
			*stat++
		}
		ok = raised > 0
		c.MaxHP, c.MaxSP = maxHPSP(c) // current HP/SP stay as they are, like rathena
	}
	ack := []byte{0xbc, 0x00, byte(id), byte(id >> 8), 0, 0}
	var out []byte
	if ok {
		ack[4], ack[5] = 1, *stat
		// only what a stat raise changes: resending SP_BASELEVEL makes the client play the level-up effect
		out = append(ack, zcStatus(c)...)
		out = append(out, parChange(spStatusPoint, int32(c.StatusPoint))...)
		out = append(out, parChange(uint16(spUStr+id-spStr), int32(statCost(int(*stat))))...)
		out = append(out, parChange(spMaxWeight, maxWeight(c))...)
		out = append(out, parChange(spMaxHP, int32(c.MaxHP))...)
		out = append(out, parChange(spMaxSP, int32(c.MaxSP))...)
	} else {
		out = ack
	}
	s.Char.mu.Unlock()
	_, err := sess.conn.Write(out)
	return err
}
