package queue

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	bolt "go.etcd.io/bbolt"
)

// ReviewAttempt is an observation, independent of the mutable retry record.
// Never store prompts, finding text or provider errors here.
type ReviewAttempt struct {
	ResolvedModel          string          `json:"resolved_model,omitempty"`
	InputTokens            int64           `json:"input_tokens"`
	OutputTokens           int64           `json:"output_tokens"`
	CachedTokens           int64           `json:"cached_tokens"`
	CacheWriteTokens       int64           `json:"cache_write_tokens"`
	UsageReports           int             `json:"usage_reports"`
	PromptRevision         string          `json:"prompt_revision,omitempty"`
	Model                  string          `json:"model"`
	ReviewID               int64           `json:"review_id,omitempty"`
	ToolCalls              int             `json:"tool_calls"`
	Retractions            int             `json:"retractions"`
	Severities             []string        `json:"severities,omitempty"`
	ChangedLines           int             `json:"changed_lines"`
	RecheckMS              int64           `json:"recheck_ms"`
	Truncated              bool            `json:"truncated"`
	ModelTriesMS           []int64         `json:"model_tries_ms,omitempty"`
	Repo                   string          `json:"repo"`
	Number                 int             `json:"pr"`
	Head                   string          `json:"head"`
	Base                   string          `json:"base"`
	Delivery               string          `json:"delivery"`
	Started                time.Time       `json:"started"`
	QueueMS                int64           `json:"queue_ms"`
	ElapsedMS              int64           `json:"elapsed_ms"`
	DiscoveryModelMS       *int64          `json:"discovery_model_ms,omitempty"`
	ModelMS                int64           `json:"model_ms"`
	Tries                  int             `json:"tries"`
	Outcome                string          `json:"outcome"`
	Effort                 int             `json:"effort"`
	Rate                   int             `json:"rate"`
	BudgetMinutes          int             `json:"budget_minutes"`
	Files                  int             `json:"files"`
	Reviewed               int             `json:"reviewed"`
	Fresh                  int             `json:"fresh"`
	Rechecked              int             `json:"rechecked"`
	Fixed                  int             `json:"fixed"`
	StillPresent           int             `json:"still_present"`
	Unclear                int             `json:"unclear"`
	Causes                 []string        `json:"causes,omitempty"`
	PrepMS                 int64           `json:"prep_ms,omitempty"`
	PublishMS              int64           `json:"publish_ms,omitempty"`
	TimeoutCategory        string          `json:"timeout_category,omitempty"`
	RecheckState           string          `json:"recheck_state,omitempty"`
	BinaryFiles            int             `json:"binary_files,omitempty"`
	HighRiskFiles          int             `json:"high_risk_files,omitempty"`
	EvidenceComplete       bool            `json:"evidence_complete,omitempty"`
	PredictedMinutes       int             `json:"predicted_minutes,omitempty"`
	CalibrationErrorMin    *float64        `json:"calibration_error_min,omitempty"`
	DismissedRediscovered  int             `json:"dismissed_rediscovered,omitempty"`
	LifecycleCounts        map[string]int  `json:"lifecycle_counts,omitempty"`
	WebhookReceivedAt      *time.Time      `json:"webhook_received_at,omitempty"`
	QueuedAt               *time.Time      `json:"queued_at,omitempty"`
	AckedAt                *time.Time      `json:"acked_at,omitempty"`
	PublishedAt            *time.Time      `json:"published_at,omitempty"`
	PublicationReplayed    bool            `json:"publication_replayed,omitempty"`
	RecoveredFindings      int             `json:"recovered_findings,omitempty"`
	PartialCategory        string          `json:"partial_category,omitempty"`
	RecoveryProgress       int             `json:"recovery_progress,omitempty"`
	OriginalFindings       int             `json:"original_findings,omitempty"`
	InlineFindings         int             `json:"inline_findings,omitempty"`
	SummaryFindings        int             `json:"summary_findings,omitempty"`
	UnresolvedFindings     int             `json:"unresolved_findings,omitempty"`
	LocationRecovery       []LocationDiag  `json:"location_recovery,omitempty"`
	RecoveryAttempts       int             `json:"recovery_attempts,omitempty"`
	RecoverySuccesses      int             `json:"recovery_successes,omitempty"`
	RecoveryModelCalls     int             `json:"recovery_model_calls,omitempty"`
	RecoveryInputTokens    int64           `json:"recovery_input_tokens,omitempty"`
	RecoveryOutputTokens   int64           `json:"recovery_output_tokens,omitempty"`
	RecoveryCachedTokens   int64           `json:"recovery_cached_tokens,omitempty"`
	RecoveryUsageReports   int             `json:"recovery_usage_reports,omitempty"`
	RecoveryToolCalls      int             `json:"recovery_tool_calls,omitempty"`
	RecoveryEvents         []RecoveryEvent `json:"recovery_events,omitempty"`
	CheckpointConflicts    int             `json:"checkpoint_conflicts,omitempty"`
	CheckpointConsolidated int             `json:"checkpoint_consolidated,omitempty"`
	CheckpointUnresolved   int             `json:"checkpoint_unresolved,omitempty"`
	CheckpointResolved     int             `json:"checkpoint_resolved,omitempty"`
}

