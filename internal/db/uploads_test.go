package db

import (
	"context"
	"errors"
	"testing"
	"time"
)

func newSession(id, library string, size int64) UploadSession {
	return UploadSession{ID: id, Library: library, Filename: "IMG.HEIC", Ext: ".HEIC",
		Size: size, Csig: "declared", ExpiresAt: time.Now().Add(time.Hour).Unix()}
}

func TestUploadSessionRoundTrip(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	want := newSession("sess1", "photos", 1000)
	if err := s.CreateUploadSession(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := s.UploadSession(ctx, "sess1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Library != "photos" || got.Size != 1000 || got.Ext != ".HEIC" || got.Csig != "declared" {
		t.Fatalf("round trip lost fields: %+v", got)
	}
	if got.Received != 0 || got.Complete() {
		t.Errorf("a new session must start empty and incomplete: %+v", got)
	}
	if got.CreatedAt == 0 || got.UpdatedAt == 0 {
		t.Error("timestamps not stamped")
	}
}

func TestUploadSessionMissing(t *testing.T) {
	s := openTest(t)
	if _, err := s.UploadSession(context.Background(), "nope"); !errors.Is(err, ErrNoUploadSession) {
		t.Fatalf("got %v, want ErrNoUploadSession", err)
	}
}

// The guard on the previous offset is what makes an append idempotent: a
// chunk the server already applied must not be counted twice.
func TestAdvanceRejectsAStaleOffset(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.CreateUploadSession(ctx, newSession("s", "photos", 300)); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceUploadSession(ctx, "s", 0, 100, 0); err != nil {
		t.Fatal(err)
	}
	// The same chunk again: the caller thinks it is appending at 0, but the
	// server has already moved past it.
	if err := s.AdvanceUploadSession(ctx, "s", 0, 100, 0); !errors.Is(err, ErrNoUploadSession) {
		t.Fatalf("replayed chunk: got %v, want a refusal", err)
	}
	got, _ := s.UploadSession(ctx, "s")
	if got.Received != 100 {
		t.Fatalf("received = %d, want 100 — the replay was counted twice", got.Received)
	}
}

func TestCompleteWhenEveryDeclaredByteArrived(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.CreateUploadSession(ctx, newSession("s", "photos", 300)); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceUploadSession(ctx, "s", 0, 300, 0); err != nil {
		t.Fatal(err)
	}
	got, _ := s.UploadSession(ctx, "s")
	if !got.Complete() {
		t.Fatalf("not complete at %d/%d", got.Received, got.Size)
	}
}

// Expiry, not file age: a paused upload's staged file is stale by design.
func TestExpiredUploadSessions(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	past := newSession("old", "photos", 10)
	past.ExpiresAt = 1000
	future := newSession("fresh", "photos", 10)
	future.ExpiresAt = 1 << 40
	never := newSession("never", "photos", 10)
	never.ExpiresAt = 0
	for _, u := range []UploadSession{past, future, never} {
		if err := s.CreateUploadSession(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ExpiredUploadSessions(ctx, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "old" {
		t.Fatalf("got %+v, want just the expired one", got)
	}
}

func TestUploadSessionsForLibraryAndDelete(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	for _, u := range []UploadSession{
		newSession("a", "photos", 1), newSession("b", "photos", 1), newSession("c", "clips", 1),
	} {
		if err := s.CreateUploadSession(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.UploadSessionsForLibrary(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d sessions, want 2", len(got))
	}
	if err := s.DeleteUploadSession(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.UploadSessionsForLibrary(ctx, "photos")
	if len(got) != 1 {
		t.Fatalf("got %d after delete, want 1", len(got))
	}
}

// A session outliving its library would be inherited by a later library
// created with the same id — as a resumable upload of someone else's file.
func TestDeleteLibraryPurgesUploadSessions(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.CreateUploadSession(ctx, newSession("s", "photos", 1)); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteLibrary(ctx, "photos"); err != nil {
		t.Fatal(err)
	}
	got, err := s.UploadSessionsForLibrary(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("got %d sessions after deleting the library, want 0", len(got))
	}
}
