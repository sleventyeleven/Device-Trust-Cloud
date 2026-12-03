package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

func TestValidateRetention(t *testing.T) {
	life := 30 * 24 * time.Hour
	for name, tc := range map[string]struct {
		retention, life time.Duration
		ok              bool
	}{
		"exactly lifetime plus margin": {life + RetentionMargin, life, true},
		"ninety days":                  {90 * 24 * time.Hour, life, true},
		"just under":                   {life + RetentionMargin - time.Second, life, false},
		"equal to the lifetime":        {life, life, false},
		"zero":                         {0, life, false},
		"negative":                     {-time.Hour, life, false},
		"no lifetime given":            {90 * 24 * time.Hour, 0, false},
	} {
		err := ValidateRetention(tc.retention, tc.life)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := ValidateRetention(time.Hour, 30*24*time.Hour); err == nil || !strings.Contains(err.Error(), "/validate") {
		t.Errorf("the message should say why: %v", err)
	}
}

// A record is never set to expire before it stops being needed.
func TestExpiryNeverPrecedesNeed(t *testing.T) {
	c := Issued{RecordedAt: t0, NotAfter: t0.Add(100 * 24 * time.Hour)} // a certificate longer-lived than the retention
	if got := ledgerExpiry(30*24*time.Hour, c); !got.Equal(c.NotAfter.Add(RetentionMargin)) {
		t.Errorf("ledger expiry %v ignored the certificate's lifetime", got)
	}
	c.NotAfter = t0.Add(10 * 24 * time.Hour)
	if got := ledgerExpiry(90*24*time.Hour, c); !got.Equal(t0.Add(90 * 24 * time.Hour)) {
		t.Errorf("ledger expiry %v", got)
	}
	if got := useExpiry(24*time.Hour, t0, t0.Add(30*24*time.Hour)); !got.Equal(t0.Add(30*24*time.Hour + RetentionMargin)) {
		t.Errorf("use expiry %v is before its phrase's expiry plus the margin", got)
	}
}

func TestSQLiteRefusesRetention(t *testing.T) {
	if s, err := OpenWith(filepath.Join(t.TempDir(), "r.db"), Options{LedgerRetention: time.Hour}); err == nil {
		s.Close()
		t.Error("SQLite accepted a ledger retention")
	} else if !strings.Contains(err.Error(), "prune") {
		t.Errorf("the error should point at prune: %v", err)
	}
	s, err := OpenWith(filepath.Join(t.TempDir(), "r.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := OpenWith("x.db", Options{LedgerRetention: -1}); err == nil {
		t.Error("negative retention accepted")
	}
}

// Prune removes what nothing needs and nothing else, and a dry run removes nothing.
func TestPrune(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		now := t0.Add(400 * 24 * time.Hour)
		keep := 30 * 24 * time.Hour

		// Phrases: 1 expired long ago, 2 expired recently, 3 revoked long ago, 4 active.
		p1, _ := s.AddPhrase(ctx, "one-a-b-c-d", t0, t0.Add(24*time.Hour))
		p2, _ := s.AddPhrase(ctx, "two-a-b-c-d", t0, now.Add(-24*time.Hour))
		p3, _ := s.AddPhrase(ctx, "three-a-b-c-d", t0, now.Add(100*24*time.Hour))
		if err := s.RevokePhrase(ctx, p3, t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		p4, _ := s.AddPhrase(ctx, "four-a-b-c-d", t0, now.Add(100*24*time.Hour))
		for i, p := range []int64{p1, p2, p3, p4} {
			if ok, err := s.Enroll(ctx, p, "HOST"+string(rune('A'+i)), "t", []byte("k"), t0); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
		// Ledger: one expired long ago, one expired recently, one still valid.
		for serial, notAfter := range map[string]time.Time{"01": t0.Add(24 * time.Hour), "02": now.Add(-24 * time.Hour), "03": now.Add(24 * time.Hour)} {
			if err := s.RecordIssued(ctx, Issued{Serial: serial, Host: "H", NotBefore: t0, NotAfter: notAfter, RecordedAt: t0}); err != nil {
				t.Fatal(err)
			}
		}
		d1, _ := AllDevices(ctx, s)
		mustPut(t, s, dev(""))

		res, err := Prune(ctx, s, now, keep, true)
		if err != nil || res.Ledger != 1 || res.Uses != 2 {
			t.Fatalf("dry run = %+v, %v; want 1 ledger row and 2 uses (phrases 1 and 3)", res, err)
		}
		if l, _ := s.ListIssued(ctx); len(l) != 3 {
			t.Fatalf("a dry run deleted ledger rows: %d left", len(l))
		}
		if res, err = Prune(ctx, s, now, keep, false); err != nil || res.Ledger != 1 || res.Uses != 2 {
			t.Fatalf("Prune = %+v, %v", res, err)
		}
		l, _ := s.ListIssued(ctx)
		if len(l) != 2 {
			t.Errorf("%d ledger rows left, want 2", len(l))
		}
		if _, ok, _ := s.GetIssued(ctx, "01"); ok {
			t.Error("the long-expired certificate's row survived")
		}
		if _, ok, _ := s.GetIssued(ctx, "03"); !ok {
			t.Error("the valid certificate's row was deleted")
		}
		us, _ := s.ListUses(ctx)
		if len(us) != 2 {
			t.Errorf("%d uses left, want 2", len(us))
		}
		for _, u := range us {
			if u.PhraseID == p1 || u.PhraseID == p3 {
				t.Errorf("use of phrase %d should have been pruned", u.PhraseID)
			}
		}
		// Phrases, pins and devices are untouched.
		if ph, _ := s.ListPhrases(ctx); len(ph) != 4 {
			t.Errorf("phrases changed: %d", len(ph))
		}
		if pins, _ := s.ListPins(ctx); len(pins) != 4 {
			t.Errorf("pins changed: %d", len(pins))
		}
		if n, _ := s.CountDevices(ctx); int(n) != len(d1)+1 {
			t.Errorf("devices changed: %d", n)
		}
		if _, err := Prune(ctx, s, now, -time.Hour, false); err == nil {
			t.Error("negative keep accepted")
		}
	})
}

// With a retention set, DynamoDB and Firestore records carry an expiry; without, none.
func TestRetentionWritesAnExpiry(t *testing.T) {
	for _, b := range meteredBackends() {
		t.Run(b.name, func(t *testing.T) {
			ctx := context.Background()
			ret := 90 * 24 * time.Hour
			s, _ := b.open(t)
			defer s.Close()
			expiryOf := func(kind, id string) (time.Time, bool) {
				switch st := s.(type) {
				case *DynamoDB:
					var pk, sk string
					if kind == "issued" {
						pk, sk = "ISSUED", id
					} else {
						pk, sk = "USE#H", padID(1)
					}
					got, err := st.c.GetItem(ctx, &dynamodb.GetItemInput{TableName: &st.table, Key: key(pk, sk)})
					if err != nil {
						t.Fatal(err)
					}
					if _, ok := got.Item[ttlAttr]; !ok {
						return time.Time{}, false
					}
					return fromTS(getN(got.Item, ttlAttr)), true
				case *Firestore:
					doc := st.col(kind).Doc(docID(id))
					if kind == "uses" {
						doc = st.col("uses").Doc(useDoc(1, "H"))
					}
					snap, err := doc.Get(ctx)
					if err != nil {
						t.Fatal(err)
					}
					v, ok := snap.Data()[expireField].(time.Time)
					return v, ok
				}
				return time.Time{}, false
			}
			rec := func(serial string) {
				if err := s.RecordIssued(ctx, Issued{Serial: serial, Host: "H", NotBefore: t0, NotAfter: t0.Add(30 * 24 * time.Hour), RecordedAt: t0}); err != nil {
					t.Fatal(err)
				}
			}

			rec("aa") // no retention yet
			if _, ok := expiryOf("issued", "aa"); ok {
				t.Error("an expiry was written with retention off")
			}

			s.(retainer).setRetention(ret)
			rec("bb")
			if got, ok := expiryOf("issued", "bb"); !ok || !got.Equal(t0.Add(ret)) {
				t.Errorf("ledger expiry = %v, %v; want %v", got, ok, t0.Add(ret))
			}
			// A certificate that outlives the retention is kept past its own expiry.
			if err := s.RecordIssued(ctx, Issued{Serial: "cc", Host: "H", NotBefore: t0, NotAfter: t0.Add(200 * 24 * time.Hour), RecordedAt: t0}); err != nil {
				t.Fatal(err)
			}
			if got, _ := expiryOf("issued", "cc"); !got.Equal(t0.Add(200*24*time.Hour + RetentionMargin)) {
				t.Errorf("long-lived certificate expiry = %v", got)
			}

			// A use outlives its phrase (which here lasts 120 days, longer than the retention).
			id, err := s.AddPhrase(ctx, phrase, t0, t0.Add(120*24*time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := s.Enroll(ctx, id, "H", "t", []byte("k"), t0); err != nil || !ok {
				t.Fatal(ok, err)
			}
			want := t0.Add(120*24*time.Hour + RetentionMargin)
			if got, ok := expiryOf("uses", ""); !ok || !got.Equal(want) {
				t.Errorf("use expiry = %v, %v; want %v", got, ok, want)
			}
		})
	}
}
