package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"google.golang.org/api/iterator"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/testsecret"
)

// Generated per test run; see the testsecret package.
var phrase = testsecret.Phrase()

var t0 = time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)

// The same tests run against every backend that is available. SQLite always is.
// The others need a service to talk to, so they are switched on by environment
// variables and skipped otherwise:
//
//	DTW_TEST_FIRESTORE_PROJECT[, DTW_TEST_FIRESTORE_DATABASE]   a real Firestore database
//	DTW_TEST_DYNAMODB_ENDPOINT                                  DynamoDB Local (http://localhost:8000)
//	DTW_TEST_DYNAMODB_REGION                                    real DynamoDB in that region
//
// Each test uses its own collection prefix or table and removes it afterwards.
type backend struct {
	name string
	open func(t *testing.T) Store
}

func randomName() string {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func backends() []backend {
	bs := []backend{{"sqlite", func(t *testing.T) Store {
		s, err := OpenSQLite(filepath.Join(t.TempDir(), "test.db"))
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		return s
	}}}

	if project := os.Getenv("DTW_TEST_FIRESTORE_PROJECT"); project != "" {
		bs = append(bs, backend{"firestore", func(t *testing.T) Store {
			target := fmt.Sprintf("firestore://%s/%s?prefix=t%s", project, firestoreDB(), randomName())
			s, err := Open(target)
			if err != nil {
				t.Fatalf("Open(%s): %v", target, err)
			}
			t.Cleanup(func() { cleanupFirestore(t, s.(*Firestore)) })
			return s
		}})
	}

	endpoint, region := os.Getenv("DTW_TEST_DYNAMODB_ENDPOINT"), os.Getenv("DTW_TEST_DYNAMODB_REGION")
	if endpoint != "" || region != "" {
		bs = append(bs, backend{"dynamodb", func(t *testing.T) Store {
			if region == "" {
				region = "us-east-1"
			}
			target := fmt.Sprintf("dynamodb://dtwtest%s?region=%s&create=1", randomName(), region)
			if endpoint != "" {
				target += "&endpoint=" + endpoint
				t.Setenv("AWS_ACCESS_KEY_ID", "local")
				t.Setenv("AWS_SECRET_ACCESS_KEY", "local")
			}
			s, err := Open(target)
			if err != nil {
				t.Fatalf("Open(%s): %v", target, err)
			}
			t.Cleanup(func() {
				d := s.(*DynamoDB)
				d.c.DeleteTable(context.Background(), &dynamodb.DeleteTableInput{TableName: &d.table})
			})
			return s
		}})
	}
	return bs
}

func firestoreDB() string {
	if db := os.Getenv("DTW_TEST_FIRESTORE_DATABASE"); db != "" {
		return db
	}
	return "(default)"
}

func cleanupFirestore(t *testing.T, s *Firestore) {
	t.Helper()
	ctx := context.Background()
	for _, name := range []string{"meta", "phrases", "phraseidx", "uses", "pins", "issued", "devices", "devserials"} {
		it := s.col(name).Documents(ctx)
		for {
			d, err := it.Next()
			if errors.Is(err, iterator.Done) || err != nil {
				break
			}
			d.Ref.Delete(ctx)
		}
		it.Stop()
	}
	s.Close()
}

// each runs fn once per available backend, each time on a fresh, empty store.
func each(t *testing.T, fn func(t *testing.T, s Store)) {
	t.Helper()
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			s := b.open(t)
			t.Cleanup(func() { s.Close() })
			fn(t, s)
		})
	}
}

func TestPhraseLifecycle(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		id, err := s.AddPhrase(ctx, phrase, t0, t0.Add(24*time.Hour))
		if err != nil {
			t.Fatalf("AddPhrase: %v", err)
		}
		if _, err := s.AddPhrase(ctx, phrase, t0, t0.Add(time.Hour)); !errors.Is(err, ErrExists) {
			t.Errorf("duplicate phrase: got %v, want ErrExists", err)
		}
		if _, err := s.AddPhrase(ctx, "other-phrase", t0, t0); err == nil {
			t.Error("expiry == now accepted")
		}
		if _, err := s.AddPhrase(ctx, "has space", t0, t0.Add(time.Hour)); err == nil {
			t.Error("phrase with a space accepted")
		}

		active, err := s.ActivePhrases(ctx, t0.Add(time.Hour))
		if err != nil || len(active) != 1 || active[0].Phrase != phrase || active[0].ID != id {
			t.Fatalf("ActivePhrases = %+v, %v", active, err)
		}
		if active, _ := s.ActivePhrases(ctx, t0.Add(24*time.Hour)); len(active) != 0 {
			t.Errorf("phrase still active at its expiry: %+v", active)
		}

		if err := s.RevokePhrase(ctx, id, t0.Add(time.Minute)); err != nil {
			t.Fatalf("RevokePhrase: %v", err)
		}
		if err := s.RevokePhrase(ctx, id, t0.Add(2*time.Minute)); err != nil {
			t.Errorf("revoking twice: %v", err)
		}
		if err := s.RevokePhrase(ctx, 9999, t0); !errors.Is(err, ErrNotFound) {
			t.Errorf("revoke unknown: got %v, want ErrNotFound", err)
		}
		if active, _ := s.ActivePhrases(ctx, t0.Add(time.Hour)); len(active) != 0 {
			t.Errorf("revoked phrase still active: %+v", active)
		}
		list, _ := s.ListPhrases(ctx)
		if len(list) != 1 || list[0].Status(t0.Add(time.Hour)) != "revoked" || !list[0].RevokedAt.Equal(t0.Add(time.Minute)) {
			t.Errorf("ListPhrases = %+v", list)
		}
		if !list[0].CreatedAt.Equal(t0) || !list[0].ExpiresAt.Equal(t0.Add(24*time.Hour)) {
			t.Errorf("times did not round-trip: %+v", list[0])
		}
	})
}

