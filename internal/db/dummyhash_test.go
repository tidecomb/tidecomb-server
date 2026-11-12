package db

import (
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// TestDummyHashMatchesPasswordCost: the unknown-user compare only hides
// which usernames exist while its hash costs what a real one does.
func TestDummyHashMatchesPasswordCost(t *testing.T) {
	CheckPasswordForMissingUser("anything")
	got, err := bcrypt.Cost(dummy.hash)
	if err != nil {
		t.Fatal(err)
	}
	real, err := HashPassword("x")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := bcrypt.Cost(real)
	if got != want {
		t.Fatalf("dummy hash cost %d, new password hashes cost %d", got, want)
	}
}
