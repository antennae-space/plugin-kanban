package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/antennae-space/plugin-kanban/backend/internal/i18n"
	kb "github.com/antennae-space/plugin-kanban/backend/internal/kanban"

	"antennae.space/plugin-sdk/backend"
	"github.com/antennae-space/plugin-kanban/backend/internal/plugins"
)

// Git side of the tickets: worktree and branch of a ticket, its changes, and the end of
// its worktree when it is closed or abandoned (docs/design/kanban.md).
// gctx is what the git side of a ticket works on: the kanban, the main project, its
// runtime and git.
type gctx struct {
	loc  kb.Location
	root *Project
	rt   *Runtime
	git  kb.Git
}

func (k gctx) exists(p string) bool {
	if p == "" {
		return false
	}
	return statPath(p)
}

// gitHandler is a handler that needs the git of the project of the window.
func (s *K) gitHandler(f func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error)) handler {
	return func(ctx context.Context, c *client, p json.RawMessage) (any, error) {
		root, err := s.kanbanProject(c.project)
		if err != nil {
			return nil, err
		}
		rt, err := c.runtime()
		if err != nil {
			return nil, err
		}
		return s.withTimes(rt, root.ID)(f(ctx, c, gctx{loc: kanbanLoc(root), root: root, rt: rt, git: kb.Git{Run: runner{}, Root: root.Path, Exists: exists()}}, p))
	}
}

