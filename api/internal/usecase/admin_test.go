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
	th := newLoginThrottle()
	for range maxEmailFailures {
		if th.locked("Alice@x.com", "10.0.0.1") {
			t.Fatal("should not be locked before threshold")
		}
		th.fail("alice@x.com", "10.0.0.1")
	}
	if !th.locked("ALICE@x.com", "192.0.2.1") {
		t.Fatal("mixed-case attempts must share one normalized email bucket")
	}
	if th.locked("b@x.com", "192.0.2.1") {
		t.Fatal("email lockout is per-email")
	}
	th.reset("alice@x.com")
	if th.locked("aLiCe@x.com", "192.0.2.1") {
		t.Fatal("reset clears the normalized email lockout")
	}
}

func TestLoginThrottleIndependentIPBucket(t *testing.T) {
	th := newLoginThrottle()
	for i := range maxIPFailures {
		email := string(rune('a'+i)) + "@x.com"
		th.fail(email, "198.51.100.10")
	}
	if !th.locked("new@x.com", "198.51.100.10") {
		t.Fatal("IP throttle must trigger independently of the target email")
	}
	if th.locked("new@x.com", "203.0.113.10") {
		t.Fatal("IP lockout must not affect other client IPs")
	}
}

func TestLoginThrottleEvictsExpiredAndCapsEntries(t *testing.T) {
	th := newLoginThrottle()
	key := throttleEmailKey("c@x.com")
	th.failures[key] = []time.Time{
		time.Now().Add(-lockoutWindow - time.Minute),
		time.Now().Add(-lockoutWindow - time.Minute),
	}
	if th.locked("c@x.com", "") {
		t.Fatal("stale failures must not count")
	}
	if _, exists := th.failures[key]; exists {
		t.Fatal("expired empty throttle entries must be evicted")
	}

	current := time.Now()
	th.now = func() time.Time { return current }
	th.maxEntries = 3
	for _, email := range []string{"one@x.com", "two@x.com", "three@x.com"} {
		th.fail(email, "")
		current = current.Add(time.Second)
	}
	th.fail("four@x.com", "")
	if len(th.failures) > 3 {
		t.Fatalf("throttle map exceeded cap: %d entries", len(th.failures))
	}
	if _, exists := th.failures[throttleEmailKey("four@x.com")]; !exists {
		t.Fatal("newest failure was not recorded")
	}
}

func TestValidRepoSlug(t *testing.T) {
	valid := []string{"owner", "repo"}
	if !cache.ValidRepoSlug(valid[0], valid[1]) {
		t.Fatal("plain slug must pass")
	}
	for _, bad := range [][2]string{
		{"", "repo"}, {"owner", ""}, {"..", "repo"}, {"owner", ".."},
		{".", "repo"}, {"owner", "."},
		{"owner", "repo/evil"}, {"o wner", "repo"},
		{"owner", "repo.git"}, {"owner", "repo.git.lock"}, {"owner", "repo.tmp-clone"},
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
