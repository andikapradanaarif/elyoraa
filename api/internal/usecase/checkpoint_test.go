package usecase

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func saveTestCheckpoint(t *testing.T, p *reviewProgress, payload string) map[string]any {
	t.Helper()
	raw, err := p.save([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("checkpoint response is not machine-readable JSON: %q", raw)
	}
	return decoded
}

func TestCheckpointIdentityUpdateRetractAndReconcile(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}, {Path: "b.go"}}}
	p := newReviewProgress(pr)
	p.start(time.Now().Add(time.Minute))
	first := saveTestCheckpoint(t, p, `{"files_reviewed":["a.go"],"comments":[{"path":"a.go","line":3,"severity":"high","root_cause":"race on shared cache","body":"Concurrent writes can panic","verification":"two goroutines write the same map"}]}`)
	findings := first["findings"].([]any)
	if len(findings) != 1 {
		t.Fatalf("missing issued checkpoint IDs: %+v", first)
	}
	id := findings[0].(map[string]any)["checkpoint_id"].(string)
	if !strings.HasPrefix(id, "cp_") {
		t.Fatalf("unexpected checkpoint id %q", id)
	}
	// Byte-identical redelivery is idempotent and receives the same server ID.
	again := saveTestCheckpoint(t, p, `{"files_reviewed":["a.go"],"comments":[{"path":"a.go","line":3,"severity":"high","root_cause":"race on shared cache","body":"Concurrent writes can panic","verification":"two goroutines write the same map"}]}`)
	againID := again["findings"].([]any)[0].(map[string]any)["checkpoint_id"].(string)
	if againID != id || len(p.snapshot().Comments) != 1 {
		t.Fatalf("duplicate checkpoint write was not idempotent: %q vs %q, %+v", againID, id, p.snapshot())
	}
	// A stable-ID update replaces wording rather than creating a second defect.
	saveTestCheckpoint(t, p, `{"comments":[{"checkpoint_id":"`+id+`","path":"a.go","line":8,"severity":"high","root_cause":"race on shared cache","body":"Concurrent cache writes panic when two requests miss together","symbol":"LoadCache","verification":"two concurrent misses write the same map without synchronization"}]}`)
	if got := p.snapshot().Comments; len(got) != 1 || got[0].Line != 8 || got[0].CheckpointID != "" {
		t.Fatalf("checkpoint update did not replace the server-owned record: %+v", got)
	}

	final := &domain.Output{Comments: []domain.Comment{{CheckpointID: id, Path: "a.go", Line: 8, Severity: "high", Symbol: "LoadCache", RootCause: "race on shared cache", Body: "Concurrent cache writes panic when two requests miss together", Verification: "two concurrent misses write the same map without synchronization"}}}
	rec, reason := applyCheckpointReconciliation(final, p.checkpointLedger(), pr.Files)
	if reason != "" || len(rec.Unresolved) != 0 || final.Comments[0].CheckpointID != id {
		t.Fatalf("stable reference did not reconcile: %q %+v %+v", reason, rec, final.Comments[0])
	}
	p.noteCheckpointDispositions(rec.Dispositions)
	if got := p.checkpointLedger()[0].State; got != checkpointConfirmed {
		t.Fatalf("confirmed disposition not recorded in ledger: %s", got)
	}
	// Even a confirmed lead remains retractable when later concrete evidence
	// disproves it; confirmation is a disposition, not model immunity.
	p.recordWitness("a.go", "func write() { mutex.Lock() }")
	if _, err := p.save([]byte(`{"retract":{"checkpoint_id":"` + id + `","evidence":"func write() { mutex.Lock() }","rationale":"LoadCache now locks the shared map around both the read and write path, so concurrent misses cannot race."}}`)); err != nil {
		t.Fatal(err)
	}
	clean := &domain.Output{Comments: []domain.Comment{}}
	if _, reason := applyCheckpointReconciliation(clean, p.checkpointLedger(), pr.Files); reason != "" {
		t.Fatalf("retracted checkpoint still blocked completion: %q", reason)
	}
}

