// Command reviewscore compares one PR's history with offline human labels.
// It never sends labels or findings to the reviewer.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
)

type labels struct {
	Causes         map[string]string `json:"causes"`
	MissedOriginal int               `json:"missed_original"`
}

type result struct {
	FirstFound  int      `json:"original_defects_in_first_verdict"`
	Original    int      `json:"known_original_defects"`
	Introduced  int      `json:"introduced_later"`
	False       int      `json:"false_positives"`
	FirstRecall *float64 `json:"first_verdict_recall"`
	FalseShare  *float64 `json:"false_share_of_reported_causes"`
}

func ratio(n, d int) *float64 {
	if d == 0 {
		return nil
	}
	v := float64(n) / float64(d)
	return &v
}

func score(rows []queue.ReviewAttempt, truth labels) (result, error) {
	var s result
	if len(rows) == 0 || truth.MissedOriginal < 0 {
		return s, errors.New("need one PR history and nonnegative missed_original")
	}
	first := true
	seen := map[string]bool{}
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		if row.Repo != rows[0].Repo || row.Number != rows[0].Number {
			return s, errors.New("filter history to a single PR")
		}
		if row.Outcome != "approved" && row.Outcome != "commented" && row.Outcome != "changes_requested" {
			continue
		}
		for _, key := range row.Causes {
			if seen[key] {
				continue
			}
			seen[key] = true
			switch truth.Causes[key] {
			case "original":
				s.Original++
				if first {
					s.FirstFound++
				}
			case "introduced":
				if first {
					return s, errors.New("a later regression cannot be present in the first verdict")
				}
				s.Introduced++
			case "false_positive":
				s.False++
			default:
				return s, fmt.Errorf("missing or invalid label for %s", key)
			}
		}
		first = false
	}
	if first || len(seen) != len(truth.Causes) {
		return s, errors.New("no verdict or labels do not match the history")
	}
	s.Original += truth.MissedOriginal
	s.FirstRecall = ratio(s.FirstFound, s.Original)
	s.FalseShare = ratio(s.False, len(seen))
	return s, nil
}

func run() error {
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "evaluate", "compare", "report", "replay", "backtest":
			return runSubcommand(os.Args[1], os.Args[2:])
		}
	}
	if len(os.Args) != 2 {
		return errors.New("usage: reviewscore labels.json < attempts.json | reviewscore <evaluate|compare|report|replay|backtest> [flags]")
	}
	var input struct {
		Attempts []queue.ReviewAttempt `json:"attempts"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
		return err
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	truth := labels{MissedOriginal: -1}
	if err := dec.Decode(&truth); err != nil {
		return err
	}
	s, err := score(input.Attempts, truth)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(s)
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
