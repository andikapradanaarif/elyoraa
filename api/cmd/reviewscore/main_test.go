package main

import (
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
)

func TestScore(t *testing.T) {
	rows := []queue.ReviewAttempt{{Outcome: "changes_requested", Causes: []string{"a", "b", "c", "d"}}, {Outcome: "changes_requested", Causes: []string{"a"}}, {Outcome: "partial", Causes: []string{"c"}}}
	truth := labels{Causes: map[string]string{"a": "original", "b": "introduced", "c": "original", "d": "false_positive"}, MissedOriginal: 2}
	got, err := score(rows, truth)
	if err != nil || *got.FirstRecall != 0.25 || *got.FalseShare != 0.25 || got.Introduced != 1 {
		t.Fatal(got, err)
	}
	delete(truth.Causes, "a")
	if _, err := score(rows, truth); err == nil {
		t.Fatal("unlabeled finding counted")
	}
}
