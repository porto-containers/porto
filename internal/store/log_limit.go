package store

import (
	"context"
	"fmt"
	"sync"
)

// logRowOverhead approximates what SQLite stores for a log line besides its
// text: the stream, the timestamp and two index entries.
const logRowOverhead = 100

// logBudget counts what each project wrote since its last trim, so the stored
// size is only measured after a tenth of the limit has been added.
type logBudget struct {
	mu      sync.Mutex
	limit   int64
	written map[int64]int64
}

// add records written bytes and returns the limit when the project is due for a
// trim, or 0.
func (b *logBudget) add(id, bytes int64) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return 0
	}
	b.written[id] += bytes
	if b.written[id] < b.limit/10 {
		return 0
	}
	delete(b.written, id)
	return b.limit
}

// SetLogLimit caps the stored log size of each project, in bytes. Zero removes
// the cap. Existing lines are trimmed by PruneLogsToLimit.
func (s *Store) SetLogLimit(bytes int64) {
	s.logBudget.mu.Lock()
	defer s.logBudget.mu.Unlock()
	s.logBudget.limit = bytes
	s.logBudget.written = map[int64]int64{}
}

// PruneLogsToLimit trims every project to the cap and reports the removed lines.
func (s *Store) PruneLogsToLimit(ctx context.Context) (int64, error) {
	s.logBudget.mu.Lock()
	limit := s.logBudget.limit
	s.logBudget.mu.Unlock()
	if limit <= 0 {
		return 0, nil
	}
	projects, err := s.projectsWithLogs(ctx)
	if err != nil {
		return 0, err
	}
	var removed int64
	for _, id := range projects {
		count, err := s.trimLogs(ctx, id, limit)
		removed += count
		if err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// trimLogs deletes a project's oldest lines, leaving a tenth of the limit free
// for the writes that happen before the next trim.
func (s *Store) trimLogs(ctx context.Context, id, limit int64) (int64, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM logs WHERE project_id=? AND id<=(
		SELECT MAX(id) FROM (
			SELECT id, SUM(LENGTH(CAST(line AS BLOB))+?) OVER (ORDER BY id DESC) AS total FROM logs WHERE project_id=?
		) WHERE total>?)`, id, logRowOverhead, id, limit-limit/10)
	if err != nil {
		return 0, fmt.Errorf("trim logs for project %d: %w", id, err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count trimmed logs for project %d: %w", id, err)
	}
	return count, nil
}
