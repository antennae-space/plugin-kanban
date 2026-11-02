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
