package main

import (
	"context"
	"encoding/json"
	"time"

	kb "github.com/antennae-space/plugin-kanban/backend/internal/kanban"
)

// A consolidation (#235): the dialog of Consolidate lists the tickets processed and not
// consolidated yet, with an estimate of what the session reads, and the past consolidations;
// its Start creates the ticket of kind consolidation, then the page starts it (branch,
// worktree) and opens its session, as Dev session does.
func (s *K) registerKanbanConsolidation() {
	h := s.gitHandler
	s.handle("kanban.consolidation.candidates", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		a, err := bind[struct {
			ID int64 `json:"id"`
		}](p)
		if err != nil {
			return nil, err
		}
		times := s.chatTimes(k.rt, k.root.ID)
		// One ticket, added by hand (consolidated or not).
		if a.ID != 0 {
			one, err := s.Kanban.Candidate(k.loc, a.ID)
			if err != nil {
				return nil, err
			}
			return map[string]any{"candidate": withTokens(*one, times)}, nil
		}
		list, err := s.Kanban.Candidates(k.loc)
		if err != nil {
			return nil, err
		}
		out := make([]candidate, len(list))
		for i, cd := range list {
			out[i] = withTokens(cd, times)
		}
		past, err := s.Kanban.Consolidations(k.loc)
		if err != nil {
			return nil, err
		}
		return map[string]any{"candidates": out, "past": past}, nil
	}))
	s.handle("kanban.consolidation.create", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		a, err := bind[struct {
			Sources []int64 `json:"sources"`
		}](p)
		if err != nil {
			return nil, err
		}
		date := time.UnixMilli(s.Kanban.Now()).In(time.Local).Format("2006-01-02")
		id, err := s.Kanban.CreateConsolidation(k.loc, a.Sources, date, kb.ByUser)
		if err != nil {
			return nil, err
		}
		s.emitKanban(k.root.ID, id, nil)
		return s.Kanban.Get(k.loc, id)
	}))
}

// candidate is a ticket of the dialog with the tokens a session reads to consolidate it: its
// texts and the messages of its conversations, about 4 characters a token.
type candidate struct {
	kb.Summary
	Tokens int64 `json:"tokens"`
}

func withTokens(c kb.Candidate, times *chatTimes) candidate {
	chars := int64(c.TextChars)
	if times != nil {
		seen := map[string]bool{}
		var walk func(id string)
		walk = func(id string) {
			if seen[id] {
				return
			}
			seen[id] = true
			chars += times.times[id].Chars
			for _, sub := range times.children[id] {
				walk(sub)
			}
		}
		for _, id := range c.ChatIDs {
			walk(id)
		}
	}
	return candidate{Summary: c.Summary, Tokens: chars / 4}
}