func TestCheckpointRejectsInvalidReferences(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}}}
	p := newReviewProgress(pr)
	p.start(time.Now().Add(time.Minute))
	saveTestCheckpoint(t, p, `{"comments":[{"path":"a.go","line":3,"severity":"medium","root_cause":"missing close on rows","body":"Rows are never closed and leak connections"}]}`)
	ledger := p.checkpointLedger()
	id := ledger[0].ID

	// Hallucinated IDs are stripped and make the output invalid rather than
	// silently becoming publishable metadata.
	final := &domain.Output{Comments: []domain.Comment{{CheckpointID: "cp_9999", Path: "a.go", Line: 3, Severity: "medium", Body: "Rows are never closed and leak connections"}}}
	rec, reason := applyCheckpointReconciliation(final, ledger, pr.Files)
	if reason == "" || len(rec.Invalid) == 0 || final.Comments[0].CheckpointID != "" {
		t.Fatalf("hallucinated reference accepted: %q %+v %+v", reason, rec, final.Comments[0])
	}

	// A real ID attached to visibly unrelated content is not trusted either.
	unrelated := &domain.Output{Comments: []domain.Comment{{CheckpointID: id, Path: "a.go", Line: 3, Severity: "medium", Body: "The SQL migration drops the wrong tenant index", RootCause: "wrong index name in migration"}}}
	rec, reason = applyCheckpointReconciliation(unrelated, ledger, pr.Files)
	if reason == "" || len(rec.Invalid) == 0 || unrelated.Comments[0].CheckpointID != "" {
		t.Fatalf("implausible reference accepted: %q %+v %+v", reason, rec, unrelated.Comments[0])
	}
}

func TestCheckpointConsolidatesMigrationWordingRegression(t *testing.T) {
	// Regression shaped by borneo#318: a concise final finding and a refined
	// checkpoint described the same shipped-migration invariant with materially
	// different wording. Token Jaccard alone was too low, while containment and
	// identifier overlap make the equivalence deterministic.
	checkpoint := domain.Comment{
		Path: "backend/migration/create_business_paylater_enrollments_table.sql", Line: 2, Severity: "medium",
		RootCause:      "An already-shipped migration (add_paylater_merchant_agreement_flow_and_enrollment and its _down.sql, both present at base) was deleted/renamed in place instead of being kept intact with a forward ALTER migration. Because the migrator tracks applied migrations by name, environments that applied the base migration retain the old migrations row, old agreement_signature_id column, and seeded paylater_merchant agreement_flows row; the renamed migration is appended as a new row after newer migrations and performs no cleanup. Rollback later hits the orphaned old name, whose down file was deleted, and stops with ErrNoDownMigration.",
		Body:           "Renaming/removing the already-merged migration add_paylater_merchant_agreement_flow_and_enrollment (and its _down.sql) breaks migration immutability on databases that applied the base revision. The name-keyed runner treats the renamed file as pending and applies it after newer migrations, never dropping the old agreement_signature_id column or deleting the seeded paylater_merchant agreement_flows row, so applied and fresh databases diverge permanently and Down() later stops at the orphaned old name with ErrNoDownMigration. Restore the shipped migration files unchanged and add a follow-up migration pair that performs DROP COLUMN IF EXISTS agreement_signature_id and DELETE FROM agreement_flows WHERE code = 'paylater_merchant' with a symmetric down script.",
		Verification:   "On a database migrated from base, head Up records both migration names and leaves agreement_signature_id plus the paylater_merchant agreement_flows row; head Down after rolling back newer migrations fails on the orphaned old name.",
		RegressionTest: "Replay base migrations then head migrations; assert old names remain valid, the follow-up migration drops agreement_signature_id and deletes the seed row, and Down rolls back cleanly.",
	}
	finalText := domain.Comment{
		Path: checkpoint.Path, Line: checkpoint.Line, Severity: "medium",
		RootCause: "A shipped migration was deleted/renamed in place instead of keeping its files and adding a forward ALTER migration; name-keyed tracking plus removed old files leaves applied environments with stale schema rows and a broken down chain.",
		Body:      "Renaming the already-merged migration add_paylater_merchant_agreement_flow_and_enrollment (and deleting its _down.sql) breaks migration immutability for databases that applied the base revision. The name-keyed runner treats the renamed file as pending and applies it after newer migrations, never dropping the old agreement_signature_id column or deleting the seeded paylater_merchant agreement_flows row, so applied and fresh databases diverge permanently and Down() later stops at the orphaned old name with ErrNoDownMigration. Keep the shipped files intact and add a follow-up ALTER migration with its own down script.",
	}
	a, b := defectIDFromComment("", 0, checkpoint), defectIDFromComment("", 0, finalText)
	if conf := matchDefects(a, b, nil); conf != matchStrong && conf != matchExact {
		t.Fatalf("migration checkpoint rewrite did not match: %s (jaccard %.3f containment %.3f strong tokens %d)", conf, tokenJaccard(a.Tokens, b.Tokens), tokenContainment(a.Tokens, b.Tokens), strongSharedTokens(a.Tokens, b.Tokens))
	}

	ledger := []checkpointRecord{{ID: "cp_0001", Comment: checkpoint, State: checkpointSaved}}
	final := &domain.Output{Comments: []domain.Comment{finalText}}
	rec, reason := applyCheckpointReconciliation(final, ledger, nil)
	if reason != "" || len(final.Comments) != 1 || final.Comments[0].CheckpointID != "cp_0001" || rec.ImplicitMatches != 1 {
		t.Fatalf("migration checkpoint still produced a conflict: %q rec=%+v final=%+v", reason, rec, final.Comments)
	}
	if final.Comments[0].RegressionTest == "" || len(final.Comments[0].Verification) < len(finalText.Verification) {
		t.Fatalf("strong checkpoint evidence was not preserved: %+v", final.Comments[0])
	}

	// Same file and line alone must never collapse distinct defects.
	distinct := defectIDFromComment("", 0, domain.Comment{Path: checkpoint.Path, Line: checkpoint.Line, RootCause: "missing down migration for an unrelated tenant table", Body: "Rollback leaves tenant_settings behind because the new table has no down step"})
	if conf := matchDefects(a, distinct, nil); conf == matchExact || conf == matchStrong {
		t.Fatalf("distinct same-line defects collapsed: %s", conf)
	}
	// A concise subset elsewhere in the same migration file is not enough:
	// containment matching is anchored to the same line so shared migration
	// identifiers cannot collapse independent defects elsewhere in the file.
	elsewhere := distinct
	elsewhere.Line = checkpoint.Line + 80
	elsewhere.Tokens = extractTokens("add_paylater_merchant_agreement_flow_and_enrollment agreement_signature_id paylater_merchant ErrNoDownMigration", "A distinct constraint in the same migration leaves paylater_merchant rows visible before agreement_signature_id is backfilled")
	if conf := matchDefects(a, elsewhere, nil); conf == matchExact || conf == matchStrong {
		t.Fatalf("same-file subset at another line collapsed: %s", conf)
	}

	// Explicitly opposite propositions sharing the same migration vocabulary
	// must remain ambiguous/unmatched rather than consolidating as duplicates.
	positive := defectIDFromComment("", 0, domain.Comment{Path: checkpoint.Path, Line: checkpoint.Line, RootCause: "the migration runner must preserve shipped migration files because deleting add_paylater_merchant_agreement_flow_and_enrollment breaks the down chain", Body: "Preserve the migration file"})
	negative := defectIDFromComment("", 0, domain.Comment{Path: checkpoint.Path, Line: checkpoint.Line, RootCause: "the migration runner must not preserve shipped migration files because deleting add_paylater_merchant_agreement_flow_and_enrollment breaks the down chain", Body: "Do not preserve the migration file"})
	if conf := matchDefects(positive, negative, nil); conf == matchExact || conf == matchStrong {
		t.Fatalf("opposite semantic propositions collapsed: %s", conf)
	}
}

