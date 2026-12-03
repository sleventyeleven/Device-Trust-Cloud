package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/challenge"
)

// Firestore is a Store held in Google Cloud Firestore (native mode).
//
// Target: firestore://PROJECT[/DATABASE][?prefix=dtw]. The database defaults to
// "(default)" and the collections are named <prefix>_phrases, <prefix>_uses and
// so on. Credentials are the usual Google application default credentials.
//
// Everything that has to be atomic runs in a Firestore transaction. The rest is
// read whole and filtered here: the data is a few dozen documents, and that
// avoids needing composite indexes.
type Firestore struct {
	c      *firestore.Client
	prefix string

	// retention, if positive, puts an "expire_at" timestamp on ledger and use
	// documents, which Firestore deletes after when a TTL policy covers that field
	// (see retention.go).
	retention time.Duration
}

func (s *Firestore) setRetention(d time.Duration) { s.retention = d }

var (
	_ Store    = (*Firestore)(nil)
	_ retainer = (*Firestore)(nil)
	_ pruner   = (*Firestore)(nil)
)

// expireField is the field a Firestore TTL policy is told to watch.
const expireField = "expire_at"

func openFirestore(target string) (Store, error) { return openFirestoreOpts(target) }

// openFirestoreOpts is openFirestore with extra client options, which the tests use
// to count the requests the store makes.
func openFirestoreOpts(target string, opts ...option.ClientOption) (Store, error) {
	u, err := url.Parse(target)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("firestore target must look like firestore://PROJECT[/DATABASE]: %q", target)
	}
	db := strings.Trim(u.Path, "/")
	if db == "" {
		db = firestore.DefaultDatabaseID
	}
	prefix := u.Query().Get("prefix")
	if prefix == "" {
		prefix = "dtw"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := firestore.NewClientWithDatabase(ctx, u.Host, db, opts...)
	if err != nil {
		return nil, fmt.Errorf("open firestore: %w", err)
	}
	return &Firestore{c: c, prefix: prefix}, nil
}

func (s *Firestore) col(name string) *firestore.CollectionRef {
	return s.c.Collection(s.prefix + "_" + name)
}

// Close releases the client.
func (s *Firestore) Close() error { return s.c.Close() }

func notFound(err error) bool { return status.Code(err) == codes.NotFound }

// Document IDs may not contain "/".
func docID(host string) string { return url.PathEscape(host) }

func phraseHash(phrase string) string {
	sum := sha256.Sum256([]byte(phrase))
	return hex.EncodeToString(sum[:])
}

func useDoc(phraseID int64, host string) string {
	return strconv.FormatInt(phraseID, 10) + "_" + docID(host)
}

func asInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}