func (s *K) registerKanbanGit() {
	h := s.gitHandler
	exists := func(k gctx, p string) bool { return k.exists(p) }
	type idArg struct {
		ID    int64  `json:"id"`
		Base  string `json:"base"`
		Force bool   `json:"force"`
	}

	s.handle("kanban.start", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		a, err := bind[idArg](p)
		if err != nil {
			return nil, err
		}
		t, child, err := s.startTicket(ctx, k, a.ID, startOptions{base: a.Base, by: kb.ByUser, force: a.Force})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ticket": t, "project": child}, nil
	}))

	// kanban.open returns the project of the worktree of a ticket (registered again if needed).
	s.handle("kanban.open", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		a, err := bind[idArg](p)
		if err != nil {
			return nil, err
		}
		t, err := s.Kanban.Get(k.loc, a.ID)
		if err != nil {
			return nil, err
		}
		if !exists(k, t.Worktree) {
			return nil, i18n.New("this ticket has no worktree")
		}
		if t.Parent != 0 {
			if t, err = s.Kanban.Get(k.loc, t.Parent); err != nil {
				return nil, err
			}
		}
		child, err := s.putChild(t.ID, "#"+itoa(t.ID)+" "+t.Title, t.Worktree, false)
		if err != nil {
			return nil, err
		}
		return map[string]any{"project": child.ID}, nil
	}))

	s.handle("kanban.diff", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		a, err := bind[idArg](p)
		if err != nil {
			return nil, err
		}
		t, err := s.Kanban.Get(k.loc, a.ID)
		if err != nil {
			return nil, err
		}
		base := firstOf(a.Base, t.Base)
		if base == "" {
			base = k.git.DefaultBase(ctx)
		}
		// A closed ticket shows the change frozen at its closing (its branch may be merged).
		switch {
		case t.Parent != 0 && t.Snapshot != nil && (t.Status == kb.Done || t.Status == kb.Abandoned):
			return &kb.Diff{Base: base, From: t.Snapshot.Base, Head: t.Snapshot.Head, Files: t.Snapshot.Files, Source: "snapshot"}, nil
		case exists(k, t.Worktree):
			d, err := k.git.Changes(ctx, t.Worktree, t.Branch, base)
			// Merged: nothing left against the base, the change is the one frozen by the merge
			// (with what the worktree may still hold, uncommitted).
			if err != nil || t.Snapshot == nil || d.Ahead > 0 || !k.git.Merged(ctx, t.Branch, k.git.LocalBranch(ctx, base)) {
				return d, err
			}
			return &kb.Diff{Base: base, From: t.Snapshot.Base, Head: t.Snapshot.Head, Files: t.Snapshot.Files, Source: "snapshot", Dirty: d.Dirty}, nil
		case t.Snapshot != nil:
			return &kb.Diff{Base: base, From: t.Snapshot.Base, Head: t.Snapshot.Head, Files: t.Snapshot.Files, Source: "snapshot"}, nil
		case t.Branch != "" && k.git.IsRepo(ctx):
			return k.git.Changes(ctx, "", t.Branch, base)
		}
		return nil, nil
	}))

	s.handle("kanban.diff.file", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		a, err := bind[struct {
			ID     int64  `json:"id"`
			Path   string `json:"path"`
			From   string `json:"from"`
			Source string `json:"source"`
		}](p)
		if err != nil {
			return nil, err
		}
		t, err := s.Kanban.Get(k.loc, a.ID)
		if err != nil {
			return nil, err
		}
		if a.Source == "snapshot" && t.Snapshot != nil {
			return snapshotFile(t.Snapshot.Patch, a.Path), nil
		}
		wt := ""
		if exists(k, t.Worktree) {
			wt = t.Worktree
		}
		return k.git.FilePatch(ctx, wt, t.Branch, a.From, a.Path)
	}))

	// State of the branch of a ticket: rebase in its worktree, merge in the main folder.
	type gitInfo struct {
		Worktree *kb.State `json:"worktree,omitempty"`
		Main     kb.State  `json:"main"`
		Into     string    `json:"into"`
		Merged   bool      `json:"merged"`
		CanPR    bool      `json:"canPR"`
	}
	info := func(ctx context.Context, k gctx, t *kb.Ticket) gitInfo {
		base := firstOf(t.Base)
		if base == "" {
			base = k.git.DefaultBase(ctx)
		}
		gi := gitInfo{Main: k.git.State(ctx, k.root.Path), Into: k.git.LocalBranch(ctx, base), CanPR: k.git.CanPR(ctx)}
		if exists(k, t.Worktree) {
			st := k.git.State(ctx, t.Worktree)
			gi.Worktree = &st
		}
		if t.Branch != "" {
			gi.Merged = k.git.Merged(ctx, t.Branch, gi.Into)
		}
		return gi
	}
	ticketOf := func(k gctx, p json.RawMessage) (*kb.Ticket, error) {
		a, err := bind[idArg](p)
		if err != nil {
			return nil, err
		}
		return s.Kanban.Get(k.loc, a.ID)
	}
	s.handle("kanban.gitstate", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		t, err := ticketOf(k, p)
		if err != nil {
			return nil, err
		}
		if t.Branch == "" || !k.git.IsRepo(ctx) {
			return nil, nil
		}
		return info(ctx, k, t), nil
	}))
	// After a git operation: event in the history, windows told (git panels included).
	done := func(c *client, k gctx, t *kb.Ticket, key string, p kb.Params) {
		_ = s.Kanban.Event(k.loc, t.ID, kb.ByUser, key, p)
		s.emitKanban(k.root.ID, t.ID, nil)
		// git.changed: the IDE tells it after the git it runs.
	}
	s.handle("kanban.merge", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		a, err := bind[struct {
			ID     int64 `json:"id"`
			Squash bool  `json:"squash"`
		}](p)
		if err != nil {
			return nil, err
		}
		t, err := s.Kanban.Get(k.loc, a.ID)
		if err != nil {
			return nil, err
		}
		if t.Branch == "" {
			return nil, i18n.New("this ticket has no branch")
		}
		if err := lineageOpen(t); err != nil {
			return nil, err
		}
		gi := info(ctx, k, t)
		msg := "Merge #" + itoa(t.ID) + " " + t.Title + " (" + t.Branch + ")"
		if a.Squash {
			msg = "#" + itoa(t.ID) + " " + t.Title
		}
		// The change is frozen before the merge: afterwards the branch has nothing left
		// against its base.
		var snap *kb.Snapshot
		if d, err := k.git.Changes(ctx, "", t.Branch, gi.Into); err == nil && len(d.Files) > 0 {
			snap = &kb.Snapshot{Base: d.From, Head: d.Head, Files: d.Files, Patch: k.git.Patch(ctx, "", t.Branch, d.From, 2<<20)}
		}
		st, err := k.git.Merge(ctx, t.Branch, gi.Into, msg, a.Squash)
		if err != nil {
			return nil, err
		}
		if snap != nil && len(st.Conflicts) == 0 {
			_ = s.Kanban.SetGit(k.loc, t.ID, kb.GitState{Snapshot: snap})
		}
		// The commit of the merge, which a rollback reverts (#236).
		if len(st.Conflicts) == 0 {
			if head, err := k.git.Head(ctx, k.root.Path); err == nil {
				_ = s.Kanban.SetMergeCommit(k.loc, t.ID, head)
			}
		}
		how := "merge --no-ff"
		if a.Squash {
			how = "squash"
		}
		if len(st.Conflicts) > 0 {
			done(c, k, t, "Merge into {branch} ({how}) stopped: {n} file(s) in conflict", kb.Params{"branch": gi.Into, "how": how, "n": len(st.Conflicts)})
		} else {
			done(c, k, t, "Branch merged into {branch} ({how})", kb.Params{"branch": gi.Into, "how": how})
		}
		return info(ctx, k, t), nil
	}))
	// kanban.pr pushes the branch of the ticket and opens its pull request with gh.
	s.handle("kanban.pr", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		t, err := ticketOf(k, p)
		if err != nil {
			return nil, err
		}
		if t.Branch == "" {
			return nil, i18n.New("this ticket has no branch")
		}
		if err := lineageOpen(t); err != nil {
			return nil, err
		}
		if !k.git.CanPR(ctx) {
			return nil, i18n.New("a pull request needs a remote “origin” and the gh command")
		}
		base := firstOf(t.Base)
		if base == "" {
			base = k.git.DefaultBase(ctx)
		}
		url, err := k.git.OpenPR(ctx, t.Branch, base, "#"+itoa(t.ID)+" "+t.Title, kb.PRBody(t, c.language()))
		if err != nil {
			return nil, err
		}
		if err := s.Kanban.SetGit(k.loc, t.ID, kb.GitState{PR: &url}); err != nil {
			return nil, err
		}
		done(c, k, t, "Pull request opened: {url}", kb.Params{"url": url})
		return s.Kanban.Get(k.loc, t.ID)
	}))
	s.handle("kanban.rebase", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		t, err := ticketOf(k, p)
		if err != nil {
			return nil, err
		}
		if !exists(k, t.Worktree) {
			return nil, i18n.New("this ticket has no worktree")
		}
		if t.Parent != 0 {
			return nil, i18n.Errorf("a step is rebased with its lineage: see #%d", t.Parent)
		}
		_ = k.git.Fetch(ctx)
		base := firstOf(t.Base)
		if base == "" {
			base = k.git.DefaultBase(ctx)
		}
		st, err := k.git.Rebase(ctx, t.Worktree, base)
		if err != nil {
			return nil, err
		}
		if len(st.Conflicts) > 0 {
			done(c, k, t, "Rebase on {base} stopped: {n} file(s) in conflict", kb.Params{"base": base, "n": len(st.Conflicts)})
		} else {
			done(c, k, t, "Branch rebased on {base}", kb.Params{"base": base})
		}
		return info(ctx, k, t), nil
	}))
	// Continue or abort the operation in progress: where is "worktree" or "main".
	folder := func(k gctx, t *kb.Ticket, where string) (string, error) {
		if where == "main" {
			return k.root.Path, nil
		}
		if !exists(k, t.Worktree) {
			return "", i18n.New("this ticket has no worktree")
		}
		return t.Worktree, nil
	}
	for _, op := range []string{"continue", "abort"} {
		op := op
		s.handle("kanban."+op, h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
			a, err := bind[struct {
				ID    int64  `json:"id"`
				Where string `json:"where"`
			}](p)
			if err != nil {
				return nil, err
			}
			t, err := s.Kanban.Get(k.loc, a.ID)
			if err != nil {
				return nil, err
			}
			dir, err := folder(k, t, a.Where)
			if err != nil {
				return nil, err
			}
			before := k.git.State(ctx, dir)
			what := "Rebase"
			switch {
			case before.Revert:
				what = "Revert"
			case a.Where == "main":
				what = "Merge"
			}
			if op == "abort" {
				if err := k.git.Abort(ctx, dir); err != nil {
					return nil, err
				}
				done(c, k, t, what+" aborted", nil)
				return info(ctx, k, t), nil
			}
			st, err := k.git.Continue(ctx, dir)
			if err != nil {
				return nil, err
			}
			if len(st.Conflicts) > 0 {
				done(c, k, t, what+": new conflicts ({n} file(s))", kb.Params{"n": len(st.Conflicts)})
			} else if !st.Busy() {
				// The merge of the ticket, or the rollback of a consolidation, is committed.
				if head, err := k.git.Head(ctx, dir); err == nil && a.Where == "main" {
					switch {
					case before.Revert && kb.CanRollBack(t) == nil:
						_ = s.Kanban.RolledBack(k.loc, t.ID, head, kb.ByUser)
					case before.Merge || before.Squash:
						_ = s.Kanban.SetMergeCommit(k.loc, t.ID, head)
					}
				}
				done(c, k, t, what+" finished", nil)
			}
			return info(ctx, k, t), nil
		}))
	}

	// A consolidation (#236): the commits of its branch, each one dropped alone (a revert in
	// its worktree), and its rollback once merged (a revert of its merge in the main folder).
	type commitArg struct {
		ID     int64  `json:"id"`
		Commit string `json:"commit"`
	}
	worktreeOf := func(ctx context.Context, k gctx, p json.RawMessage) (*kb.Ticket, commitArg, string, error) {
		a, err := bind[commitArg](p)
		if err != nil {
			return nil, a, "", err
		}
		t, err := s.Kanban.Get(k.loc, a.ID)
		if err != nil {
			return nil, a, "", err
		}
		if !exists(k, t.Worktree) {
			return nil, a, "", i18n.New("this ticket has no worktree")
		}
		return t, a, info(ctx, k, t).Into, nil
	}
	s.handle("kanban.commits", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		t, _, into, err := worktreeOf(ctx, k, p)
		if err != nil {
			return nil, err
		}
		return k.git.Commits(ctx, t.Worktree, into)
	}))
	s.handle("kanban.drop", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		t, a, into, err := worktreeOf(ctx, k, p)
		if err != nil {
			return nil, err
		}
		if t.Kind != kb.KindConsolidation {
			return nil, i18n.New("only a commit of a consolidation can be dropped")
		}
		st, err := k.git.Drop(ctx, t.Worktree, into, a.Commit)
		if err != nil {
			return nil, err
		}
		if len(st.Conflicts) > 0 {
			done(c, k, t, "Drop of {commit} stopped: {n} file(s) in conflict", kb.Params{"commit": a.Commit[:min(7, len(a.Commit))], "n": len(st.Conflicts)})
		} else {
			done(c, k, t, "Commit {commit} dropped", kb.Params{"commit": a.Commit[:min(7, len(a.Commit))]})
		}
		return info(ctx, k, t), nil
	}))
	s.handle("kanban.rollback", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		t, err := ticketOf(k, p)
		if err != nil {
			return nil, err
		}
		if err := kb.CanRollBack(t); err != nil {
			return nil, err
		}
		gi := info(ctx, k, t)
		st, err := k.git.Revert(ctx, gi.Into, t.MergeCommit)
		if err != nil {
			return nil, err
		}
		if len(st.Conflicts) > 0 {
			done(c, k, t, "Rollback stopped: {n} file(s) in conflict", kb.Params{"n": len(st.Conflicts)})
			return info(ctx, k, t), nil
		}
		head, err := k.git.Head(ctx, k.root.Path)
		if err != nil {
			return nil, err
		}
		if err := s.Kanban.RolledBack(k.loc, t.ID, head, kb.ByUser); err != nil {
			return nil, err
		}
		s.emitKanban(k.root.ID, t.ID, nil)
		return info(ctx, k, t), nil
	}))

	// kanban.finish closes (done) or abandons a ticket: the change is frozen in the ticket,
	// the worktree and its project are removed; the branch is kept unless asked.
	s.handle("kanban.finish", h(func(ctx context.Context, c *client, k gctx, p json.RawMessage) (any, error) {
		a, err := bind[struct {
			ID           int64  `json:"id"`
			Status       string `json:"status"`
			Comment      string `json:"comment"`
			DeleteBranch bool   `json:"deleteBranch"`
			// Lineage: abandoning a ticket abandons its open children too.
			Lineage bool `json:"lineage"`
		}](p)
		if err != nil {
			return nil, err
		}
		return s.finishTicket(ctx, k, a.ID, a.Status, a.Comment, a.DeleteBranch, a.Lineage, kb.ByUser)
	}))
}

