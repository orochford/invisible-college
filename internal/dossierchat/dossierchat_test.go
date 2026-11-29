package dossierchat

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLinkify(t *testing.T) {
	for _, c := range []struct {
		in   string
		doc  int64
		want string
	}{
		{"Seen at night [doc 12 p. 3].", 0, "Seen at night [doc 12 p. 3](/doc/12?label=3)."},
		{"As (doc 451: Some title, p. 426) says.", 0, "As [doc 451 p. 426](/doc/451?label=426) says."},
		{"Both [doc 1 p. 2; doc 3 page iv] agree, doc 7 too.", 0,
			"Both [doc 1 p. 2](/doc/1?label=2), [doc 3 p. iv](/doc/3?label=iv) agree, [doc 7](/doc/7) too."},
		{"On this page [p. 12] it says so.", 5, "On this page [doc 5 p. 12](/doc/5?label=12) it says so."},
		{"Without a document [p. 12] stays.", 0, "Without a document [p. 12] stays."},
		{"Code `doc 9 p. 1` is left alone and [doc 4](/doc/4) is a link already.", 0,
			"Code `doc 9 p. 1` is left alone and [doc 4](/doc/4) is a link already."},
		{"A range [doc 2 pp. 10–12].", 0, "A range [doc 2 p. 10–12](/doc/2?label=10%E2%80%9312)."},
	} {
		if got := Linkify(c.in, c.doc); got != c.want {
			t.Errorf("Linkify(%q):\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

func TestCitations(t *testing.T) {
	ans := "## Socorro\nOfficer Lonnie Zamora saw “a shiny object land near the town” on 24 April 1964 [doc 1 p. 12]. " +
		"The Air Force called it Unidentified (doc 2: Blue Book, p. 1).\n\nNo citation here. Coverage: " +
		"[the record card](https://example.org/bb/8766) lists Patrolman Zamora as the witness of the landing."
	got := Citations(ans, 0)
	if len(got) != 3 {
		t.Fatalf("%d citations: %+v", len(got), got)
	}
	want0 := Citation{Ref: "D1", Kind: "doc", Doc: 1, Page: "12", Href: "/doc/1?label=12",
		Claim: "Officer Lonnie Zamora saw “a shiny object land near the town” on 24 April 1964.", Quote: "a shiny object land near the town"}
	if !reflect.DeepEqual(got[0], want0) {
		t.Errorf("D1:\n got %+v\nwant %+v", got[0], want0)
	}
	if got[1].Ref != "D2" || got[1].Doc != 2 || got[1].Page != "1" || got[1].Claim != "The Air Force called it Unidentified." {
		t.Errorf("D2: %+v", got[1])
	}
	if got[2].Ref != "L1" || got[2].Kind != "url" || got[2].URL != "https://example.org/bb/8766" || got[2].Title != "the record card" ||
		got[2].Href != got[2].URL || !strings.Contains(got[2].Claim, "lists Patrolman Zamora") {
		t.Errorf("L1: %+v", got[2])
	}
}

func TestSpecifics(t *testing.T) {
	got := Specifics("Officer Lonnie Zamora saw it on 24 April 1964 at 17:45, and The Air Force said so.")
	want := []string{"24", "1964", "17:45", "Lonnie", "Zamora", "Air", "Force"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("specifics: %q, want %q", got, want)
	}
}

func TestSectionAndBase(t *testing.T) {
	if Section(nil) != "" {
		t.Error("no attachments: no section")
	}
	cid := int64(7)
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	a := &Attachment{ID: 3, ConversationID: &cid, MessageIDs: []int64{40, 41}, Question: "What did Zamora see?\nAnd when?",
		Answer: "# Summary\n* A shiny object [doc 1 p. 12].\n> quoted\n```\ncode\n```", Agent: "Dixie", AnsweredAt: &at,
		AddedBy: "Scribe", Note: "Check the\npolice log.",
		Citations: []Citation{{Ref: "D1", Kind: "doc", Doc: 1, Page: "12", Href: "/doc/1?label=12", Verdict: "verified", Why: "on the page"}}}
	sec := Section([]*Attachment{a})
	for _, w := range []string{"\n## From research chats\n", "\n### What did Zamora see?\n",
		"_2026-11-20 · Dixie · filed by Scribe · [the conversation](/chat?c=7&m=41)_", "**Question:** What did Zamora see? And when?",
		"**Summary**\n- A shiny object [doc 1 p. 12](/doc/1?label=12).\nquoted\ncode\n",
		"- [doc 1 p. 12](/doc/1?label=12): verified (on the page)", "**Note:** Check the police log."} {
		if !strings.Contains(sec, w) {
			t.Errorf("section lacks %q:\n%s", w, sec)
		}
	}
	gen := "# Dossier: X\n\nText.\n"
	if Base(gen+sec) != gen || Base(gen) != gen {
		t.Errorf("base: %q", Base(gen+sec))
	}
	if strings.Count(Base(gen+sec)+Section([]*Attachment{a}), Heading) != 1 {
		t.Error("the section is replaced, not added twice")
	}
}

func TestSlugsAndChatOnly(t *testing.T) {
	ws := t.TempDir()
	Now = func() time.Time { return time.Date(2026, 11, 29, 9, 30, 0, 0, time.UTC) }
	defer func() { Now = time.Now }()
	s1, err := CreateChatOnly(ws, "  Rendlesham   forest, 1980 ")
	if err != nil || s1 != "rendlesham-forest-1980" {
		t.Fatalf("%q %v", s1, err)
	}
	s2, _ := CreateChatOnly(ws, "Rendlesham forest 1980")
	if s2 != "rendlesham-forest-1980-2" {
		t.Errorf("second slug %q", s2)
	}
	if _, err := CreateChatOnly(ws, "   "); err == nil {
		t.Error("an empty title is refused")
	}
	d, ok := ReadDossier(ws, s1)
	if !ok || !d.ChatOnly || d.Label != "Rendlesham forest, 1980" || d.Made != "2026-11-29 09:30" {
		t.Errorf("%+v %v", d, ok)
	}
	if got := Find(ws, "rendlesham 1980", 10); len(got) != 2 {
		t.Errorf("find: %+v", got)
	}
	if got := Find(ws, "socorro", 10); len(got) != 0 {
		t.Errorf("find socorro: %+v", got)
	}
	if _, ok := ReadDossier(ws, "../etc"); ok {
		t.Error("bad slug read")
	}
}

func TestCitationsInLists(t *testing.T) {
	got := Citations("## Verdict\n- Blue Book recorded it as Unidentified [doc 2 p. 1].\n- Edward Ruppelt closed the file in 1966 [doc 2 p. 1].", 0)
	if len(got) != 2 || got[0].Claim != "Blue Book recorded it as Unidentified." || got[1].Claim != "Edward Ruppelt closed the file in 1966." {
		t.Errorf("%+v", got)
	}
}