// AddPhrase stores a new phrase that expires at expires.
func (s *Firestore) AddPhrase(ctx context.Context, phrase string, now, expires time.Time) (int64, error) {
	if err := challenge.ValidatePhrase(phrase); err != nil {
		return 0, err
	}
	if !expires.After(now) {
		return 0, errors.New("expiry must be in the future")
	}
	var id int64
	err := s.c.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		idx := s.col("phraseidx").Doc(phraseHash(phrase))
		if _, err := tx.Get(idx); err == nil {
			return fmt.Errorf("phrase %w", ErrExists)
		} else if !notFound(err) {
			return err
		}
		ctr := s.col("meta").Doc("counter")
		next := int64(1)
		snap, err := tx.Get(ctr)
		switch {
		case err == nil:
			v, derr := snap.DataAt("next")
			if derr != nil {
				return derr
			}
			next = asInt64(v)
		case !notFound(err):
			return err
		}
		id = next
		if err := tx.Set(ctr, map[string]any{"next": next + 1}); err != nil {
			return err
		}
		if err := tx.Create(s.col("phrases").Doc(strconv.FormatInt(id, 10)), map[string]any{
			"phrase": phrase, "created": ts(now), "expires": ts(expires), "revoked": int64(0),
		}); err != nil {
			return err
		}
		return tx.Create(idx, map[string]any{"id": id})
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// loadPhrases reads the phrase documents. Only withUses also reads every use
// document to count how many hosts used each phrase, so only the admin listing
// asks for it.
func (s *Firestore) loadPhrases(ctx context.Context, withUses bool) ([]Phrase, error) {
	uses := map[int64]int{}
	if withUses {
		it := s.col("uses").Documents(ctx)
		defer it.Stop()
		for {
			d, err := it.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				return nil, err
			}
			uses[asInt64(d.Data()["phrase_id"])]++
		}
	}

	var out []Phrase
	pit := s.col("phrases").Documents(ctx)
	defer pit.Stop()
	for {
		d, err := pit.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		id, perr := strconv.ParseInt(d.Ref.ID, 10, 64)
		if perr != nil {
			continue
		}
		m := d.Data()
		p := Phrase{ID: id, CreatedAt: fromTS(asInt64(m["created"])), ExpiresAt: fromTS(asInt64(m["expires"])), Uses: uses[id]}
		p.Phrase, _ = m["phrase"].(string)
		if r := asInt64(m["revoked"]); r != 0 {
			t := fromTS(r)
			p.RevokedAt = &t
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// ListPhrases returns every phrase, oldest first, with its use count.
func (s *Firestore) ListPhrases(ctx context.Context) ([]Phrase, error) {
	return s.loadPhrases(ctx, true)
}

// ActivePhrases returns the phrases that are neither revoked nor expired at now.
// It reads only the phrase documents and leaves Uses at zero.
func (s *Firestore) ActivePhrases(ctx context.Context, now time.Time) ([]Phrase, error) {
	all, err := s.loadPhrases(ctx, false)
	if err != nil {
		return nil, err
	}
	var out []Phrase
	for _, p := range all {
		if p.Status(now) == "active" {
			out = append(out, p)
		}
	}
	return out, nil
}

// RevokePhrase invalidates a phrase immediately. Revoking twice is not an error.
func (s *Firestore) RevokePhrase(ctx context.Context, id int64, now time.Time) error {
	return s.c.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		ref := s.col("phrases").Doc(strconv.FormatInt(id, 10))
		snap, err := tx.Get(ref)
		if notFound(err) {
			return phraseNotFound(id)
		}
		if err != nil {
			return err
		}
		if asInt64(snap.Data()["revoked"]) != 0 {
			return nil
		}
		return tx.Update(ref, []firestore.Update{{Path: "revoked", Value: ts(now)}})
	})
}

// Enroll consumes a phrase for a host and pins the host's public key.
func (s *Firestore) Enroll(ctx context.Context, phraseID int64, host, txn string, pubkey []byte, now time.Time) (bool, error) {
	if len(pubkey) == 0 {
		return false, errors.New("no public key to pin")
	}
	var ok bool
	err := s.c.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		ok = false // a retried transaction starts over
		use := s.col("uses").Doc(useDoc(phraseID, host))
		// With retention on, a use must outlive its phrase, or the phrase could be
		// used again; read the phrase first (a transaction reads before it writes).
		var useExp time.Time
		if s.retention > 0 {
			expires := now
			if ph, err := tx.Get(s.col("phrases").Doc(strconv.FormatInt(phraseID, 10))); err == nil {
				expires = fromTS(asInt64(ph.Data()["expires"]))
			} else if !notFound(err) {
				return err
			}
			useExp = useExpiry(s.retention, now, expires).UTC()
		}
		snap, err := tx.Get(use)
		switch {
		case err == nil:
			prev, _ := snap.Data()["txn"].(string)
			if txn == "" || prev != txn {
				return nil // already used, and not by this same request
			}
		case notFound(err):
			doc := map[string]any{"phrase_id": phraseID, "device": host, "txn": txn, "used_at": ts(now)}
			if s.retention > 0 {
				doc[expireField] = useExp
			}
			if err := tx.Create(use, doc); err != nil {
				return err
			}
		default:
			return err
		}
		if err := tx.Set(s.col("pins").Doc(docID(host)), map[string]any{
			"host": host, "pubkey": pubkey, "phrase_id": phraseID, "set_at": ts(now),
		}); err != nil {
			return err
		}
		ok = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return ok, nil
}

// PinFor returns the public key the host enrolled with.
func (s *Firestore) PinFor(ctx context.Context, host string) ([]byte, bool, error) {
	snap, err := s.col("pins").Doc(docID(host)).Get(ctx)
	if notFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	key, _ := snap.Data()["pubkey"].([]byte)
	return key, len(key) > 0, nil
}

// ListPins returns every pin, ordered by host.
func (s *Firestore) ListPins(ctx context.Context) ([]Pin, error) {
	var out []Pin
	it := s.col("pins").Documents(ctx)
	defer it.Stop()
	for {
		d, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		m := d.Data()
		p := Pin{PhraseID: asInt64(m["phrase_id"]), SetAt: fromTS(asInt64(m["set_at"]))}
		p.Host, _ = m["host"].(string)
		p.Key, _ = m["pubkey"].([]byte)
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out, nil
}

// ClearPin forgets a host's pinned key. It reports whether there was a pin.
func (s *Firestore) ClearPin(ctx context.Context, host string) (bool, error) {
	var had bool
	err := s.c.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		had = false
		ref := s.col("pins").Doc(docID(host))
		if _, err := tx.Get(ref); notFound(err) {
			return nil
		} else if err != nil {
			return err
		}
		had = true
		return tx.Delete(ref)
	})
	return had && err == nil, err
}

