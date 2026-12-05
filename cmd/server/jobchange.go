package main

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
)

// transcendentStatusPoints is battle_config transcendent_status_points: the extra status points of rebirth classes.
const transcendentStatusPoints = 52

// genderJobs are the class pairs pc_mapid2jobid picks by sex: the male one, then the female one.
var genderJobs = [][2]string{{"BARD", "DANCER"}, {"CLOWN", "GYPSY"}, {"BABY_BARD", "BABY_DANCER"},
	{"MINSTREL", "WANDERER"}, {"MINSTREL_T", "WANDERER_T"}, {"BABY_MINSTREL", "BABY_WANDERER"},
	{"TROUBADOUR", "TROUVERE"}, {"MINSTREL_2ND", "WANDERER_2ND"}}

// jobForSex is pc_mapid2jobid's gender part: a Bard asked for by a female char becomes a Dancer and so on.
func jobForSex(class uint16, sex byte) uint16 {
	for _, p := range genderJobs {
		m, f := jobIDs[p[0]], jobIDs[p[1]]
		if class == m || class == f {
			if sex == 0 {
				return f
			}
			return m
		}
	}
	return class
}

// dummyJob tells whether a class is one that cannot be changed into by command (atcommand jobchange): the
// mounted sprites (names ending in 2: KNIGHT2, RUNE_KNIGHT_T2...) and the costume classes.
func dummyJob(class uint16) bool {
	for name, id := range jobIDs {
		if id != class {
			continue
		}
		switch name {
		case "WEDDING", "XMAS", "SUMMER", "HANBOK", "OKTOBERFEST":
			return true
		}
		return strings.HasSuffix(name, "2")
	}
	return false
}

// upperJob tells whether a class is a rebirth one (JOBL_UPPER): High Novice to Paladin, and the transcendent
// third classes (_T).
func upperJob(class uint16) bool {
	if class >= jobIDs["NOVICE_HIGH"] && class <= jobIDs["PALADIN2"] {
		return true
	}
	for name, id := range jobIDs {
		if id == class && strings.HasSuffix(name, "_T") {
			return true
		}
	}
	return false
}

// findJob reads a class from a command argument: its ID or its name (Swordman, swordman, Super_Novice...).
func findJob(arg string) (uint16, bool) {
	if n, err := strconv.Atoi(arg); err == nil {
		if n < 0 || n > 0xffff {
			return 0, false
		}
		_, ok := jobDB[uint16(n)]
		return uint16(n), ok
	}
	id, ok := jobByName[strings.ToUpper(strings.ReplaceAll(arg, "_", ""))]
	if !ok {
		return 0, false
	}
	_, ok = jobDB[id]
	return id, ok
}

// jobChange is pc_jobchange: c becomes class at job level 1 with no job exp, keeping its skills and skill
// points (the new tree decides which show). Base level is capped to the new class's max, and rebirth classes
// get or lose the transcendent status points. It returns false when there is nothing to change. Caller holds
// Char.mu.
// shortcut: no 2nd/3rd job change level variables, plagiarism reset, equipment check (pc_isequip), cart,
// falcon or peco removal, party update or fame list; pc_resetstate is not done when the base level is capped
// or the transcendent points were already spent (the points are just taken, down to 0).
func jobChange(c *Character, class uint16) bool {
	class = jobForSex(class, c.Sex)
	if class == c.Class || jobDB[class] == nil {
		return false
	}
	wasUpper := upperJob(c.Class)
	c.Class = class
	c.JobLevel, c.JobExp = 1, 0
	if j := job(class); int(c.BaseLevel) > j.MaxBaseLevel {
		c.BaseLevel, c.BaseExp = uint16(j.MaxBaseLevel), 0
	}
	switch isUpper := upperJob(class); {
	case isUpper && !wasUpper:
		c.StatusPoint += transcendentStatusPoints
	case !isUpper && wasUpper:
		c.StatusPoint -= min(c.StatusPoint, transcendentStatusPoints)
	}
	// status_calc_pc: new HP/SP for the class
	c.MaxHP, c.MaxSP = maxHPSP(c)
	c.HP, c.SP = min(c.HP, c.MaxHP), min(c.SP, c.MaxSP)
	return true
}

// changeJob runs jobChange for sess and sends what pc_jobchange does: the whole status (levels, exp, stat
// costs, HP/SP, ASPD), the new skill list, and the new body sprite (clif_changelook LOOK_BASE) to everyone.
// The char is saved (chrif_save).
func (s *MapServer) changeJob(sess *mapSession, class uint16) (bool, error) {
	s.Char.mu.Lock()
	c := sess.char
	prev := c.Class
	if !jobChange(c, class) {
		s.Char.mu.Unlock()
		return false, nil
	}
	out := append(statusPackets(c, false), skillListPacket(c)...)
	look := lookChange(c.AccountID, lookBase, uint32(c.Class), 0)
	if (c.Class == jobSummoner) != (prev == jobSummoner) { // PACKETVER >= 20151001: the head changes to or from Doram
		look = append(look, lookChange(c.AccountID, lookHair, uint32(c.Hair), 0)...)
	}
	s.Char.mu.Unlock()
	_, err := sess.conn.Write(append(out, look...))
	s.broadcast(sess, look)
	s.Char.SaveChar(c)
	return true, err
}

// clif_changelook look types (rathena e_look).
const (
	lookBase = 0
	lookHair = 1
)

// lookChange is ZC_SPRITE_CHANGE2 (0x1d7): one of a unit's sprites changed.
func lookChange(id uint32, typ byte, val, val2 uint32) []byte {
	b := make([]byte, 15)
	le := binary.LittleEndian
	le.PutUint16(b, 0x01d7)
	le.PutUint32(b[2:], id)
	b[6] = typ
	le.PutUint32(b[7:], val)
	le.PutUint32(b[11:], val2)
	return b
}

// jobCommand is @job / @jobchange (atcommand jobchange): changes sess's class by ID or name, with no
// requirements.
func (s *MapServer) jobCommand(sess *mapSession, f []string) string {
	if len(f) < 2 {
		return "Usage: @job <job id or name>, e.g. @job Swordman, @job 1, @job Knight (0 Novice, 1 Swordman, 2 Mage, 3 Archer, 4 Acolyte, 5 Merchant, 6 Thief)"
	}
	class, ok := findJob(f[1])
	if !ok {
		return fmt.Sprintf("Job %q not found.", f[1])
	}
	if dummyJob(class) {
		return "You can not change to this job by command." // msg_txt 923
	}
	s.mu.Lock()
	busy := sess.dead || sess.warping || sess.cast != nil
	s.mu.Unlock()
	if busy {
		return "Not now."
	}
	changed, err := s.changeJob(sess, class)
	if err != nil {
		return ""
	}
	if !changed {
		return "Your job is already that one." // pc_jobchange fails: nothing to change
	}
	return "Your job has been changed." // msg_txt 12
}
