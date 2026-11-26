package db

import (
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// TestDummyHashMatchesRequestedCost: the unknown-user compare only hides
// which usernames exist while its hash costs what a real one does, at
// whatever cost the password policy hashes at.
func TestDummyHashMatchesRequestedCost(t *testing.T) {
	for _, cost := range []int{10, 11} {
		CheckPasswordForMissingUser("anything", cost)
		dummy.mu.Lock()
		h := dummy.hashes[cost]
		dummy.mu.Unlock()
		got, err := bcrypt.Cost(h)
		if err != nil {
			t.Fatal(err)
		}
		if got != cost {
			t.Fatalf("dummy hash for cost %d has cost %d", cost, got)
		}
	}
	real, err := HashPasswordCost("x", 11)
	if err != nil {
		t.Fatal(err)
	}
	if u := (User{PasswordHash: real}); u.HashCost() != 11 {
		t.Fatalf("HashCost = %d, want 11", u.HashCost())
	}
}