// RecoveryEvent is compact, bounded telemetry for one targeted recovery pass.
// Detail is a machine-generated reason/category, never provider reasoning or
// repository source content.
type RecoveryEvent struct {
	InvocationAttempted bool   `json:"invocation_attempted,omitempty"`
	CandidateReceived   bool   `json:"candidate_received,omitempty"`
	CandidateValidated  bool   `json:"candidate_validated,omitempty"`
	Kind                string `json:"kind"`
	Result              string `json:"result"`
	Detail              string `json:"detail,omitempty"`
	ElapsedMS           int64  `json:"elapsed_ms,omitempty"`
}

// LocationDiag stores minimal location-resolution diagnostics (no source code).
type LocationDiag struct {
	OriginalPath string `json:"original_path"`
	OriginalLine int    `json:"original_line"`
	ResolvedPath string `json:"resolved_path,omitempty"`
	ResolvedLine int    `json:"resolved_line,omitempty"`
	Result       string `json:"result"`
	Method       string `json:"method,omitempty"`
}

// EffectiveModel returns the resolved runtime model identifier when available,
// falling back to the configured model name.
func (a ReviewAttempt) EffectiveModel() string {
	if a.ResolvedModel != "" {
		return a.ResolvedModel
	}
	return a.Model
}

// Journal uses the same persistence boundary as the queue. Claims do not
// expire with the recent job list, since an old delivery may be replayed.
type Journal struct {
	db         *bolt.DB
	pool       *pgxpool.Pool
	mu         sync.Mutex
	operations map[string]string
	history    []ReviewAttempt
}

func (q *Queue) Journal() *Journal { return q.journal }
func NewJournal(b Backend) *Journal {
	j := &Journal{}
	switch v := b.(type) {
	case *BoltDBBackend:
		j.db = v.db
	case *PostgresBackend:
		j.pool = v.pool
	default:
		j.operations = map[string]string{}
	}
	return j
}

var operationsBucket = []byte("issue_operations")
var historyBucket = []byte("review_attempts")

// Reserve returns the original value, plus whether this caller won the insert.
// Empty or pending:* values are pending GitHub writes. Only the winner may send it.
func (j *Journal) Reserve(ctx context.Context, key, value string) (stored string, won bool, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	switch {
	case j.pool != nil:
		tag, e := j.pool.Exec(ctx, "INSERT INTO issue_operations(operation_key,value) VALUES($1,$2) ON CONFLICT DO NOTHING", key, value)
		if e != nil {
			return "", false, e
		}
		if tag.RowsAffected() == 1 {
			return value, true, nil
		}
		err = j.pool.QueryRow(ctx, "SELECT value FROM issue_operations WHERE operation_key=$1", key).Scan(&stored)
	case j.db != nil:
		err = j.db.Update(func(tx *bolt.Tx) error {
			b, e := tx.CreateBucketIfNotExists(operationsBucket)
			if e != nil {
				return e
			}
			if v := b.Get([]byte(key)); v != nil {
				stored = string(v)
				return nil
			}
			won = true
			stored = value
			return b.Put([]byte(key), []byte(value))
		})
	default:
		j.mu.Lock()
		defer j.mu.Unlock()
		if v, ok := j.operations[key]; ok {
			return v, false, nil
		}
		j.operations[key] = value
		return value, true, nil
	}
	return
}

// CompareAndSwapPending atomically transfers a pending reservation. Only the
// caller observing exactly expected may replace it, so concurrent recovery
// workers cannot both send the same GitHub write.
func (j *Journal) CompareAndSwapPending(ctx context.Context, key, expected, next string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	switch {
	case j.pool != nil:
		tag, err := j.pool.Exec(ctx, "UPDATE issue_operations SET value=$3 WHERE operation_key=$1 AND value=$2", key, expected, next)
		return tag.RowsAffected() == 1, err
	case j.db != nil:
		won := false
		err := j.db.Update(func(tx *bolt.Tx) error {
			b := tx.Bucket(operationsBucket)
			if b == nil || string(b.Get([]byte(key))) != expected {
				return nil
			}
			won = true
			return b.Put([]byte(key), []byte(next))
		})
		return won, err
	default:
		j.mu.Lock()
		defer j.mu.Unlock()
		v, ok := j.operations[key]
		if !ok || v != expected {
			return false, nil
		}
		j.operations[key] = next
		return true, nil
	}
}

