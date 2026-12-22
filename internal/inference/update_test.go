package inference

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.test", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func commit(t *testing.T, dir, version string) {
	t.Helper()
	makefile := "all:\n\techo " + version + " > ds4-server\nclean:\n\trm -f ds4-server\n"
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte(makefile), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "Makefile")
	git(t, dir, "commit", "-q", "-m", version)
}

func fixture(t *testing.T) (origin, clone string) {
	t.Helper()
	root := t.TempDir()
	origin, clone = filepath.Join(root, "origin"), filepath.Join(root, "clone")
	git(t, root, "init", "-q", "-b", "main", origin)
	commit(t, origin, "v1")
	git(t, root, "clone", "-q", origin, clone)
	return origin, clone
}

func built(t *testing.T, clone string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(clone, "ds4-server"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

func TestUpdatePullsAndRebuilds(t *testing.T) {
	origin, clone := fixture(t)
	commit(t, origin, "v2")
	result, err := Update(context.Background(), clone, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Branch != "main" || result.Commits != 1 || !result.Rebuilt || built(t, clone) != "v2" {
		t.Fatalf("result %+v built %q", result, built(t, clone))
	}
	again, err := Update(context.Background(), clone, "main")
	if err != nil || again.From != again.To || again.Rebuilt {
		t.Fatalf("second update %+v %v", again, err)
	}
}

func TestUpdateSwitchesBranch(t *testing.T) {
	origin, clone := fixture(t)
	git(t, origin, "checkout", "-q", "-b", "next")
	commit(t, origin, "next")
	git(t, origin, "checkout", "-q", "main")
	result, err := Update(context.Background(), clone, "next")
	if err != nil || result.Branch != "next" || built(t, clone) != "next" {
		t.Fatalf("result %+v err %v", result, err)
	}
	if _, err := Update(context.Background(), clone, "missing"); err == nil || !strings.Contains(err.Error(), "no branch") {
		t.Fatalf("missing branch error: %v", err)
	}
}

func TestUpdateRefusesLocalWork(t *testing.T) {
	origin, clone := fixture(t)
	commit(t, origin, "v2")
	if err := os.WriteFile(filepath.Join(clone, "Makefile"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Update(context.Background(), clone, ""); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("dirty error: %v", err)
	}
	git(t, clone, "checkout", "-q", "--", "Makefile")
	commit(t, clone, "local")
	if _, err := Update(context.Background(), clone, ""); err == nil || !strings.Contains(err.Error(), "not on origin") {
		t.Fatalf("diverged error: %v", err)
	}
}

func TestUpdateRejectsBadBranch(t *testing.T) {
	_, clone := fixture(t)
	if _, err := Update(context.Background(), clone, "--upload-pack=x"); err == nil {
		t.Fatal("expected an invalid branch error")
	}
}