// ListUses returns every recorded use, oldest first.
func (s *Firestore) ListUses(ctx context.Context) ([]Use, error) {
	var out []Use
	it := s.col("uses").Documents(ctx)
	defer it.Stop()
	for {
		d, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		m := d.Data()
		u := Use{PhraseID: asInt64(m["phrase_id"]), UsedAt: fromTS(asInt64(m["used_at"]))}
		u.Device, _ = m["device"].(string)
		u.Txn, _ = m["txn"].(string)
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.UsedAt.Equal(b.UsedAt) {
			return a.UsedAt.Before(b.UsedAt)
		}
		if a.PhraseID != b.PhraseID {
			return a.PhraseID < b.PhraseID
		}
		return a.Device < b.Device
	})
	return out, nil
}

// ResetUses forgets a host's uses.
func (s *Firestore) ResetUses(ctx context.Context, host string) (int64, error) {
	it := s.col("uses").Where("device", "==", host).Documents(ctx)
	defer it.Stop()
	var refs []*firestore.DocumentRef
	for {
		d, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return 0, err
		}
		refs = append(refs, d.Ref)
	}
	for _, r := range refs {
		if _, err := r.Delete(ctx); err != nil {
			return 0, err
		}
	}
	return int64(len(refs)), nil
}

// RecordIssued adds a certificate to the ledger.
func (s *Firestore) RecordIssued(ctx context.Context, c Issued) error {
	if c.Serial == "" {
		return errors.New("certificate has no serial number")
	}
	doc := map[string]any{
		"serial": c.Serial, "host": c.Host, "provisioner": c.Provisioner, "txn": c.Txn,
		"not_before": ts(c.NotBefore), "not_after": ts(c.NotAfter), "key_sha256": c.KeySHA256,
		"dns_names": strings.Join(c.DNSNames, ","), "recorded_at": ts(c.RecordedAt),
	}
	if s.retention > 0 {
		doc[expireField] = ledgerExpiry(s.retention, c).UTC()
	}
	_, err := s.col("issued").Doc(docID(c.Serial)).Set(ctx, doc)
	return err
}

// ListIssued returns the ledger, newest first.
func (s *Firestore) ListIssued(ctx context.Context) ([]Issued, error) {
	var out []Issued
	it := s.col("issued").Documents(ctx)
	defer it.Stop()
	for {
		d, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		out = append(out, issuedFromDoc(d.Data()))
	}
	sortIssued(out)
	return out, nil
}

// GetIssued returns the ledger entry for a serial.
func (s *Firestore) GetIssued(ctx context.Context, serial string) (Issued, bool, error) {
	snap, err := s.col("issued").Doc(docID(serial)).Get(ctx)
	if notFound(err) {
		return Issued{}, false, nil
	}
	if err != nil {
		return Issued{}, false, err
	}
	return issuedFromDoc(snap.Data()), true, nil
}

func issuedFromDoc(m map[string]any) Issued {
	c := Issued{
		NotBefore: fromTS(asInt64(m["not_before"])), NotAfter: fromTS(asInt64(m["not_after"])),
		RecordedAt: fromTS(asInt64(m["recorded_at"])),
	}
	c.Serial, _ = m["serial"].(string)
	c.Host, _ = m["host"].(string)
	c.Provisioner, _ = m["provisioner"].(string)
	c.Txn, _ = m["txn"].(string)
	c.KeySHA256, _ = m["key_sha256"].(string)
	if names, _ := m["dns_names"].(string); names != "" {
		c.DNSNames = strings.Split(names, ",")
	}
	return c
}

func sortIssued(out []Issued) {
	sort.Slice(out, func(i, j int) bool {
		if !out[i].RecordedAt.Equal(out[j].RecordedAt) {
			return out[i].RecordedAt.After(out[j].RecordedAt)
		}
		return out[i].Serial < out[j].Serial
	})
}

// deleteIssued removes one ledger row (used by Prune).
func (s *Firestore) deleteIssued(ctx context.Context, serial string) error {
	_, err := s.col("issued").Doc(docID(serial)).Delete(ctx)
	return err
}

// deleteUse removes one use record (used by Prune).
func (s *Firestore) deleteUse(ctx context.Context, phraseID int64, host string) error {
	_, err := s.col("uses").Doc(useDoc(phraseID, host)).Delete(ctx)
	return err
}