// finishTicket closes (done) or abandons a ticket for an actor: the user (kanban.finish), or
// Claude Code closing a merged ticket at the user's request (kanban_move).
func (s *K) finishTicket(ctx context.Context, k gctx, id int64, status, comment string, deleteBranch, lineage bool, by string) (*kb.Ticket, error) {
	if status != kb.Done && status != kb.Abandoned {
		return nil, i18n.New("unknown final status")
	}
	t, err := s.Kanban.Get(k.loc, id)
	if err != nil {
		return nil, err
	}
	if !kb.CanMove(t.Status, status, by) {
		return nil, i18n.New("this ticket cannot move to this status")
	}
	// Before the worktree goes: the open test feedback keeps the ticket To test.
	if status == kb.Done && t.FeedbackOpen > 0 {
		return nil, i18n.Errorf("%d test feedback(s) not handled yet", t.FeedbackOpen)
	}
	if t.Parent != 0 {
		return s.finishChild(ctx, k, t, status, comment, by)
	}
	if open := kb.OpenChildren(t); len(open) > 0 {
		if status == kb.Done || !lineage {
			return nil, lineageOpen(t)
		}
		for _, id := range open {
			if err := s.Kanban.Move(k.loc, id, kb.Abandoned, by, comment); err != nil {
				return nil, err
			}
			s.emitKanban(k.root.ID, id, nil)
		}
	}
	wt := ""
	if k.exists(t.Worktree) {
		wt = t.Worktree
	}
	if status == kb.Done && t.Branch != "" && k.git.IsRepo(ctx) {
		base := firstOf(t.Base)
		if base == "" {
			base = k.git.DefaultBase(ctx)
		}
		// Already merged: keep the change frozen by the merge.
		merged := t.Snapshot != nil && k.git.Merged(ctx, t.Branch, k.git.LocalBranch(ctx, base))
		if d, err := k.git.Changes(ctx, wt, t.Branch, base); err == nil && !merged {
			snap := &kb.Snapshot{Base: d.From, Head: d.Head, Files: d.Files, Patch: k.git.Patch(ctx, wt, t.Branch, d.From, 2<<20)}
			_ = s.Kanban.SetGit(k.loc, t.ID, kb.GitState{Snapshot: snap})
		}
	}
	if err := s.removeWorktree(ctx, k.rt, k.loc, k.root, k.git, t, wt); err != nil {
		return nil, err
	}
	if deleteBranch && t.Branch != "" {
		if err := k.git.DeleteBranch(ctx, t.Branch); err != nil {
			_ = s.Kanban.Event(k.loc, t.ID, by, "Branch not deleted: {error}", kb.Params{"error": err.Error()})
		} else {
			empty := ""
			_ = s.Kanban.SetGit(k.loc, t.ID, kb.GitState{Branch: &empty})
			_ = s.Kanban.Event(k.loc, t.ID, by, "Branch {branch} deleted", kb.Params{"branch": t.Branch})
		}
	}
	if err := s.Kanban.Move(k.loc, t.ID, status, by, comment); err != nil {
		return nil, err
	}
	s.emitKanban(k.root.ID, t.ID, nil)
	return s.Kanban.Get(k.loc, t.ID)
}

