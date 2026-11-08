package kanban

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/antennae-space/plugin-kanban/backend/internal/i18n"
)

// Kinds of ticket: a consolidation (#235) moves the durable lessons of its sources into the
// instructions of the project, on its own branch, reviewed and merged like any ticket.
const (
	KindTicket        = "ticket"
	KindConsolidation = "consolidation"
)

// States of a consolidation, from its status (and its rollback, #236).
const (
	ConsolidationProposed   = "proposed"
	ConsolidationMerged     = "merged"
	ConsolidationRejected   = "rejected"
	ConsolidationRolledBack = "rolled_back"
)

// Consolidation is a past consolidation, as the dialog of Consolidate lists it.
type Consolidation struct {
	Summary
	Sources int    `json:"sourceCount"`
	State   string `json:"state"`
}

// Candidate is a ticket a consolidation may read, with the size of its texts (for the
// estimate of the dialog).
type Candidate struct {
	Summary
	TextChars int      `json:"textChars"`
	ChatIDs   []string `json:"chatIds"`
}

// Candidates are the tickets processed and not consolidated yet, oldest first: kind ticket,
// To test or Done, the source of no consolidation.
func (m *Manager) Candidates(loc Location) ([]Candidate, error) {
	db, err := m.db(loc)
	if err != nil {
		return nil, err
	}
	list, err := summaries(db, `WHERE t.kind = 'ticket' AND t.status IN ('to_test', 'done')
  AND t.id NOT IN (SELECT source_id FROM consolidation_sources) ORDER BY t.id`)
	if err != nil {
		return nil, err
	}
	return candidates(db, list)
}

// Candidate gives one ticket for the dialog, consolidated or not (Add a ticket…).
func (m *Manager) Candidate(loc Location, id int64) (*Candidate, error) {
	db, err := m.db(loc)
	if err != nil {
		return nil, err
	}
	list, err := summaries(db, `WHERE t.id = ? AND t.kind = 'ticket'`, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrNotFound
	}
	c, err := candidates(db, list)
	if err != nil {
		return nil, err
	}
	return &c[0], nil
}

// candidates adds the size of the texts and the linked conversations of each ticket.
func candidates(db *sql.DB, list []Summary) ([]Candidate, error) {
	out := make([]Candidate, 0, len(list))
	for _, s := range list {
		c := Candidate{Summary: s, ChatIDs: []string{}}
		if err := db.QueryRow(`SELECT LENGTH(description) + LENGTH(plan) + LENGTH(test_summary)
  + (SELECT COALESCE(SUM(LENGTH(text)), 0) FROM notes WHERE ticket_id = t.id)
  + (SELECT COALESCE(SUM(LENGTH(text)), 0) FROM feedback WHERE ticket_id = t.id)
  FROM tickets t WHERE t.id = ?`, s.ID).Scan(&c.TextChars); err != nil {
			return nil, err
		}
		if err := eachRow(db, fmt.Sprintf(`SELECT chat_id FROM chats WHERE ticket_id = %d`, s.ID), func(r *sql.Rows) error {
			var id string
			err := r.Scan(&id)
			c.ChatIDs = append(c.ChatIDs, id)
			return err
		}); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// Consolidations lists the consolidations of the project, the last one first.
func (m *Manager) Consolidations(loc Location) ([]Consolidation, error) {
	db, err := m.db(loc)
	if err != nil {
		return nil, err
	}
	list, err := summaries(db, `WHERE t.kind = 'consolidation' ORDER BY t.id DESC`)
	if err != nil {
		return nil, err
	}
	out := make([]Consolidation, 0, len(list))
	for _, s := range list {
		c := Consolidation{Summary: s, State: consolidationState(s)}
		if err := db.QueryRow(`SELECT COUNT(*) FROM consolidation_sources WHERE ticket_id = ?`, s.ID).Scan(&c.Sources); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

func consolidationState(s Summary) string {
	if s.RolledBack != 0 {
		return ConsolidationRolledBack
	}
	switch s.Status {
	case Done:
		return ConsolidationMerged
	case Abandoned:
		return ConsolidationRejected
	}
	return ConsolidationProposed
}

// CreateConsolidation creates the ticket of a consolidation of these sources, To do (its
// plan is its role), of a high complexity: choosing what lasts among many threads is the
// hard part. date is the local day of the pod (YYYY-MM-DD), in its title.
func (m *Manager) CreateConsolidation(loc Location, sources []int64, date, by string) (int64, error) {
	if len(sources) == 0 {
		return 0, i18n.New("no ticket to consolidate")
	}
	var id int64
	err := m.tx(loc, 0, func(tx *sql.Tx, now int64) error {
		var desc strings.Builder
		desc.WriteString("The lessons of these tickets, moved into the instructions of the project:\n\n")
		seen := map[int64]bool{}
		for _, src := range sources {
			if seen[src] {
				continue
			}
			seen[src] = true
			var title, kind string
			if err := tx.QueryRow(`SELECT title, kind FROM tickets WHERE id = ?`, src).Scan(&title, &kind); err != nil {
				if err == sql.ErrNoRows {
					return i18n.Errorf("ticket #%d not found", src)
				}
				return err
			}
			if kind != KindTicket {
				return i18n.Errorf("#%d is a consolidation", src)
			}
			fmt.Fprintf(&desc, "- #%d %s\n", src, title)
		}
		res, err := tx.Exec(`INSERT INTO tickets (title, priority, status, kind, complexity, description, created, updated) VALUES (?, 'normal', 'todo', 'consolidation', 'high', ?, ?, ?)`,
			"Consolidation "+date, strings.TrimSpace(desc.String()), now, now)
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		for src := range seen {
			if _, err := tx.Exec(`INSERT INTO consolidation_sources (ticket_id, source_id) VALUES (?, ?)`, id, src); err != nil {
				return err
			}
		}
		return event(tx, id, by, "Consolidation created with {n} ticket(s)", Params{"n": len(seen)}, now)
	})
	return id, err
}

// SetMergeCommit records the commit the merge of a ticket made on its base branch.
func (m *Manager) SetMergeCommit(loc Location, id int64, commit string) error {
	return m.tx(loc, id, func(tx *sql.Tx, now int64) error {
		_, err := tx.Exec(`UPDATE tickets SET merge_commit = ? WHERE id = ?`, commit, id)
		return err
	})
}

// RolledBack records the rollback of a merged consolidation: revert, the commit that
// reverted its merge.
func (m *Manager) RolledBack(loc Location, id int64, revert, by string) error {
	return m.tx(loc, id, func(tx *sql.Tx, now int64) error {
		if _, err := tx.Exec(`UPDATE tickets SET rolled_back = ? WHERE id = ?`, now, id); err != nil {
			return err
		}
		return event(tx, id, by, "Rolled back: its merge reverted by {commit}", Params{"commit": short(revert)}, now)
	})
}

// CanRollBack tells why a ticket cannot be rolled back ("" when it can): a consolidation,
// Done, merged by the IDE, not rolled back yet.
func CanRollBack(t *Ticket) error {
	switch {
	case t.Kind != KindConsolidation:
		return i18n.New("only a consolidation can be rolled back")
	case t.RolledBack != 0:
		return i18n.New("this consolidation is already rolled back")
	case t.Status != Done:
		return i18n.New("only a merged consolidation, Done, can be rolled back")
	case t.MergeCommit == "":
		return i18n.New("the IDE did not merge this consolidation: revert its commit by hand")
	}
	return nil
}