func TestExplicitCheckpointConsolidationAndDuplicateClaims(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}}}
	mk := func(id, body string) checkpointRecord {
		return checkpointRecord{ID: id, State: checkpointSaved, Comment: domain.Comment{Path: "a.go", Line: 4, Severity: "medium", RootCause: "shared transaction rollback loses outbox row", Body: body}}
	}
	ledger := []checkpointRecord{mk("cp_0001", "first manifestation"), mk("cp_0002", "second manifestation")}
	final := &domain.Output{Comments: []domain.Comment{{CheckpointIDs: []string{"cp_0001", "cp_0002"}, Path: "a.go", Line: 4, Severity: "medium", RootCause: "shared transaction rollback loses outbox row", Body: "Both manifestations share one rollback root cause"}}}
	rec, reason := applyCheckpointReconciliation(final, ledger, pr.Files)
	if reason != "" || rec.ExplicitMatches != 2 || len(final.Comments) != 1 {
		t.Fatalf("explicit consolidation rejected: %q %+v %+v", reason, rec, final.Comments)
	}

	duplicate := &domain.Output{Comments: []domain.Comment{
		{CheckpointID: "cp_0001", Path: "a.go", Line: 4, Severity: "medium", RootCause: "shared transaction rollback loses outbox row", Body: "one"},
		{CheckpointID: "cp_0001", Path: "a.go", Line: 4, Severity: "medium", RootCause: "shared transaction rollback loses outbox row", Body: "two"},
	}}
	rec, reason = applyCheckpointReconciliation(duplicate, ledger, pr.Files)
	if reason == "" || len(rec.Invalid) == 0 {
		t.Fatalf("duplicate checkpoint claim accepted: %+v %+v", rec, duplicate.Comments)
	}
}
