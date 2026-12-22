package inference

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/porto-containers/porto/internal/process"
)

const builtStamp = "ds4-server-built"

var branchName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/@-]*$`)

// UpdateResult tells what an update changed.
type UpdateResult struct {
	Branch  string `json:"branch"`
	From    string `json:"from"`
	To      string `json:"to"`
	Commits int    `json:"commits"`
	Rebuilt bool   `json:"rebuilt"`
	Offline bool   `json:"offline"`
}

func (r UpdateResult) String() string {
	switch {
	case r.Offline:
		return fmt.Sprintf("Offline: kept %s at %s and rebuilt it.", r.Branch, r.To)
	case r.From == r.To:
		return fmt.Sprintf("Already on the latest %s (%s). Build is current.", r.Branch, r.To)
	default:
		return fmt.Sprintf("Updated %s from %s to %s (%d new commits) and rebuilt.", r.Branch, r.From, r.To, r.Commits)
	}
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := process.NewCommand(ctx, dir, "git", args...)
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return text, fmt.Errorf("git %s: %w: %s", args[0], err, tailLines(text, 5))
	}
	return text, nil
}

func tailLines(text string, count int) string {
	lines := strings.Split(text, "\n")
	return strings.Join(lines[max(0, len(lines)-count):], "\n")
}

// Update fast-forwards a ds4 checkout to origin/branch and rebuilds it. It never
// touches uncommitted or unpushed work, and builds from clean when the commit
// changed because ds4's Makefile does not track every header dependency.
// An empty branch keeps the current one, or main when HEAD is detached.
func Update(ctx context.Context, path, branch string) (UpdateResult, error) {
	var result UpdateResult
	if status, err := gitOutput(ctx, path, "status", "--porcelain", "--untracked-files=no"); err != nil {
		return result, fmt.Errorf("%s is not a usable git checkout: %w", path, err)
	} else if status != "" {
		return result, errors.New("the ds4 checkout has uncommitted changes; commit or stash them first")
	}
	if branch == "" {
		current, _ := gitOutput(ctx, path, "branch", "--show-current")
		if branch = current; branch == "" {
			branch = "main"
		}
	}
	if !branchName.MatchString(branch) || strings.Contains(branch, "..") {
		return result, fmt.Errorf("invalid branch name %q", branch)
	}
	result.Branch = branch
	before, err := gitOutput(ctx, path, "rev-parse", "--short", "HEAD")
	if err != nil {
		return result, err
	}
	result.From = before
	if _, err := gitOutput(ctx, path, "fetch", "--prune", "--quiet", "origin"); err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		result.Offline = true
	} else {
		if _, err := gitOutput(ctx, path, "rev-parse", "--verify", "--quiet", "origin/"+branch+"^{commit}"); err != nil {
			return result, fmt.Errorf("no branch %q on origin", branch)
		}
		if _, err := gitOutput(ctx, path, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
			_, err = gitOutput(ctx, path, "checkout", "--quiet", branch)
		} else {
			_, err = gitOutput(ctx, path, "checkout", "--quiet", "-b", branch, "--track", "origin/"+branch)
		}
		if err != nil {
			return result, fmt.Errorf("switch to %s: %w", branch, err)
		}
		if _, err := gitOutput(ctx, path, "merge", "--ff-only", "--quiet", "origin/"+branch); err != nil {
			return result, fmt.Errorf("local %s has commits that are not on origin/%s; fix it in the checkout", branch, branch)
		}
	}
	if result.To, err = gitOutput(ctx, path, "rev-parse", "--short", "HEAD"); err != nil {
		return result, err
	}
	if result.From != result.To {
		if count, err := gitOutput(ctx, path, "rev-list", "--count", result.From+".."+result.To); err == nil {
			result.Commits, _ = strconv.Atoi(count)
		}
	}
	return result, build(ctx, path, &result)
}

func build(ctx context.Context, path string, result *UpdateResult) error {
	head, err := gitOutput(ctx, path, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	gitDir, err := gitOutput(ctx, path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	stamp := filepath.Join(gitDir, builtStamp)
	if built, err := os.ReadFile(stamp); err != nil || strings.TrimSpace(string(built)) != head {
		if out, err := runMake(ctx, path, "clean"); err != nil {
			return fmt.Errorf("make clean: %w: %s", err, tailLines(out, 8))
		}
		result.Rebuilt = true
	}
	_ = os.Remove(stamp)
	if out, err := runMake(ctx, path, "-j"+strconv.Itoa(runtime.NumCPU())); err != nil {
		return fmt.Errorf("build failed, the previous server keeps running: %w: %s", err, tailLines(out, 12))
	}
	if err := os.WriteFile(stamp, []byte(head+"\n"), 0o644); err != nil {
		return fmt.Errorf("record the built commit: %w", err)
	}
	return nil
}

func runMake(ctx context.Context, path string, args ...string) (string, error) {
	if _, err := exec.LookPath("make"); err != nil {
		return "", errors.New("make is not installed")
	}
	out, err := process.NewCommand(ctx, path, "make", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