// removeWorktree removes the worktree of a ticket and the project opened on it.
func (s *K) removeWorktree(ctx context.Context, rt *Runtime, loc kb.Location, root *Project, g kb.Git, t *kb.Ticket, wt string) error {
	child := childID(root.ID, t.ID)
	// Its agent sessions end with it, even when no window had it open.
	if ag := s.agents(rt); ag != nil {
		ag.Purge(child)
	}
	if wt != "" {
		if err := g.RemoveWorktree(ctx, wt); err != nil {
			return err
		}
		_ = s.Kanban.Event(loc, t.ID, kb.ByUser, "Worktree removed", nil)
	}
	// Its project goes last (its runtime closed, its desk dropped): the IDE does it, and this
	// backend may be the worktree's own.
	_ = backend.UnregisterWorktree(s.base, t.ID)
	if t.Worktree != "" {
		empty := ""
		return s.Kanban.SetGit(loc, t.ID, kb.GitState{Worktree: &empty})
	}
	return nil
}

type startOptions struct {
	base, by string
	force    bool
	prepare  bool
}

// startTicket is the start path for the IDE and MCP. A Supervisor prepares the
// worktree without running the saved setup commands.
func (s *K) startTicket(ctx context.Context, k gctx, id int64, opt startOptions) (*kb.Ticket, string, error) {
	unlock, err := lockTicketStart(ctx, k.loc.Project)
	if err != nil {
		return nil, "", err
	}
	defer unlock()
	t, err := s.Kanban.Get(k.loc, id)
	if err != nil {
		return nil, "", err
	}
	if t.Status == kb.Done || t.Status == kb.Abandoned || t.Status == kb.New {
		return nil, "", i18n.New("the ticket must be “To do”, “In progress” or “To test”")
	}
	if opt.prepare && strings.TrimSpace(t.Plan) == "" {
		return nil, "", fmt.Errorf("ticket #%d has no plan", id)
	}
	// The worktree of a development is the Git plugin's capability: the plugin requires it, so
	// it is on whenever the Kanban is.
	// Only the user may go past the order of the lineages, and it stays in the history.
	var forced []kb.Blocker
	if t.Status == kb.Todo {
		bl, err := s.ticketBlockers(ctx, k, t.ID)
		if err != nil {
			return nil, "", err
		}
		if len(bl) > 0 && (!opt.force || opt.by != kb.ByUser) {
			return nil, "", blockedError(bl)
		}
		forced = bl
	}
	// The worktree of a lineage is the one of its root.
	owner := t
	if t.Parent != 0 {
		if owner, err = s.Kanban.Get(k.loc, t.Parent); err != nil {
			return nil, "", err
		}
		if opt.prepare {
			if _, err := existingTicketWorktree(ctx, k, owner); err != nil {
				return nil, "", err
			}
			if t.Worktree != "" && (t.Worktree != owner.Worktree || t.Branch != owner.Branch) {
				return nil, "", fmt.Errorf("ticket #%d does not reference its lineage worktree", id)
			}
		}
		if !k.exists(t.Worktree) {
			if err := s.startChild(ctx, k, t, opt.by); err != nil {
				return nil, "", err
			}
		}
	} else if !k.exists(t.Worktree) {
		if !k.git.IsRepo(ctx) {
			return nil, "", &plugins.CodedError{Code: "not_git", Err: i18n.New("the project is not a git repository: cannot create the branch of the ticket")}
		}
		if !k.git.HasCommit(ctx) {
			return nil, "", &plugins.CodedError{Code: "not_git", Err: i18n.New("the repository has no commit yet: cannot create the branch of the ticket")}
		}
		branch, dir := k.git.Names(t.ID, t.Title)
		if t.Branch != "" {
			branch = t.Branch
		}
		if opt.prepare {
			if t.Worktree != "" {
				dir = t.Worktree
			}
			dir, err = ticketWorktreePath(k.root.Path, dir, false)
			if err != nil {
				return nil, "", err
			}
		}
		if err := s.ignoreWorktrees(k.root, k.rt); err != nil {
			return nil, "", err
		}
		var fetchErr error
		if !opt.prepare {
			fetchErr = k.git.Fetch(ctx)
		}
		meta, _ := s.Kanban.Meta(k.loc)
		base := firstOf(opt.base, t.Base, meta["base"])
		if base == "" {
			base = k.git.DefaultBase(ctx)
		}
		initialBase := base
		local, dep := s.localBase(ctx, k, t, base)
		if local != "" {
			base = local
		}
		if err := k.git.AddWorktree(ctx, dir, branch, base, !opt.prepare || t.Branch != ""); err != nil {
			return nil, "", err
		}
		var setup string
		var setupErr error
		if !opt.prepare {
			setup, setupErr = s.setupScript(k.rt)
		}
		state := ""
		if setup != "" {
			state = "running"
		} else if setupErr != nil {
			state = "error"
		}
		git := kb.GitState{Branch: &branch, Base: &base, Worktree: &dir, Setup: &state}
		if setupErr != nil {
			msg := setupErr.Error()
			git.SetupLog = &msg
		}
		if err := s.Kanban.SetGit(k.loc, t.ID, git); err != nil {
			return nil, "", err
		}
		if local != "" {
			_ = s.Kanban.Event(k.loc, t.ID, opt.by, "Started from {local}: it holds #{dep}, not in {base} yet", kb.Params{"local": local, "dep": dep, "base": initialBase})
		}
		if fetchErr != nil {
			_ = s.Kanban.Event(k.loc, t.ID, opt.by, "Worktree created: branch {branch} from {base} (git fetch failed: {error})", kb.Params{"branch": branch, "base": base, "error": fetchErr.Error()})
		} else {
			_ = s.Kanban.Event(k.loc, t.ID, opt.by, "Worktree created: branch {branch} from {base}", kb.Params{"branch": branch, "base": base})
		}
		if setupErr != nil {
			_ = s.Kanban.Event(k.loc, t.ID, opt.by, "Worktree setup failed: {error}", kb.Params{"error": setupErr.Error()})
		}
		if setup != "" {
			go s.runSetup(k.loc, k.root.ID, t.ID, dir)
		}
	}
	t, err = s.Kanban.Get(k.loc, id)
	if err != nil {
		return nil, "", err
	}
	if owner.ID == t.ID {
		owner = t
	}
	dir := owner.Worktree
	if opt.prepare {
		dir, err = existingTicketWorktree(ctx, k, owner)
		if err != nil {
			return nil, "", err
		}
	}
	child, err := s.putChild(owner.ID, "#"+itoa(owner.ID)+" "+owner.Title, dir, opt.prepare)
	if err != nil {
		return nil, "", err
	}
	if t.Status == kb.Todo {
		if len(forced) > 0 {
			_ = s.Kanban.Event(k.loc, t.ID, opt.by, "Started despite: {blockers}", kb.Params{"blockers": kb.BlockersText(forced)})
		}
		if err := s.Kanban.Move(k.loc, t.ID, kb.InProgress, opt.by, ""); err != nil {
			return nil, "", err
		}
	}
	t, err = s.Kanban.Get(k.loc, id)
	if err != nil {
		return nil, "", err
	}
	if opt.prepare {
		t.Worktree, err = filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, "", err
		}
	}
	s.emitKanban(k.root.ID, t.ID, nil)
	return t, child.ID, nil
}

