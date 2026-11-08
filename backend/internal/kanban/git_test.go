package kanban

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// execRunner runs the git of the machine.
type execRunner struct{}

func (execRunner) Git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	return string(out), err
}
func (r execRunner) GitAny(ctx context.Context, dir string, args ...string) (string, error) {
	return r.Git(ctx, dir, args...)
}
func (execRunner) GH(context.Context, ...string) (string, error) { return "", nil }
func (execRunner) HasGH(context.Context) bool                    { return false }

func TestIntegrated(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	ctx, dir := context.Background(), t.TempDir()
	g := Git{Run: execRunner{}, Root: dir}
	run := func(args ...string) {
		t.Helper()
		if out, err := g.Run.Git(ctx, dir, args...); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	commit := func(file string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(file), 0o644); err != nil {
			t.Fatal(err)
		}
		run("add", file)
		run("commit", "-q", "-m", file)
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	commit("base")
	// merged: an ancestor of main.
	run("branch", "merged")
	// picked: its commit applied on main under another hash.
	run("switch", "-q", "-c", "picked")
	commit("f")
	run("switch", "-q", "main")
	commit("other")
	run("cherry-pick", "picked")
	// open: a commit main does not have.
	run("switch", "-q", "-c", "open")
	commit("g")
	run("switch", "-q", "main")
	if !g.Integrated(ctx, "merged", "main") || g.Merged(ctx, "picked", "main") {
		t.Fatal("merged branch")
	}
	if !g.Integrated(ctx, "picked", "main") {
		t.Fatal("a branch whose commits are applied on main is integrated")
	}
	if g.Integrated(ctx, "open", "main") {
		t.Fatal("a branch with a commit of its own is not integrated")
	}
}

// The Drop of one commit of a consolidation, and the rollback of its merge: a merge commit
// (reverted against its first parent) and a squash commit; a conflict leaves the revert in
// progress, Abort cancels it.
func TestDropAndRevert(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	ctx, dir := context.Background(), t.TempDir()
	g := Git{Run: execRunner{}, Root: dir}
	run := func(args ...string) string {
		t.Helper()
		out, err := g.Run.Git(ctx, dir, args...)
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return out
	}
	write := func(file, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(file string) string {
		b, _ := os.ReadFile(filepath.Join(dir, file))
		return string(b)
	}
	commit := func(file, text string) {
		t.Helper()
		write(file, text)
		run("add", file)
		run("commit", "-q", "-m", file+": "+text)
	}
	head := func() string { h, _ := g.Head(ctx, dir); return h }
	run("init", "-q", "-b", "main")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	commit("AGENTS.md", "rules\n")

	// Two lessons on the branch; the first is dropped.
	run("switch", "-q", "-c", "c1")
	commit("a.md", "lesson a\n")
	first := head()
	commit("b.md", "lesson b\n")
	if c, err := g.Commits(ctx, dir, "main"); err != nil || len(c) != 2 || c[1].Hash != first || c[1].Subject != "a.md: lesson a" {
		t.Fatalf("commits: %v %+v", err, c)
	}
	if _, err := g.Drop(ctx, dir, "main", first); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.md")); !os.IsNotExist(err) || read("b.md") != "lesson b\n" {
		t.Fatal("the dropped lesson is still there, or the other one went")
	}
	if c, _ := g.Commits(ctx, dir, "main"); len(c) != 3 {
		t.Fatalf("the branch keeps the trace of the drop: %+v", c)
	}
	if _, err := g.Drop(ctx, dir, "main", run("rev-parse", "main")[:40]); err == nil {
		t.Fatal("a commit of the base dropped")
	}

	// A merge commit, rolled back.
	run("switch", "-q", "main")
	run("merge", "--no-ff", "-q", "-m", "Merge c1", "c1")
	merge := head()
	if _, err := g.Revert(ctx, "other", merge); err == nil {
		t.Fatal("a revert on another branch than the one checked out")
	}
	if st, err := g.Revert(ctx, "main", merge); err != nil || st.Busy() {
		t.Fatalf("revert of a merge: %v %+v", err, st)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.md")); !os.IsNotExist(err) {
		t.Fatal("the merge is not reverted")
	}

	// A squash commit, rolled back; then one in conflict with a later change.
	commit("AGENTS.md", "rules\nlesson c\n")
	squash := head()
	if st, err := g.Revert(ctx, "main", squash); err != nil || st.Busy() || read("AGENTS.md") != "rules\n" {
		t.Fatalf("revert of a squash: %v %+v %q", err, st, read("AGENTS.md"))
	}
	commit("AGENTS.md", "rules\nlesson d\n")
	lesson := head()
	commit("AGENTS.md", "rules\nlesson d, changed\n")
	st, err := g.Revert(ctx, "main", lesson)
	if err != nil || !st.Revert || len(st.Conflicts) != 1 {
		t.Fatalf("a conflict: %v %+v", err, st)
	}
	if _, err := g.Revert(ctx, "main", lesson); err == nil {
		t.Fatal("a second revert while one is in progress")
	}
	if err := g.Abort(ctx, dir); err != nil || g.State(ctx, dir).Busy() || read("AGENTS.md") != "rules\nlesson d, changed\n" {
		t.Fatalf("abort: %v %q", err, read("AGENTS.md"))
	}
}
