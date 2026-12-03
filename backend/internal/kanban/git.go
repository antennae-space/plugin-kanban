package kanban

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/antennae-space/plugin-kanban/backend/internal/i18n"
)

// Runner runs git and gh for the plugin: the IDE runs them (backend.Git, backend.GH), with the
// user's keys, on this machine or the SSH host.
type Runner interface {
	Git(ctx context.Context, dir string, args ...string) (string, error)
	// GitAny is Git keeping the output whatever the exit code (diff --no-index exits 1 on a
	// difference).
	GitAny(ctx context.Context, dir string, args ...string) (string, error)
	GH(ctx context.Context, args ...string) (string, error)
	HasGH(ctx context.Context) bool
}

// Git runs the git operations of the tickets in the main folder of a project (locally or
// on the SSH host): worktrees, branches, diff, merge and rebase.
type Git struct {
	Run  Runner
	Root string // main folder of the project
	// Exists tells whether a file of git is there (its state: a rebase, a squash), when the
	// backend reads the repository (a project of this machine); nil over SSH.
	Exists func(path string) bool
}

// gitPathExists tells whether a path of git (rebase-merge, SQUASH_MSG) exists in the
// repository of dir: by the file when the backend reads it, else by what git says.
func (g Git) gitPathExists(ctx context.Context, dir, name string) (bool, bool) {
	if g.Exists == nil {
		return false, false
	}
	out, err := g.git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-path", name)
	if err != nil {
		return false, false
	}
	return g.Exists(strings.TrimSpace(out)), true
}

func (g Git) git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := g.Run.Git(ctx, dir, append([]string{"-c", "core.quotepath=off", "-c", "color.ui=false"}, args...)...)
	if err != nil {
		return out, errors.New(strings.TrimSpace(strings.TrimPrefix(err.Error(), "fatal: ")))
	}
	return out, nil
}

// Names returns the branch and the worktree folder of a ticket.
func (g Git) Names(id int64, title string) (branch, dir string) {
	name := strconv.FormatInt(id, 10)
	if s := Slug(title); s != "" {
		name += "-" + s
	}
	return "ticket/" + name, path.Join(g.Root, ".ide", "worktrees", name)
}

func (g Git) IsRepo(ctx context.Context) bool {
	_, err := g.git(ctx, g.Root, "rev-parse", "--git-dir")
	return err == nil
}

// HasCommit is false for a repository whose branch has no commit yet.
func (g Git) HasCommit(ctx context.Context) bool { return g.verify(ctx, g.Root, "HEAD") }

