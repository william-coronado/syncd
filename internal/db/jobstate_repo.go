package db

import (
	"context"
	"database/sql"
	"fmt"
)

// JobFileState is one file's fast-sync signature: size plus modification
// time. Mtime is whole Unix seconds and Nsec the nanoseconds past it
// (0-999999999), valid only when HasNsec is set (WIL-8). A row written
// before syncd recorded them has HasNsec false, and the fast reconciler
// compares it at whole seconds; HasNsec keeps such a row apart from a time
// that is exactly on a second. The sub-second part is stored on its own,
// never as time.UnixNano(), which cannot represent times outside roughly
// 1678-2262.
type JobFileState struct {
	Path    string
	Size    int64
	Mtime   int64
	Nsec    int64
	HasNsec bool
}

type JobStateRepo struct{ db *sql.DB }

func NewJobStateRepo(db *sql.DB) *JobStateRepo { return &JobStateRepo{db: db} }

func (r *JobStateRepo) Load(ctx context.Context, job string) (map[string]JobFileState, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT path, size, mtime, mtime_nsec FROM job_state WHERE job = ?`, job)
	if err != nil {
		return nil, fmt.Errorf("query job_state: %w", err)
	}
	defer rows.Close()
	out := make(map[string]JobFileState)
	for rows.Next() {
		var s JobFileState
		var ns sql.NullInt64
		if err := rows.Scan(&s.Path, &s.Size, &s.Mtime, &ns); err != nil {
			return nil, fmt.Errorf("scan job_state: %w", err)
		}
		s.Nsec, s.HasNsec = ns.Int64, ns.Valid
		out[s.Path] = s
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate job_state rows: %w", err)
	}
	return out, nil
}

func (r *JobStateRepo) Replace(ctx context.Context, job string, states map[string]JobFileState) (err error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin job_state tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if _, err = tx.ExecContext(ctx, `DELETE FROM job_state WHERE job = ?`, job); err != nil {
		return fmt.Errorf("clear job_state: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO job_state(job, path, size, mtime, mtime_nsec) VALUES(?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare job_state insert: %w", err)
	}
	defer stmt.Close()
	for _, s := range states {
		var ns any
		if s.HasNsec {
			ns = s.Nsec
		}
		if _, err = stmt.ExecContext(ctx, job, s.Path, s.Size, s.Mtime, ns); err != nil {
			return fmt.Errorf("insert job_state %s: %w", s.Path, err)
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit job_state tx: %w", err)
	}
	return nil
}