// Release removes a pending reservation after GitHub definitively rejects
// the write. It accepts legacy empty rows and bounded pending leases, but
// never clears another writer's confirmed URL.
func (j *Journal) Release(ctx context.Context, key string, expected ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	expectedValue := ""
	if len(expected) > 0 {
		expectedValue = expected[0]
	}
	releasable := func(value string) bool {
		if expectedValue != "" {
			return value == "" || value == expectedValue
		}
		return value == "" || strings.HasPrefix(value, "pending:")
	}
	switch {
	case j.pool != nil:
		_, err := j.pool.Exec(ctx, "DELETE FROM issue_operations WHERE operation_key=$1 AND (value='' OR value=$2 OR ($2='' AND value LIKE 'pending:%'))", key, expectedValue)
		return err
	case j.db != nil:
		return j.db.Update(func(tx *bolt.Tx) error {
			b := tx.Bucket(operationsBucket)
			if b == nil {
				return nil
			}
			v := b.Get([]byte(key))
			if v == nil || !releasable(string(v)) {
				return nil
			}
			return b.Delete([]byte(key))
		})
	default:
		j.mu.Lock()
		defer j.mu.Unlock()
		if releasable(j.operations[key]) {
			delete(j.operations, key)
		}
		return nil
	}
}

func (j *Journal) Confirm(ctx context.Context, key, url string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	invalid := errors.New("missing or conflicting issue operation")
	if url == "" {
		return invalid
	}
	switch {
	case j.pool != nil:
		tag, err := j.pool.Exec(ctx, "UPDATE issue_operations SET value=$2 WHERE operation_key=$1 AND (value IN ('',$2) OR value LIKE 'pending:%')", key, url)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return invalid
		}
	case j.db != nil:
		return j.db.Update(func(tx *bolt.Tx) error {
			b := tx.Bucket(operationsBucket)
			if b == nil {
				return invalid
			}
			v := b.Get([]byte(key))
			if v == nil || len(v) > 0 && string(v) != url && !strings.HasPrefix(string(v), "pending:") {
				return invalid
			}
			return b.Put([]byte(key), []byte(url))
		})
	default:
		j.mu.Lock()
		defer j.mu.Unlock()
		if v, ok := j.operations[key]; !ok || v != "" && v != url && !strings.HasPrefix(v, "pending:") {
			return invalid
		}
		j.operations[key] = url
	}
	return nil
}

const maxLocalHistory = 10000

func (j *Journal) Record(ctx context.Context, a ReviewAttempt) error {
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	switch {
	case j.pool != nil:
		_, err = j.pool.Exec(ctx, "INSERT INTO review_attempts(repo,pr_number,payload) VALUES($1,$2,$3)", a.Repo, a.Number, data)
	case j.db != nil:
		return j.db.Update(func(tx *bolt.Tx) error {
			b, e := tx.CreateBucketIfNotExists(historyBucket)
			if e != nil {
				return e
			}
			id, e := b.NextSequence()
			if e != nil {
				return e
			}
			key := func(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }
			if id > maxLocalHistory {
				if e = b.Delete(key(id - maxLocalHistory)); e != nil {
					return e
				}
			}
			return b.Put(key(id), data)
		})
	default:
		j.mu.Lock()
		defer j.mu.Unlock()
		j.history = append(j.history, a)
		if len(j.history) > maxLocalHistory {
			j.history = j.history[1:]
		}
	}
	return err
}

func (j *Journal) Recent(ctx context.Context, repo string, number, limit int) ([]ReviewAttempt, error) {
	return j.recent(ctx, repo, number, limit, nil)
}

func (j *Journal) ForModel(ctx context.Context, repo, model string, limit int) ([]ReviewAttempt, error) {
	return j.recent(ctx, repo, 0, limit, &model)
}
func (j *Journal) recent(ctx context.Context, repo string, number, limit int, model *string) ([]ReviewAttempt, error) {
	limit = min(max(1, limit), 500)
	out := make([]ReviewAttempt, 0, limit)
	add := func(a ReviewAttempt) {
		if (model == nil || a.EffectiveModel() == *model) && (repo == "" || a.Repo == repo) && (number == 0 || a.Number == number) {
			out = append(out, a)
		}
	}
	decode := func(data []byte) error {
		var a ReviewAttempt
		if err := json.Unmarshal(data, &a); err != nil {
			return err
		}
		add(a)
		return nil
	}
	switch {
	case j.pool != nil:
		rows, err := j.pool.Query(ctx, "SELECT payload FROM review_attempts WHERE ($1::text='' OR repo=$1) AND ($2::int=0 OR pr_number=$2) AND ($4::text IS NULL OR coalesce(nullif(payload->>'resolved_model',''),payload->>'model','')=$4) ORDER BY id DESC LIMIT $3", repo, number, limit, model)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var data []byte
			if err := rows.Scan(&data); err != nil {
				return nil, err
			}
			if err := decode(data); err != nil {
				return nil, err
			}
		}
		return out, rows.Err()
	case j.db != nil:
		err := j.db.View(func(tx *bolt.Tx) error {
			b := tx.Bucket(historyBucket)
			if b == nil {
				return nil
			}
			c := b.Cursor()
			for k, v := c.Last(); k != nil && len(out) < limit; k, v = c.Prev() {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := decode(v); err != nil {
					return err
				}
			}
			return nil
		})
		return out, err
	default:
		j.mu.Lock()
		defer j.mu.Unlock()
		for i := len(j.history) - 1; i >= 0 && len(out) < limit; i-- {
			add(j.history[i])
		}
		return out, nil
	}
}
