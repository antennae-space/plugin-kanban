package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	kb "github.com/antennae-space/plugin-kanban/backend/internal/kanban"
)

// Each worktree can have its own backend process on the same Kanban database.
// Serialize starts across those processes, including Supervisor, Developer and UI calls.
func lockTicketStart(ctx context.Context, project string) (func(), error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, "kanban")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, project+".start.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// A ticket worktree is a direct child of .ide/worktrees. Resolve aliases of the
// project root, and reject links within that root.
func ticketWorktreePath(root, dir string, existing bool) (string, error) {
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	name := filepath.Base(dir)
	if !filepath.IsAbs(dir) || dir != filepath.Join(root, ".ide", "worktrees", name) &&
		dir != filepath.Join(canonical, ".ide", "worktrees", name) || name == "." || name == ".." {
		return "", fmt.Errorf("invalid ticket worktree path: %s", dir)
	}
	worktrees := filepath.Join(canonical, ".ide", "worktrees")
	target := filepath.Join(worktrees, name)
	projectPath := filepath.Join(root, ".ide", "worktrees", name)
	for _, path := range []string{filepath.Dir(worktrees), worktrees, target} {
		fi, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) && !existing {
			return projectPath, nil
		}
		if err != nil {
			return "", err
		}
		if !fi.IsDir() {
			return "", fmt.Errorf("invalid ticket worktree directory: %s", path)
		}
	}
	if !existing {
		return "", fmt.Errorf("ticket worktree path already exists: %s", target)
	}
	gitFile, err := os.Lstat(filepath.Join(target, ".git"))
	if err != nil || !gitFile.Mode().IsRegular() {
		return "", fmt.Errorf("invalid ticket worktree Git file: %s", target)
	}
	return projectPath, nil
}

func existingTicketWorktree(ctx context.Context, k gctx, owner *kb.Ticket) (string, error) {
	if owner.Worktree == "" || owner.Branch == "" {
		return "", fmt.Errorf("ticket #%d has no worktree", owner.ID)
	}
	dir, err := ticketWorktreePath(k.root.Path, owner.Worktree, true)
	if err != nil {
		return "", err
	}
	return dir, k.git.CheckWorktree(ctx, dir, owner.Branch)
}
