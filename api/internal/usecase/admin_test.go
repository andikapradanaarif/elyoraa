package usecase

import (
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
)

func TestPINHashRoundTrip(t *testing.T) {
	stored := storePINHash("482910")
	if !verifyPIN("482910", stored) {
		t.Fatal("correct pin must verify")
	}
	if verifyPIN("482911", stored) {
		t.Fatal("wrong pin must not verify")
	}
	if verifyPIN("482910", "nosalt") {
		t.Fatal("malformed stored hash must not verify")
	}
	// Two setups of the same pin produce different salts.
	if storePINHash("482910") == stored {
		t.Fatal("salt must be random")
	}
}

func TestLoginThrottle(t *testing.T) {
	th := &loginThrottle{failures: map[string][]time.Time{}}
	for range maxFailures {
		if th.locked("a@x.com") {
			t.Fatal("should not be locked before threshold")
		}
		th.fail("a@x.com")
	}
	if !th.locked("a@x.com") {
		t.Fatal("should be locked at threshold")
	}
	if th.locked("b@x.com") {
		t.Fatal("lockout is per-email")
	}
	th.reset("a@x.com")
	if th.locked("a@x.com") {
		t.Fatal("reset clears the lockout")
	}
	// Expired failures age out of the window.
	th.failures["c@x.com"] = []time.Time{time.Now().Add(-lockoutWindow - time.Minute)}
	for range maxFailures {
		th.failures["c@x.com"] = append(th.failures["c@x.com"], time.Now().Add(-lockoutWindow-time.Minute))
	}
	if th.locked("c@x.com") {
		t.Fatal("stale failures must not count")
	}
}

func TestValidRepoSlug(t *testing.T) {
	valid := []string{"owner", "repo"}
	if !cache.ValidRepoSlug(valid[0], valid[1]) {
		t.Fatal("plain slug must pass")
	}
	for _, bad := range [][2]string{
		{"", "repo"}, {"owner", ""}, {"..", "repo"}, {"owner", ".."},
		{"owner", "repo/evil"}, {"o wner", "repo"},
	} {
		if cache.ValidRepoSlug(bad[0], bad[1]) {
			t.Errorf("slug %v must be rejected", bad)
		}
	}
	// Dotted names are fine — github allows them.
	if !cache.ValidRepoSlug("owner", "my.repo") {
		t.Fatal("dotted repo names must pass")
	}
}