func TestPhraseIDsAreDistinctAndOrdered(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		var last int64
		for i := 0; i < 3; i++ {
			id, err := s.AddPhrase(ctx, fmt.Sprintf("word-%d-b-c-d", i), t0, t0.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if id <= last {
				t.Errorf("id %d is not greater than the previous %d", id, last)
			}
			last = id
		}
		list, _ := s.ListPhrases(ctx)
		if len(list) != 3 || !(list[0].ID < list[1].ID && list[1].ID < list[2].ID) {
			t.Errorf("ListPhrases not in ID order: %+v", list)
		}
	})
}

func TestPhraseStatus(t *testing.T) {
	p := Phrase{ExpiresAt: t0.Add(time.Hour)}
	if got := p.Status(t0); got != "active" {
		t.Errorf("got %q", got)
	}
	if got := p.Status(t0.Add(time.Hour)); got != "expired" {
		t.Errorf("got %q", got)
	}
}

func TestEnroll(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		p1, _ := s.AddPhrase(ctx, phrase, t0, t0.Add(time.Hour))
		p2, _ := s.AddPhrase(ctx, "one-two-three-four-five", t0, t0.Add(time.Hour))
		keyA, keyB, keyC := []byte("key-a"), []byte("key-b"), []byte("key-c")

		enroll := func(p int64, host, txn string, key []byte) bool {
			t.Helper()
			ok, err := s.Enroll(ctx, p, host, txn, key, t0)
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}
		pin := func(host string) string {
			t.Helper()
			k, ok, err := s.PinFor(ctx, host)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				return "<none>"
			}
			return string(k)
		}

		if pin("ABC") != "<none>" {
			t.Fatal("pin before enrollment")
		}
		if !enroll(p1, "ABC", "txn-1", keyA) || pin("ABC") != "key-a" {
			t.Fatal("first enrollment refused or not pinned")
		}
		if !enroll(p1, "ABC", "txn-1", keyA) {
			t.Error("retry of the same transaction refused")
		}
		if enroll(p1, "ABC", "txn-2", keyB) {
			t.Error("second transaction with the same phrase allowed")
		}
		if pin("ABC") != "key-a" {
			t.Errorf("refused enrollment changed the pin to %q", pin("ABC"))
		}
		if enroll(p1, "ABC", "", keyB) {
			t.Error("second use with no transaction ID allowed")
		}
		if !enroll(p1, "OTHER", "txn-3", keyC) || pin("OTHER") != "key-c" || pin("ABC") != "key-a" {
			t.Error("a different host was affected")
		}
		// A new phrase lets the host enroll again, replacing its pin (new device / new key).
		if !enroll(p2, "ABC", "txn-4", keyB) || pin("ABC") != "key-b" {
			t.Error("re-enrollment with a new phrase did not replace the pin")
		}
		if !enroll(p2, "NOTXN", "", keyA) || enroll(p2, "NOTXN", "", keyA) {
			t.Error("empty transaction IDs must never count as a retry")
		}
		if _, err := s.Enroll(ctx, p1, "X", "t", nil, t0); err == nil {
			t.Error("enrolling with no key accepted")
		}

		uses, err := s.ListUses(ctx)
		if err != nil || len(uses) != 4 {
			t.Fatalf("ListUses = %+v, %v", uses, err)
		}
		if list, _ := s.ListPhrases(ctx); list[0].Uses != 2 || list[1].Uses != 2 {
			t.Errorf("use counts = %d, %d; want 2, 2", list[0].Uses, list[1].Uses)
		}
		if pins, err := s.ListPins(ctx); err != nil || len(pins) != 3 || pins[0].Host != "ABC" {
			t.Errorf("ListPins = %+v, %v", pins, err)
		}

		if n, err := s.ResetUses(ctx, "ABC"); err != nil || n != 2 {
			t.Errorf("ResetUses = %d, %v; want 2", n, err)
		}
		if !enroll(p1, "ABC", "txn-9", keyA) {
			t.Error("host still locked out after reset")
		}

		if ok, err := s.ClearPin(ctx, "ABC"); err != nil || !ok || pin("ABC") != "<none>" {
			t.Errorf("ClearPin = %v, %v", ok, err)
		}
		if ok, _ := s.ClearPin(ctx, "ABC"); ok {
			t.Error("clearing a missing pin reported success")
		}
	})
}

