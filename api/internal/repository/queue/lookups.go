package queue

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"
)

// ThreadRecords restricts the lookup to the discussion being routed.
func ThreadRecords(ctx context.Context, t JobTracker, owner, repo string, number int) []JobRecord {
	var out []JobRecord
	switch s := t.(type) {
	case *PostgresJobTracker:
		rows, err := s.pool.Query(ctx, "SELECT "+recordCols+" FROM job_records WHERE owner=$1 AND repo=$2 AND pr_number=$3 ORDER BY updated_at DESC", owner, repo, number)
		if err != nil {
			return nil
		}
		defer rows.Close()
		for rows.Next() {
			if r, ok := s.scanRecord(rows); ok {
				out = append(out, r)
			}
		}
		return out
	case *BoltJobTracker:
		visitRepo(s, fmt.Sprintf("%s/%s/%d/", owner, repo, number), func(v []byte) {
			var w jobRecordWire
			if json.Unmarshal(v, &w) == nil {
				w.JobRecord.Job = w.Job
				out = append(out, w.JobRecord)
			}
		})
	case *MemoryJobTracker:
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, r := range s.records {
			if r.Owner == owner && r.Repo == repo && r.PRNumber == number {
				out = append(out, *r)
			}
		}
	default:
		return t.List(ctx)
	}
	sortRecords(out)
	return out
}

func CountStartedSince(ctx context.Context, t JobTracker, owner, repo string, since time.Time) (int, error) {
	n := 0
	switch s := t.(type) {
	case *PostgresJobTracker:
		err := s.pool.QueryRow(ctx, "SELECT count(*) FROM job_records WHERE owner=$1 AND repo=$2 AND started_at >= $3", owner, repo, since).Scan(&n)
		return n, err
	case *BoltJobTracker:
		err := visitRepo(s, owner+"/"+repo+"/", func(v []byte) {
			var r struct {
				Started time.Time `json:"started_at"`
			}
			if json.Unmarshal(v, &r) == nil && !r.Started.Before(since) {
				n++
			}
		})
		return n, err
	case *MemoryJobTracker:
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, r := range s.records {
			if r.Owner == owner && r.Repo == repo && r.StartedAt != nil && !r.StartedAt.Before(since) {
				n++
			}
		}
	}
	return n, nil
}

func visitRepo(t *BoltJobTracker, prefix string, fn func([]byte)) error {
	return t.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket([]byte(outcomesBucket)).Cursor()
		for _, p := range [][]byte{[]byte(prefix), []byte("respond/" + prefix)} {
			for k, v := c.Seek(p); bytes.HasPrefix(k, p); k, v = c.Next() {
				fn(v)
			}
		}
		return nil
	})
}
