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

// RenameJob moves job from's state to job to, in one statement. It never
// merges: if to already has state, nothing changes and it reports false.
func (r *JobStateRepo) RenameJob(ctx context.Context, from, to string) (bool, error) {
	res, err := r.db.ExecContext(ctx,
		`UPDATE job_state SET job = ? WHERE job = ? AND NOT EXISTS (SELECT 1 FROM job_state WHERE job = ?)`,
		to, from, to)
	if err != nil {
		return false, fmt.Errorf("rename job_state %s: %w", from, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("rename job_state %s: %w", from, err)
	}
	return n > 0, nil
}
