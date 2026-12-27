package queue

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/jackc/pgx/v5"
	bolt "go.etcd.io/bbolt"
)

// A single active slot per PR prevents a force-push back to a previously
// proposed head from reviving a superseded proposal. The ID fences retries.
type Proposal struct {
	ID, Head, Base, Status, AcceptedBy string
	// IssuesComplete records that the accepted batch reached a confirmed
	// terminal state for every issue. JSON-only: old rows simply decode false
	// and are retried idempotently through the issue-operation journal.
	IssuesComplete bool                   `json:"issues_complete,omitempty"`
	Markdown       string                 `json:"proposal_markdown"`
	Issues         []domain.ProposedIssue `json:"issues"`
}

var proposalBucket = []byte("split_proposals")
var ErrProposalChanged = errors.New("split proposal is no longer current")

func (j *Journal) Proposal(ctx context.Context, key string) (Proposal, error) {
	var data []byte
	var err error
	key = strings.ToLower(key)
	switch {
	case j.pool != nil:
		err = j.pool.QueryRow(ctx, "SELECT payload FROM split_proposals WHERE pr_key=$1", key).Scan(&data)
		if errors.Is(err, pgx.ErrNoRows) {
			return Proposal{}, nil
		}
	case j.db != nil:
		err = j.db.View(func(tx *bolt.Tx) error {
			if b := tx.Bucket(proposalBucket); b != nil {
				data = append(data, b.Get([]byte(key))...)
			}
			return nil
		})
	default:
		j.mu.Lock()
		data = []byte(j.operations["proposal:"+key])
		j.mu.Unlock()
	}
	var p Proposal
	if err == nil && len(data) > 0 {
		err = json.Unmarshal(data, &p)
	}
	return p, err
}

// ReplaceProposal atomically supersedes the previous version. A competing
// acceptance or publication invalidates the caller's prior snapshot.
func (j *Journal) ReplaceProposal(ctx context.Context, key string, old, next Proposal) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key = strings.ToLower(key)
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if j.pool != nil {
		sql := "INSERT INTO split_proposals(pr_key,payload) VALUES($1,$2) ON CONFLICT DO NOTHING"
		args := []any{key, data}
		if old.ID != "" {
			sql = "UPDATE split_proposals SET payload=$2 WHERE pr_key=$1 AND payload->>'ID'=$3 AND payload->>'Status'=$4"
			args = append(args, old.ID, old.Status)
		}
		tag, err := j.pool.Exec(ctx, sql, args...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrProposalChanged
		}
		return nil
	}
	matches := func(data []byte) bool {
		if len(data) == 0 {
			return old.ID == ""
		}
		var cur Proposal
		return json.Unmarshal(data, &cur) == nil && cur.ID == old.ID && cur.Status == old.Status
	}
	if j.db != nil {
		return j.db.Update(func(tx *bolt.Tx) error {
			b, e := tx.CreateBucketIfNotExists(proposalBucket)
			if e != nil {
				return e
			}
			if !matches(b.Get([]byte(key))) {
				return ErrProposalChanged
			}
			return b.Put([]byte(key), data)
		})
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if !matches([]byte(j.operations["proposal:"+key])) {
		return ErrProposalChanged
	}
	j.operations["proposal:"+key] = string(data)
	return nil
}
