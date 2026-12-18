package sqnsl

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestHasSQLiteDatabaseValidatesHeader(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "fake.db"), []byte("not sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.sqlite"), append([]byte("SQLite format 3\x00"), make([]byte, 32)...), 0o600); err != nil {
		t.Fatal(err)
	}

	found, err := HasSQLiteDatabase(root)
	if err != nil {
		t.Fatalf("detect SQLite: %v", err)
	}
	if !found {
		t.Fatal("expected a valid SQLite database")
	}
}

func TestHasSQLiteDatabaseContinuesPastMissingCandidate(t *testing.T) {
	root := sqliteProject(t)
	if err := os.Symlink(filepath.Join(root, "removed.db"), filepath.Join(root, "0-stale.db")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation requires privileges: %v", err)
		}
		t.Fatal(err)
	}
	found, err := HasSQLiteDatabase(root)
	if err != nil || !found {
		t.Fatalf("missing database candidate hid a valid database: found=%t, error=%v", found, err)
	}
}

func TestHasSQLiteDatabaseStillRejectsEmptyRoots(t *testing.T) {
	if _, err := HasSQLiteDatabase(""); err == nil {
		t.Fatal("empty project root was accepted")
	}
}

func TestSQLiteDiscoveryPreservesOtherIOErrors(t *testing.T) {
	for _, cause := range []error{os.ErrPermission, errors.New("synthetic I/O failure")} {
		scanErr := &os.PathError{Op: "open", Path: "synthetic.db", Err: cause}
		if err := sqliteDiscoveryError(scanErr); !errors.Is(err, cause) {
			t.Fatalf("discovery hid a non-missing-path error: got %v, want %v", err, cause)
		}
	}
}

func TestHasSQLiteDatabaseReportsUnreadableFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are not Windows ACLs")
	}
	root := sqliteProject(t)
	path := filepath.Join(root, "app.db")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err == nil {
		_ = file.Close()
		t.Skip("the current user can bypass file permissions")
	}
	if _, err := HasSQLiteDatabase(root); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("unreadable database error = %v, want permission error", err)
	}
}

func sqliteProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "app.db"), append([]byte("SQLite format 3\x00"), make([]byte, 32)...), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}