// ignoreWorktrees keeps .ide, its worktrees included, out of the repository (also on an
// SSH host): the IDE does it.
func (s *K) ignoreWorktrees(*Project, *Runtime) error { return backend.KeepIdeOut(s.base) }

// setupScript tells whether the project has setup commands for a new worktree (the IDE runs
// them, runSetup): their names, "" when none.
func (s *K) setupScript(rt *Runtime) (string, error) {
	list, err := s.projectCommands(s.base)
	if err != nil {
		return "", err
	}
	var names []string
	for _, c := range list {
		if c.Flag == "setup" {
			names = append(names, c.Name)
		}
	}
	return strings.Join(names, ", "), nil
}

// runSetup runs the setup commands of the project in a new worktree (npm install…), through
// the IDE.
func (s *K) runSetup(loc kb.Location, rootID string, id int64, dir string) {
	ctx, cancel := context.WithTimeout(s.base, 15*time.Minute)
	defer cancel()
	log, ok, err := backend.SetupWorktree(ctx, dir)
	if len(log) > 20000 {
		log = "…\n" + log[len(log)-20000:]
	}
	state, key, p := "ok", "Worktree setup finished", kb.Params(nil)
	if err == nil && !ok {
		err = i18n.New("a setup command failed")
	}
	if err != nil {
		state, key, p = "error", "Worktree setup failed: {error}", kb.Params{"error": err.Error()}
		log += "\n" + err.Error()
	}
	_ = s.Kanban.SetGit(loc, id, kb.GitState{Setup: &state, SetupLog: &log})
	_ = s.Kanban.Event(loc, id, kb.ByUser, key, p)
	s.emitKanban(rootID, id, nil)
}

// snapshotFile extracts the diff of one file from a whole patch.
func snapshotFile(patch, p string) string {
	var b strings.Builder
	in := false
	for _, line := range strings.SplitAfter(patch, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			in = strings.HasSuffix(strings.TrimSpace(line), " b/"+p)
		}
		if in {
			b.WriteString(line)
		}
	}
	return b.String()
}

func firstOf(v ...string) string {
	for _, x := range v {
		if strings.TrimSpace(x) != "" {
			return strings.TrimSpace(x)
		}
	}
	return ""
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
