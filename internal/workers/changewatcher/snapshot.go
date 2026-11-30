package changewatcher

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
)

// chase_source_state / chase_file_snapshot 的读写（_get_source_
// state / _touch_source_state / _diff_against_snapshot 的移植）。

type sourceState struct {
	LastOKAt       *time.Time
	LastSnapshotAt *time.Time
}

func (r *Runner) getSourceState(ctx context.Context, key string) (*sourceState, error) {
	var st sourceState
	err := r.pool.QueryRow(ctx, `
		SELECT last_ok_at, last_snapshot_at FROM chase_source_state
		 WHERE source_key = $1`, key).Scan(&st.LastOKAt, &st.LastSnapshotAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &st, nil
}

// touchSourceState 对应 _touch_source_state（get-or-create + 立即提交）。
func (r *Runner) touchSourceState(ctx context.Context, key string, ok bool, errMsg string, snapshotNow bool) error {
	now := time.Now().UTC()
	if ok {
		snap := any(nil)
		if snapshotNow {
			snap = now
		}
		_, err := r.pool.Exec(ctx, `
			INSERT INTO chase_source_state
				(source_key, last_ok_at, last_snapshot_at, consec_failures, last_error)
			VALUES ($1, $2, $3, 0, '')
			ON CONFLICT (source_key) DO UPDATE
			   SET last_ok_at = EXCLUDED.last_ok_at,
			       last_snapshot_at = COALESCE(EXCLUDED.last_snapshot_at, chase_source_state.last_snapshot_at),
			       consec_failures = 0, last_error = ''`,
			key, now, snap)
		return err
	}
	if len(errMsg) > 500 {
		errMsg = string([]rune(errMsg)[:500])
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO chase_source_state
			(source_key, consec_failures, last_error)
		VALUES ($1, 1, $2)
		ON CONFLICT (source_key) DO UPDATE
		   SET consec_failures = chase_source_state.consec_failures + 1,
		       last_error = EXCLUDED.last_error`, key, errMsg)
	return err
}

type fileEntry struct {
	Rel  string
	Size int64
	Mod  float64
}

// diffAgainstSnapshot 对应 _diff_against_snapshot：同 rel 取
// mod 较大者；baseline 且快照为空时只建基线不报新增。
func (r *Runner) diffAgainstSnapshot(ctx context.Context, libraryID int64, skey string, entries []fileEntry, baseline bool) ([]string, error) {
	dedup := map[string]fileEntry{}
	var order []string
	for _, e := range entries {
		if old, ok := dedup[e.Rel]; ok {
			if e.Mod > old.Mod {
				dedup[e.Rel] = e
			}
			continue
		}
		dedup[e.Rel] = e
		order = append(order, e.Rel)
	}
	uniq := make([]fileEntry, 0, len(order))
	for _, rel := range order {
		uniq = append(uniq, dedup[rel])
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	now := time.Now().UTC()

	existing := map[string]fileEntry{}
	rows, err := tx.Query(ctx, `
		SELECT rel_path, size, mod_ts FROM chase_file_snapshot
		 WHERE library_id = $1 AND source_key = $2`, libraryID, skey)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var e fileEntry
		if err := rows.Scan(&e.Rel, &e.Size, &e.Mod); err != nil {
			rows.Close()
			return nil, err
		}
		existing[e.Rel] = e
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	insert := func(e fileEntry) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO chase_file_snapshot
				(library_id, source_key, rel_path, size, mod_ts,
				 first_seen_at, last_seen_at)
			VALUES ($1, $2, $3, $4, $5, $6, $6)`,
			libraryID, skey, e.Rel, e.Size, e.Mod, now)
		return err
	}

	if baseline && len(existing) == 0 && len(uniq) > 0 {
		for _, e := range uniq {
			if err := insert(e); err != nil {
				return nil, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return []string{}, nil
	}

	var changed []string
	for _, e := range uniq {
		old, ok := existing[e.Rel]
		if !ok {
			if err := insert(e); err != nil {
				return nil, err
			}
			changed = append(changed, e.Rel)
			continue
		}
		if e.Size != old.Size || math.Abs(e.Mod-old.Mod) > 1e-6 {
			if _, err := tx.Exec(ctx, `
				UPDATE chase_file_snapshot
				   SET size = $1, mod_ts = $2, last_seen_at = $3
				 WHERE library_id = $4 AND source_key = $5 AND rel_path = $6`,
				e.Size, e.Mod, now, libraryID, skey, e.Rel); err != nil {
				return nil, err
			}
			changed = append(changed, e.Rel)
		} else {
			if _, err := tx.Exec(ctx, `
				UPDATE chase_file_snapshot
				   SET last_seen_at = $1
				 WHERE library_id = $2 AND source_key = $3 AND rel_path = $4`,
				now, libraryID, skey, e.Rel); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return changed, nil
}
