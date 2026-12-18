package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogLimitKeepsTheNewestLinesPerProject(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "porto.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	add := func(project int64, text string) {
		t.Helper()
		if err := st.AddLog(ctx, project, "stdout", text); err != nil {
			t.Fatal(err)
		}
	}
	size := func(project int64) (total int64) {
		t.Helper()
		if err := st.db.QueryRow(`SELECT COALESCE(SUM(LENGTH(CAST(line AS BLOB))+?),0) FROM logs WHERE project_id=?`, logRowOverhead, project).Scan(&total); err != nil {
			t.Fatal(err)
		}
		return total
	}
	const limit = 20_000
	line := func(index int) string { return fmt.Sprintf("%03d %s", index, strings.Repeat("é", 48)) }
	add(2, "quiet")
	for index := range 200 {
		add(1, line(index))
	}
	if size(1) <= limit {
		t.Fatal("lines were trimmed without a limit")
	}
	st.SetLogLimit(limit)
	if removed, err := st.PruneLogsToLimit(ctx); err != nil || removed == 0 || size(1) > limit {
		t.Fatalf("removed %d, size %d, %v", removed, size(1), err)
	}
	for index := range 500 {
		add(1, line(index))
		if got := size(1); got > limit {
			t.Fatalf("size after line %d = %d, want at most %d", index, got, limit)
		}
	}
	lines, err := st.Logs(ctx, 1, 1)
	if err != nil || len(lines) != 1 || lines[0].Line != line(499) {
		t.Fatalf("newest = %+v, %v", lines, err)
	}
	if size(1) < limit/2 {
		t.Fatalf("size = %d, trimmed too much", size(1))
	}
	if quiet, err := st.Logs(ctx, 2, 10); err != nil || len(quiet) != 1 {
		t.Fatalf("other project = %+v, %v", quiet, err)
	}
}
