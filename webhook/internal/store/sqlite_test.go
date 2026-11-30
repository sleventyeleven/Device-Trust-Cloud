package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// What is specific to the SQLite file: it persists across a close and reopen, and
// "sqlite:" is accepted as a prefix.
func TestSQLiteReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "persist.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := s.AddPhrase(ctx, phrase, t0, t0.Add(time.Hour))
	if ok, err := s.Enroll(ctx, id, "H", "t", []byte("k"), t0); err != nil || !ok {
		t.Fatal(err)
	}
	if err := s.RecordIssued(ctx, Issued{Serial: "ff", Host: "H", NotBefore: t0, NotAfter: t0.Add(time.Hour), RecordedAt: t0}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open("sqlite:" + path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	if active, _ := s.ActivePhrases(ctx, t0); len(active) != 1 {
		t.Errorf("phrase did not persist: %+v", active)
	}
	if k, ok, _ := s.PinFor(ctx, "H"); !ok || string(k) != "k" {
		t.Error("pin did not persist")
	}
	if got, _ := s.ListIssued(ctx); len(got) != 1 || got[0].Serial != "ff" {
		t.Errorf("ledger did not persist: %+v", got)
	}
}

// A database created before the ledger existed gains the table when opened.
func TestSQLiteUpgradesAnOlderDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE issued`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = OpenSQLite(path)
	if err != nil {
		t.Fatalf("reopen an old database: %v", err)
	}
	defer s.Close()
	if err := s.RecordIssued(context.Background(), Issued{Serial: "aa", RecordedAt: t0, NotBefore: t0, NotAfter: t0}); err != nil {
		t.Errorf("ledger not available after upgrade: %v", err)
	}
}
