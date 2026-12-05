package main

import (
	"net"
	"testing"
)

// withJobs adds classes to jobDB for one test, each a copy of the built-in Novice with its own max levels.
func withJobs(t *testing.T, names ...string) {
	t.Helper()
	old := jobDB
	t.Cleanup(func() { jobDB = old })
	jobDB = map[uint16]*jobInfo{}
	for id, j := range old {
		jobDB[id] = j
	}
	for _, name := range names {
		j := *builtinNovice()
		j.MaxJobLevel = 50
		jobDB[jobIDs[name]] = &j
	}
}

func TestJobHelpers(t *testing.T) {
	bard, dancer := jobIDs["BARD"], jobIDs["DANCER"]
	if jobForSex(bard, 0) != dancer || jobForSex(dancer, 1) != bard || jobForSex(bard, 1) != bard || jobForSex(1, 0) != 1 {
		t.Fatal("jobForSex")
	}
	for name, want := range map[string]bool{"KNIGHT2": true, "RUNE_KNIGHT_T2": true, "WEDDING": true, "KNIGHT": false,
		"MINSTREL_2ND": false, "SWORDMAN": false} {
		if dummyJob(jobIDs[name]) != want {
			t.Fatalf("dummyJob %s", name)
		}
	}
	for name, want := range map[string]bool{"LORD_KNIGHT": true, "NOVICE_HIGH": true, "RUNE_KNIGHT_T": true,
		"KNIGHT": false, "RUNE_KNIGHT": false, "BABY": false} {
		if upperJob(jobIDs[name]) != want {
			t.Fatalf("upperJob %s", name)
		}
	}
	withJobs(t, "SWORDMAN", "SUPER_NOVICE")
	if id, ok := findJob("swordman"); !ok || id != 1 {
		t.Fatalf("findJob name %d %v", id, ok)
	}
	if id, ok := findJob("Super_Novice"); !ok || id != jobIDs["SUPER_NOVICE"] {
		t.Fatalf("findJob super novice %d %v", id, ok)
	}
	if _, ok := findJob("1"); !ok {
		t.Fatal("findJob id")
	}
	if _, ok := findJob("Mage"); ok { // not in this job database
		t.Fatal("findJob unknown class")
	}
	if _, ok := findJob("-1"); ok {
		t.Fatal("findJob negative")
	}
}

func TestJobChange(t *testing.T) {
	withJobs(t, "SWORDMAN", "SWORDMAN_HIGH", "DANCER", "BARD")
	c := &Character{Class: jobNovice, BaseLevel: 10, JobLevel: 10, JobExp: 5, StatusPoint: 3, SkillPoint: 9,
		Str: 1, Agi: 1, Vit: 1, Int: 1, Dex: 1, Luk: 1, HP: 10, SP: 10, Sex: 1,
		Skills: map[uint16]int{skNVBasic: 9}}
	if !jobChange(c, jobIDs["SWORDMAN"]) {
		t.Fatal("no change")
	}
	if c.Class != 1 || c.JobLevel != 1 || c.JobExp != 0 || c.SkillPoint != 9 || c.Skills[skNVBasic] != 9 || c.StatusPoint != 3 {
		t.Fatalf("swordman %+v", c)
	}
	if jobChange(c, jobIDs["SWORDMAN"]) {
		t.Fatal("changed to the same job")
	}
	if jobChange(c, jobIDs["MAGE"]) {
		t.Fatal("changed to a class the job database lacks")
	}
	// rebirth classes get the transcendent points; going back takes them
	jobChange(c, jobIDs["SWORDMAN_HIGH"])
	if c.StatusPoint != 3+transcendentStatusPoints {
		t.Fatalf("high: %d points", c.StatusPoint)
	}
	c.StatusPoint = 10 // spent some
	jobChange(c, jobIDs["SWORDMAN"])
	if c.StatusPoint != 0 {
		t.Fatalf("back: %d points", c.StatusPoint)
	}
	// a male dancer is a bard
	jobChange(c, jobIDs["DANCER"])
	if c.Class != jobIDs["BARD"] {
		t.Fatalf("male dancer: %d", c.Class)
	}
	// the base level is capped to the new class's
	jobDB[jobIDs["SWORDMAN"]].MaxBaseLevel = 5
	c.BaseExp = 7
	jobChange(c, jobIDs["SWORDMAN"])
	if c.BaseLevel != 5 || c.BaseExp != 0 {
		t.Fatalf("capped: level %d exp %d", c.BaseLevel, c.BaseExp)
	}
}

func TestJobCommand(t *testing.T) {
	withJobs(t, "SWORDMAN")
	s := NewMapServer(NewCharServer(nil))
	srv, cli := net.Pipe()
	defer cli.Close()
	c := &Character{AccountID: 2000000, Name: "kiel", Map: "nowhere", Class: jobNovice, BaseLevel: 10, JobLevel: 10,
		Str: 1, Agi: 1, Vit: 1, Int: 1, Dex: 1, Luk: 1, HP: 10, SP: 10, Sex: 1}
	sess := &mapSession{conn: srv, char: c}
	sess.stand(50, 50)
	s.sessions[sess] = struct{}{}

	after := *c // what the client gets is computed for the new class
	jobChange(&after, 1)
	want := len(statusPackets(&after, false)) + len(skillListPacket(&after))
	go s.command(sess, "@job Swordman")
	b := read(t, cli, want+15)
	if le.Uint16(b) != 0x00bd {
		t.Fatalf("status first % x", b[:2])
	}
	look := b[want:]
	if le.Uint16(look) != 0x01d7 || le.Uint32(look[2:]) != 2000000 || look[6] != lookBase || le.Uint32(look[7:]) != 1 {
		t.Fatalf("look % x", look)
	}
	if h := read(t, cli, 4); le.Uint16(h) != 0x8e {
		t.Fatalf("reply % x", h)
	} else {
		read(t, cli, int(le.Uint16(h[2:]))-4)
	}

	for _, line := range []string{"@job Knight2", "@job Swordman", "@job Nobody", "@job"} {
		go s.command(sess, line)
		h := read(t, cli, 4)
		if le.Uint16(h) != 0x8e {
			t.Fatalf("%s: % x", line, h)
		}
		read(t, cli, int(le.Uint16(h[2:]))-4)
	}
	if c.Class != 1 || c.JobLevel != 1 {
		t.Fatalf("class %d job level %d", c.Class, c.JobLevel)
	}
}
