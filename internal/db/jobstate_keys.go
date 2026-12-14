package db

import (
	"context"
	"fmt"
)

// Jobs returns the distinct job keys that have saved state.
func (r *JobStateRepo) Jobs(ctx context.Context) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT DISTINCT job FROM job_state`)
	if err != nil {
		return nil, fmt.Errorf("query job_state jobs: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var job string
		if err := rows.Scan(&job); err != nil {
			return nil, fmt.Errorf("scan job_state job: %w", err)
		}
		out = append(out, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate job_state jobs: %w", err)
	}
	return out, nil
}

// RenameJob moves all of job from's state to job to, in one transaction.
// It never merges: if to already has state, nothing changes and it reports
// false. The destination is checked once, before the move - a per-row
// check inside the UPDATE would stop after the first row moved.
func (r *JobStateRepo) RenameJob(ctx context.Context, from, to string) (moved bool, err error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("rename job_state %s: begin: %w", from, err)
	}
	defer func() {
		if err != nil || !moved {
			_ = tx.Rollback()
		}
	}()
	var taken int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM job_state WHERE job = ?`, to).Scan(&taken); err != nil {
		return false, fmt.Errorf("rename job_state %s: check %s: %w", from, to, err)
	}
	if taken > 0 {
		return false, nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE job_state SET job = ? WHERE job = ?`, to, from)
	if err != nil {
		return false, fmt.Errorf("rename job_state %s: %w", from, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("rename job_state %s: %w", from, err)
	}
	if n == 0 {
		return false, nil
	}
	if err = tx.Commit(); err != nil {
		return false, fmt.Errorf("rename job_state %s: commit: %w", from, err)
	}
	return true, nil
}