func (g Git) verify(ctx context.Context, dir, ref string) bool {
	_, err := g.git(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}

// Head is the commit checked out in a folder.
func (g Git) Head(ctx context.Context, dir string) (string, error) {
	out, err := g.git(ctx, dir, "rev-parse", "HEAD")
	return strings.TrimSpace(out), err
}

// DefaultBase is origin/main when it exists, else main, else the current branch.
func (g Git) DefaultBase(ctx context.Context) string {
	for _, ref := range []string{"origin/main", "origin/master", "main", "master"} {
		if g.verify(ctx, g.Root, ref) {
			return ref
		}
	}
	out, err := g.git(ctx, g.Root, "branch", "--show-current")
	if err == nil && strings.TrimSpace(out) != "" {
		return strings.TrimSpace(out)
	}
	return "HEAD"
}

// Fetch updates the remote branches (ignored without a remote).
func (g Git) Fetch(ctx context.Context) error {
	out, err := g.git(ctx, g.Root, "remote")
	if err != nil || strings.TrimSpace(out) == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, err = g.git(ctx, g.Root, "fetch", "--quiet", "--prune")
	return err
}

// AddWorktree creates the worktree of a ticket, with a new branch from base unless the
// branch already exists (a reopened ticket).
func (g Git) AddWorktree(ctx context.Context, dir, branch, base string, reuseBranch bool) error {
	if reuseBranch && g.verify(ctx, g.Root, "refs/heads/"+branch) {
		_, err := g.git(ctx, g.Root, "worktree", "add", "--", dir, branch)
		return err
	}
	if !g.verify(ctx, g.Root, base) {
		return i18n.Errorf("base not found: %s", base)
	}
	_, err := g.git(ctx, g.Root, "worktree", "add", "--no-track", "-b", branch, "--", dir, base)
	return err
}

// CheckWorktree checks the repository's registration and the checkout at dir.
func (g Git) CheckWorktree(ctx context.Context, dir, branch string) error {
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	list, err := g.git(ctx, g.Root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	for _, entry := range strings.Split(list, "\x00\x00") {
		fields := strings.Split(entry, "\x00")
		if fields[0] != "worktree "+canonical || !slices.Contains(fields, "branch refs/heads/"+branch) {
			continue
		}
		top, err := g.git(ctx, dir, "rev-parse", "--show-toplevel")
		if err != nil {
			return err
		}
		here, err := g.git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return err
		}
		main, err := g.git(ctx, g.Root, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return err
		}
		head, err := g.git(ctx, dir, "symbolic-ref", "--quiet", "HEAD")
		if err != nil {
			return err
		}
		if strings.TrimSuffix(top, "\n") == canonical && here == main && strings.TrimSpace(head) == "refs/heads/"+branch {
			return nil
		}
	}
	return fmt.Errorf("%s is not a worktree of this repository on branch %s", dir, branch)
}

func (g Git) RemoveWorktree(ctx context.Context, dir string) error {
	_, err := g.git(ctx, g.Root, "worktree", "remove", "--force", dir)
	if err != nil && strings.Contains(err.Error(), "is not a working tree") {
		_, _ = g.git(ctx, g.Root, "worktree", "prune")
		return nil
	}
	return err
}

func (g Git) DeleteBranch(ctx context.Context, branch string) error {
	_, err := g.git(ctx, g.Root, "branch", "-D", branch)
	return err
}

// Diff is the change of a ticket against its base.
type Diff struct {
	Base   string     `json:"base"`
	From   string     `json:"from"` // merge base
	Head   string     `json:"head"`
	Files  []DiffFile `json:"files"`
	Source string     `json:"source"` // worktree | branch
	Ahead  int        `json:"ahead"`  // commits of the branch not in the base
	Behind int        `json:"behind"` // commits of the base not in the branch
	Dirty  bool       `json:"dirty"`  // uncommitted changes in the worktree
}

// Changes lists the files changed by a ticket: in its worktree (commits and uncommitted
// changes, untracked files included) or, without worktree, on its branch.
func (g Git) Changes(ctx context.Context, worktree, branch, base string) (*Diff, error) {
	d := &Diff{Base: base, Files: []DiffFile{}}
	dir, head := g.Root, branch
	if worktree != "" {
		dir, head, d.Source = worktree, "HEAD", "worktree"
	} else {
		d.Source = "branch"
	}
	if !g.verify(ctx, dir, head) {
		return nil, i18n.Errorf("branch not found: %s", branch)
	}
	if !g.verify(ctx, dir, base) {
		return nil, i18n.Errorf("base not found: %s", base)
	}
	mb, err := g.git(ctx, dir, "merge-base", base, head)
	if err != nil {
		return nil, err
	}
	d.From = strings.TrimSpace(mb)
	h, _ := g.git(ctx, dir, "rev-parse", head)
	d.Head = strings.TrimSpace(h)
	if out, err := g.git(ctx, dir, "rev-list", "--left-right", "--count", base+"..."+head); err == nil {
		f := strings.Fields(out)
		if len(f) == 2 {
			d.Behind, _ = strconv.Atoi(f[0])
			d.Ahead, _ = strconv.Atoi(f[1])
		}
	}
	args := []string{"diff", "-M", "--name-status", "-z", d.From}
	stat := []string{"diff", "-M", "--numstat", "-z", d.From}
	if worktree == "" {
		args = append(args, head)
		stat = append(stat, head)
	}
	out, err := g.git(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	byPath := map[string]*DiffFile{}
	f := strings.Split(out, "\x00")
	for i := 0; i+1 < len(f); i++ {
		st := f[i]
		if st == "" {
			continue
		}
		p := f[i+1]
		i++
		if st[0] == 'R' || st[0] == 'C' {
			if i+1 < len(f) {
				p = f[i+1]
				i++
			}
		}
		d.Files = append(d.Files, DiffFile{Path: p, Status: st[:1]})
	}
	for i := range d.Files {
		byPath[d.Files[i].Path] = &d.Files[i]
	}
	if out, err := g.git(ctx, dir, stat...); err == nil {
		recs := strings.Split(out, "\x00")
		for i := 0; i < len(recs); i++ {
			parts := strings.SplitN(recs[i], "\t", 3)
			if len(parts) < 3 {
				continue
			}
			p := parts[2]
			if p == "" && i+2 < len(recs) { // rename: "a\tb\t" then old, new
				p = recs[i+2]
				i += 2
			}
			if df := byPath[p]; df != nil {
				df.Added, _ = strconv.Atoi(parts[0])
				df.Removed, _ = strconv.Atoi(parts[1])
			}
		}
	}
	if worktree != "" {
		if out, err := g.git(ctx, dir, "status", "--porcelain", "-z"); err == nil && strings.TrimSpace(out) != "" {
			d.Dirty = true
		}
		if out, err := g.git(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z"); err == nil {
			for _, p := range strings.Split(out, "\x00") {
				if p != "" && byPath[p] == nil {
					// Its lines: what a diff with no file adds (exit code 1 on a difference).
					n := 0
					if data, _ := g.Run.GitAny(ctx, dir, "diff", "--no-index", "--numstat", "--", "/dev/null", p); data != "" {
						n, _ = strconv.Atoi(strings.Fields(data + " 0")[0])
					}
					d.Files = append(d.Files, DiffFile{Path: p, Status: "?", Added: n})
				}
			}
		}
	}
	return d, nil
}

// Fixed prefixes: the user's configuration (mnemonicPrefix, noprefix) must not change them.
const prefixA, prefixB = "--src-prefix=a/", "--dst-prefix=b/"

// FilePatch is the unified diff of one file of a ticket (from the merge base).
func (g Git) FilePatch(ctx context.Context, worktree, branch, from, p string) (string, error) {
	if worktree == "" {
		return g.git(ctx, g.Root, "diff", "-M", prefixA, prefixB, from, branch, "--", p)
	}
	out, err := g.git(ctx, worktree, "diff", "-M", prefixA, prefixB, from, "--", p)
	if err == nil && out == "" {
		// Untracked file: everything is added (exit code 1 when there is a difference).
		data, _ := g.Run.GitAny(ctx, worktree, "-c", "color.ui=false", "diff", "--no-index", prefixA, prefixB, "--", "/dev/null", p)
		return data, nil
	}
	return out, err
}

// Patch is the whole diff of a ticket (frozen in the ticket when it is closed).
func (g Git) Patch(ctx context.Context, worktree, branch, from string, max int) string {
	var out string
	if worktree == "" {
		out, _ = g.git(ctx, g.Root, "diff", "-M", prefixA, prefixB, from, branch)
	} else {
		_, _ = g.git(ctx, worktree, "add", "-A", "-N")
		out, _ = g.git(ctx, worktree, "diff", "-M", prefixA, prefixB, from)
	}
	if len(out) > max {
		out = out[:max] + "\n… (diff cut)\n"
	}
	return out
}

// LocalBranch is the local branch a ticket merges into: main for origin/main.
func (g Git) LocalBranch(ctx context.Context, base string) string {
	if out, err := g.git(ctx, g.Root, "remote"); err == nil {
		for _, r := range strings.Fields(out) {
			if strings.HasPrefix(base, r+"/") {
				return strings.TrimPrefix(base, r+"/")
			}
		}
	}
	return base
}

// State tells what is in progress in a folder: rebase, merge, and the files in conflict.
type State struct {
	Rebase bool `json:"rebase"`
	Merge  bool `json:"merge"`
	// Squash: a merge --squash stopped by a conflict (no MERGE_HEAD, a SQUASH_MSG and
	// changes in the index).
	Squash bool `json:"squash"`
	// Revert: a git revert stopped by a conflict (REVERT_HEAD): the Drop of a commit in a
	// worktree, the rollback of a consolidation in the main folder.
	Revert    bool     `json:"revert"`
	Conflicts []string `json:"conflicts"`
}

// Busy tells whether a rebase or a merge waits in the folder.
func (s State) Busy() bool { return s.Rebase || s.Merge || s.Squash || s.Revert }

func (g Git) State(ctx context.Context, dir string) State {
	st := State{Conflicts: []string{}}
	// A rebase in progress: its folder (the IDE runs no shell for the plugin), else over SSH
	// its REBASE_HEAD.
	merge, known := g.gitPathExists(ctx, dir, "rebase-merge")
	apply, _ := g.gitPathExists(ctx, dir, "rebase-apply")
	if known {
		st.Rebase = merge || apply
	} else if _, err := g.git(ctx, dir, "rev-parse", "-q", "--verify", "REBASE_HEAD"); err == nil {
		st.Rebase = true
	}
	if _, err := g.git(ctx, dir, "rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
		st.Merge = true
	}
	if _, err := g.git(ctx, dir, "rev-parse", "-q", "--verify", "REVERT_HEAD"); err == nil {
		st.Revert = true
	}
	if out, err := g.git(ctx, dir, "diff", "--name-only", "--diff-filter=U", "-z"); err == nil {
		for _, p := range strings.Split(out, "\x00") {
			if p != "" {
				st.Conflicts = append(st.Conflicts, p)
			}
		}
	}
	// A merge --squash stopped by a conflict: its SQUASH_MSG and changes in the index (over
	// SSH, conflicts without MERGE_HEAD).
	if !st.Merge && !st.Rebase && !st.Revert {
		if squash, known := g.gitPathExists(ctx, dir, "SQUASH_MSG"); known {
			if squash {
				_, staged := g.git(ctx, dir, "diff", "--cached", "--quiet")
				st.Squash = len(st.Conflicts) > 0 || staged != nil
			}
		} else {
			st.Squash = len(st.Conflicts) > 0
		}
	}
	return st
}

// Merged tells whether a branch is contained in another one.
func (g Git) Merged(ctx context.Context, branch, into string) bool {
	_, err := g.git(ctx, g.Root, "merge-base", "--is-ancestor", branch, into)
	return err == nil
}

// Integrated tells whether every commit of a branch is in another one, merged or applied
// there under another hash (git cherry: same patch).
func (g Git) Integrated(ctx context.Context, branch, into string) bool {
	if g.Merged(ctx, branch, into) {
		return true
	}
	out, err := g.git(ctx, g.Root, "cherry", into, branch)
	return err == nil && !strings.Contains("\n"+out, "\n+")
}

// Merge merges the branch of a ticket into the local base branch, in the main folder.
// A conflict leaves the merge in progress (no automatic abort).
func (g Git) Merge(ctx context.Context, branch, into, message string, squash bool) (State, error) {
	cur, _ := g.git(ctx, g.Root, "branch", "--show-current")
	if cur = strings.TrimSpace(cur); cur != into {
		return State{}, i18n.Errorf("the main folder is on the branch “%s”: switch to “%s” to merge", cur, into)
	}
	if st := g.State(ctx, g.Root); st.Busy() {
		return st, i18n.New("a merge or a rebase is already in progress in the main folder")
	}
	// Uncommitted changes of the main folder are put aside and applied again after the
	// merge (by git, also after a conflict once the merge is committed or aborted).
	var err error
	if squash {
		if _, err = g.git(ctx, g.Root, "merge", "--squash", "--autostash", branch); err == nil {
			_, err = g.git(ctx, g.Root, "commit", "-m", message)
		}
	} else {
		_, err = g.git(ctx, g.Root, "merge", "--no-ff", "--autostash", "-m", message, branch)
	}
	st := g.State(ctx, g.Root)
	if err != nil && len(st.Conflicts) == 0 {
		return st, err
	}
	return st, nil
}

// Rebase replays the branch of a ticket on its base, in its worktree.
func (g Git) Rebase(ctx context.Context, worktree, base string) (State, error) {
	if st := g.State(ctx, worktree); st.Busy() {
		return st, i18n.New("a rebase is already in progress in the worktree")
	}
	_, err := g.git(ctx, worktree, "-c", "core.editor=true", "-c", "core.commentChar=auto", "rebase", "--autostash", base)
	st := g.State(ctx, worktree)
	if err != nil && len(st.Conflicts) == 0 && !st.Rebase {
		return st, err
	}
	return st, nil
}

// Continue goes on with the rebase or the merge in progress in a folder (conflicts fixed
// and added); Abort cancels it.
func (g Git) Continue(ctx context.Context, dir string) (State, error) {
	st := g.State(ctx, dir)
	if len(st.Conflicts) > 0 {
		return st, i18n.Errorf("%d file(s) still in conflict: fix them, then git add", len(st.Conflicts))
	}
	var err error
	switch {
	case st.Rebase:
		// Ticket commits start with "#<n>": "#" must not be the comment character.
		_, err = g.git(ctx, dir, "-c", "core.editor=true", "-c", "core.commentChar=auto", "rebase", "--continue")
	case st.Revert:
		_, err = g.git(ctx, dir, "-c", "core.editor=true", "-c", "core.commentChar=auto", "revert", "--continue")
	case st.Merge, st.Squash:
		_, err = g.git(ctx, dir, "-c", "core.commentChar=auto", "commit", "--no-edit")
	default:
		return st, i18n.New("no rebase or merge in progress")
	}
	st = g.State(ctx, dir)
	if err != nil && len(st.Conflicts) == 0 {
		return st, err
	}
	return st, nil
}

func (g Git) Abort(ctx context.Context, dir string) error {
	st := g.State(ctx, dir)
	var err error
	switch {
	case st.Rebase:
		_, err = g.git(ctx, dir, "rebase", "--abort")
	case st.Revert:
		_, err = g.git(ctx, dir, "revert", "--abort")
	case st.Merge:
		_, err = g.git(ctx, dir, "merge", "--abort")
	case st.Squash:
		// reset --merge would move the changes put aside by the merge to the stash list:
		// they are applied again here (kept in the stash list on a conflict).
		stash, _ := g.git(ctx, dir, "rev-parse", "-q", "--verify", "MERGE_AUTOSTASH")
		if stash = strings.TrimSpace(stash); stash != "" {
			_, _ = g.git(ctx, dir, "update-ref", "-d", "MERGE_AUTOSTASH")
		}
		if _, err = g.git(ctx, dir, "reset", "--merge"); err == nil && g.Exists != nil {
			// Its message goes with it (the file, the backend reads the repository).
			if out, perr := g.git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-path", "SQUASH_MSG"); perr == nil {
				removeFile(strings.TrimSpace(out))
			}
		}
		if stash != "" {
			if _, aerr := g.git(ctx, dir, "stash", "apply", stash); aerr != nil {
				_, _ = g.git(ctx, dir, "stash", "store", "-m", "web-ide: changes put aside by the merge", stash)
				if err == nil {
					err = i18n.New("your uncommitted changes could not be applied again: they are kept in the git stash")
				}
			}
		}
	}
	return err
}

// removeFile removes a file of the repository (a SQUASH_MSG), quietly.
var removeFile = func(path string) { _ = os.Remove(path) }

// Commit is a commit of the branch of a ticket.
type Commit struct {
	Hash    string `json:"hash"`
	Subject string `json:"subject"`
}

// Commits lists the commits of the worktree of a ticket that its base does not have, the
// newest first.
func (g Git) Commits(ctx context.Context, worktree, base string) ([]Commit, error) {
	out, err := g.git(ctx, worktree, "log", "--format=%H%x00%s", base+"..HEAD")
	if err != nil {
		return nil, err
	}
	list := []Commit{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if h, subj, ok := strings.Cut(line, "\x00"); ok {
			list = append(list, Commit{Hash: h, Subject: subj})
		}
	}
	return list, nil
}

// Drop reverts one commit of the branch of a ticket in its worktree (git revert, so the
// branch keeps the trace): the rejection of one lesson of a consolidation. A conflict leaves
// the revert in progress.
func (g Git) Drop(ctx context.Context, worktree, base, commit string) (State, error) {
	if st := g.State(ctx, worktree); st.Busy() {
		return st, i18n.New("a rebase, a merge or a revert is already in progress in the worktree")
	}
	if _, err := g.git(ctx, worktree, "merge-base", "--is-ancestor", commit, "HEAD"); err != nil {
		return State{}, i18n.New("this commit is not on the branch of the ticket")
	}
	if _, err := g.git(ctx, worktree, "merge-base", "--is-ancestor", commit, base); err == nil {
		return State{}, i18n.New("this commit is already in the base")
	}
	return g.revert(ctx, worktree, commit)
}

// Revert reverts a commit of the local base branch in the main folder: the rollback of a
// merged consolidation. A merge commit is reverted against its first parent. Never forced:
// git refuses when uncommitted changes touch the same files, and a conflict leaves the revert
// in progress.
func (g Git) Revert(ctx context.Context, into, commit string) (State, error) {
	cur, _ := g.git(ctx, g.Root, "branch", "--show-current")
	if cur = strings.TrimSpace(cur); cur != into {
		return State{}, i18n.Errorf("the main folder is on the branch “%s”: switch to “%s” to roll back", cur, into)
	}
	if st := g.State(ctx, g.Root); st.Busy() {
		return st, i18n.New("a merge, a rebase or a revert is already in progress in the main folder")
	}
	if _, err := g.git(ctx, g.Root, "merge-base", "--is-ancestor", commit, into); err != nil {
		return State{}, i18n.Errorf("the commit %s is not on “%s”", short(commit), into)
	}
	return g.revert(ctx, g.Root, commit)
}

func (g Git) revert(ctx context.Context, dir, commit string) (State, error) {
	args := []string{"-c", "core.editor=true", "revert", "--no-edit"}
	if parents, err := g.git(ctx, dir, "rev-list", "--parents", "-n", "1", commit); err == nil && len(strings.Fields(parents)) > 2 {
		args = append(args, "-m", "1")
	}
	_, err := g.git(ctx, dir, append(args, commit)...)
	st := g.State(ctx, dir)
	if err != nil && len(st.Conflicts) == 0 {
		return st, err
	}
	return st, nil
}

func short(hash string) string {
	if len(hash) > 7 {
		return hash[:7]
	}
	return hash
}
