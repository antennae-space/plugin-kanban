package kanban

import (
	"strings"
	"testing"
)

func TestConsolidation(t *testing.T) {
	m, loc := newManager(t)
	ids := []int64{}
	for _, title := range []string{"Export CSV", "Import CSV", "Still new"} {
		id, err := m.Create(loc, Patch{Title: ptr(title), Description: ptr("desc of " + title)}, ByUser)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	for _, id := range ids[:2] {
		if err := m.Move(loc, id, ToTest, ByUser, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.AddNote(loc, ids[0], "a decision", ByModel, ""); err != nil {
		t.Fatal(err)
	}
	// The tickets To test or Done are candidates, a New one is not.
	c, err := m.Candidates(loc)
	if err != nil || len(c) != 2 || c[0].ID != ids[0] || c[1].ID != ids[1] {
		t.Fatalf("candidates: %v %+v", err, c)
	}
	if want := len("desc of Export CSV") + len("a decision"); c[0].TextChars < want {
		t.Fatalf("text chars %d, want %d", c[0].TextChars, want)
	}
	if _, err := m.CreateConsolidation(loc, nil, "2026-11-08", ByUser); err == nil {
		t.Fatal("a consolidation without source")
	}
	if _, err := m.CreateConsolidation(loc, []int64{99}, "2026-11-08", ByUser); err == nil {
		t.Fatal("an unknown source accepted")
	}
	cid, err := m.CreateConsolidation(loc, []int64{ids[0], ids[1], ids[0]}, "2026-11-08", ByUser)
	if err != nil {
		t.Fatal(err)
	}
	tk, err := m.Get(loc, cid)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Kind != KindConsolidation || tk.Title != "Consolidation 2026-11-08" || tk.Status != Todo || tk.Complexity != "high" ||
		len(tk.Sources) != 2 || !strings.Contains(tk.Description, "- #1 Export CSV") {
		t.Fatalf("consolidation: %+v", tk)
	}
	if md := Markdown(tk); !strings.Contains(md, "## Sources") || !strings.Contains(md, "- #2 · Import CSV · To test") {
		t.Fatalf("markdown: %s", md)
	}
	// Its sources are consolidated: no longer offered. A consolidation is no source.
	if c, _ := m.Candidates(loc); len(c) != 0 {
		t.Fatalf("candidates after: %+v", c)
	}
	if _, err := m.CreateConsolidation(loc, []int64{cid}, "2026-11-08", ByUser); err == nil {
		t.Fatal("a consolidation as a source")
	}
	if _, err := m.Candidate(loc, cid); err == nil {
		t.Fatal("a consolidation as a candidate")
	}
	if one, err := m.Candidate(loc, ids[0]); err != nil || one.ID != ids[0] {
		t.Fatalf("a consolidated ticket added by hand: %v", err)
	}
	past, err := m.Consolidations(loc)
	if err != nil || len(past) != 1 || past[0].Sources != 2 || past[0].State != ConsolidationProposed {
		t.Fatalf("past: %v %+v", err, past)
	}
	if err := m.Move(loc, cid, Abandoned, ByUser, ""); err != nil {
		t.Fatal(err)
	}
	if past, _ := m.Consolidations(loc); past[0].State != ConsolidationRejected {
		t.Fatalf("rejected: %+v", past)
	}
	// A rejected consolidation keeps its sources consolidated.
	if c, _ := m.Candidates(loc); len(c) != 0 {
		t.Fatalf("candidates after the rejection: %+v", c)
	}
	// A merged consolidation, rolled back once.
	merged, _ := m.CreateConsolidation(loc, []int64{ids[2]}, "2026-11-09", ByUser)
	tk, _ = m.Get(loc, merged)
	if CanRollBack(tk) == nil {
		t.Fatal("a consolidation To do rolled back")
	}
	if err := m.Move(loc, merged, Done, ByUser, ""); err != nil {
		t.Fatal(err)
	}
	if tk, _ = m.Get(loc, merged); CanRollBack(tk) == nil {
		t.Fatal("a consolidation the IDE did not merge rolled back")
	}
	if err := m.SetMergeCommit(loc, merged, "0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	if tk, _ = m.Get(loc, merged); CanRollBack(tk) != nil || tk.MergeCommit != "0123456789abcdef" {
		t.Fatalf("a merged consolidation: %v %+v", CanRollBack(tk), tk)
	}
	if past, _ := m.Consolidations(loc); past[0].State != ConsolidationMerged {
		t.Fatalf("merged: %+v", past[0])
	}
	if err := m.RolledBack(loc, merged, "fedcba9876543210", ByUser); err != nil {
		t.Fatal(err)
	}
	if tk, _ = m.Get(loc, merged); CanRollBack(tk) == nil || tk.RolledBack == 0 {
		t.Fatal("rolled back twice")
	}
	if past, _ := m.Consolidations(loc); past[0].State != ConsolidationRolledBack {
		t.Fatalf("rolled back: %+v", past[0])
	}
	if tk, _ := m.Get(loc, ids[0]); tk.Kind != KindTicket {
		t.Fatalf("kind of a ticket: %q", tk.Kind)
	}
}