// The property the whole design leans on: when several requests race to use one
// phrase for one host, exactly one is allowed.
func TestEnrollIsSingleUseUnderConcurrency(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		p, _ := s.AddPhrase(ctx, phrase, t0, t0.Add(time.Hour))

		const racers = 8
		var allowed atomic.Int32
		var wg sync.WaitGroup
		errs := make(chan error, racers)
		for i := 0; i < racers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				ok, err := s.Enroll(ctx, p, "RACE", fmt.Sprintf("txn-%d", i), []byte(fmt.Sprintf("key-%d", i)), t0)
				if err != nil {
					errs <- err
					return
				}
				if ok {
					allowed.Add(1)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		// A backend may report a lost race as an error instead of a refusal; either
		// way it must not have allowed more than one.
		if n := allowed.Load(); n != 1 {
			t.Errorf("%d concurrent enrollments were allowed; want exactly 1 (errors: %v)", n, drain(errs))
		}
		uses, _ := s.ListUses(ctx)
		if len(uses) != 1 {
			t.Errorf("recorded %d uses; want 1", len(uses))
		}
	})
}

func drain(c chan error) []error {
	var out []error
	for e := range c {
		out = append(out, e)
	}
	return out
}

func TestLedger(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		if got, err := s.ListIssued(ctx); err != nil || len(got) != 0 {
			t.Fatalf("new ledger = %+v, %v", got, err)
		}
		a := Issued{Serial: "0a1b", Host: "HOST-A", Provisioner: "enroll", Txn: "txn-a", NotBefore: t0, NotAfter: t0.Add(45 * 24 * time.Hour),
			KeySHA256: "aa", DNSNames: []string{"host-a", "host-a.corp.example"}, RecordedAt: t0.Add(time.Minute)}
		b := Issued{Serial: "0c2d", Host: "HOST-B", Provisioner: "renew", NotBefore: t0, NotAfter: t0.Add(time.Hour),
			KeySHA256: "bb", RecordedAt: t0.Add(time.Hour)}
		if err := s.RecordIssued(ctx, a); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordIssued(ctx, b); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordIssued(ctx, Issued{}); err == nil {
			t.Error("a certificate with no serial was recorded")
		}
		got, err := s.ListIssued(ctx)
		if err != nil || len(got) != 2 {
			t.Fatalf("ListIssued = %+v, %v", got, err)
		}
		if got[0].Serial != "0c2d" || got[1].Serial != "0a1b" {
			t.Errorf("not newest first: %s, %s", got[0].Serial, got[1].Serial)
		}
		g := got[1]
		if g.Host != a.Host || g.Provisioner != a.Provisioner || g.Txn != a.Txn || g.KeySHA256 != a.KeySHA256 ||
			!g.NotBefore.Equal(a.NotBefore) || !g.NotAfter.Equal(a.NotAfter) || !g.RecordedAt.Equal(a.RecordedAt) ||
			len(g.DNSNames) != 2 || g.DNSNames[1] != "host-a.corp.example" {
			t.Errorf("entry did not round-trip: %+v", g)
		}
		// A single entry can be fetched by serial, and a missing one is "not found", not an error.
		one, ok, err := s.GetIssued(ctx, "0a1b")
		if err != nil || !ok || one.Host != a.Host || one.KeySHA256 != a.KeySHA256 || !one.NotAfter.Equal(a.NotAfter) ||
			len(one.DNSNames) != 2 || one.Provisioner != a.Provisioner || one.Txn != a.Txn {
			t.Errorf("GetIssued = %+v, %v, %v", one, ok, err)
		}
		if _, ok, err := s.GetIssued(ctx, "ffff"); err != nil || ok {
			t.Errorf("GetIssued of an unknown serial = %v, %v", ok, err)
		}
		// Recording the same serial again replaces it rather than adding a second entry.
		a.Host = "HOST-A2"
		if err := s.RecordIssued(ctx, a); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.ListIssued(ctx); len(got) != 2 {
			t.Errorf("duplicate serial added an entry: %+v", got)
		}
	})
}

func TestOpenRejectsBadTargets(t *testing.T) {
	for _, bad := range []string{"", "firestore://", "dynamodb://", filepath.Join(t.TempDir(), "a?b.db")} {
		if s, err := Open(bad); err == nil {
			s.Close()
			t.Errorf("Open(%q) succeeded", bad)
		}
	}
}
