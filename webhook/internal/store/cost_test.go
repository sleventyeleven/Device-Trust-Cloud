package store

import (
	"context"
	"testing"
	"time"
)

// The enrollment check must cost the datastore the same whatever else it holds.
// It used to read the whole table (DynamoDB) or every use document (Firestore) to
// fill in a use count nothing needed, so it grew with the number of certificates
// issued and hosts enrolled until it ran into step-ca's 10 second webhook timeout.
//
// These tests count what each call asks of the datastore, so they fail on that
// behaviour whatever the machine's speed. They run against DynamoDB Local and the
// Firestore emulator (see backends); a local SQLite file has no requests to count.
func TestActivePhrasesCostDoesNotGrowWithOtherData(t *testing.T) {
	const filler = 300
	for _, b := range meteredBackends() {
		t.Run(b.name, func(t *testing.T) {
			s, m := b.open(t)
			defer s.Close()
			ctx := context.Background()

			id1, err := s.AddPhrase(ctx, phrase, t0, t0.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			id2, _ := s.AddPhrase(ctx, "other-phrase-two-a-b", t0, t0.Add(time.Hour))
			if err := s.RevokePhrase(ctx, id2, t0); err != nil {
				t.Fatal(err)
			}

			var active []Phrase
			active1 := m.measure(func() {
				active, err = s.ActivePhrases(ctx, t0.Add(time.Minute))
			})
			if err != nil || len(active) != 1 || active[0].ID != id1 || active[0].Phrase != phrase {
				t.Fatalf("ActivePhrases = %+v, %v", active, err)
			}
			if n := active1.count("Scan"); n != 0 {
				t.Errorf("ActivePhrases scanned the table (%s)", active1)
			}

			// Now surround the phrases with a lot of ledger rows and use records.
			seedLedger(t, s, filler)
			seedUses(t, s, id1, filler)

			active2 := m.measure(func() {
				active, err = s.ActivePhrases(ctx, t0.Add(time.Minute))
			})
			if err != nil || len(active) != 1 {
				t.Fatalf("ActivePhrases = %+v, %v", active, err)
			}
			if !sameCost(active1, active2) {
				t.Errorf("ActivePhrases cost changed when %d ledger rows and %d uses were added:\n  before: %s\n  after:  %s",
					filler, filler, active1, active2)
			}
			if active2.Items > 3 {
				t.Errorf("ActivePhrases read %d items for 2 phrases (%s)", active2.Items, active2)
			}

			// The control: the admin listing, which does count uses, does see all of it.
			var list []Phrase
			listCost := m.measure(func() { list, err = s.ListPhrases(ctx) })
			if err != nil || len(list) != 2 {
				t.Fatalf("ListPhrases = %+v, %v", list, err)
			}
			if list[0].Uses != filler {
				t.Errorf("ListPhrases counted %d uses, want %d", list[0].Uses, filler)
			}
			if listCost.Items < filler {
				t.Errorf("the meter did not see the %d filler rows the listing read: %s", filler, listCost)
			}
			t.Logf("ActivePhrases: %s; ListPhrases: %s", active2, listCost)
		})
	}
}

func sameCost(a, b usage) bool {
	if a.Items != b.Items || len(a.Ops) != len(b.Ops) {
		return false
	}
	for k, v := range a.Ops {
		if b.Ops[k] != v {
			return false
		}
	}
	return a.Units == b.Units
}

// ActivePhrases leaves the use count at zero on every backend, and ListPhrases
// still fills it in (dtw phrase list shows it).
func TestActivePhrasesLeavesUsesUnset(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		id, _ := s.AddPhrase(ctx, phrase, t0, t0.Add(time.Hour))
		for _, h := range []string{"A", "B"} {
			if ok, err := s.Enroll(ctx, id, h, "t-"+h, []byte("k"), t0); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
		active, err := s.ActivePhrases(ctx, t0)
		if err != nil || len(active) != 1 || active[0].Uses != 0 {
			t.Errorf("ActivePhrases = %+v, %v", active, err)
		}
		list, _ := s.ListPhrases(ctx)
		if len(list) != 1 || list[0].Uses != 2 {
			t.Errorf("ListPhrases = %+v", list)
		}
	})
}
