package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/testsecret"
)

// Whatever PrepareDevice accepts must survive an export and an import unchanged, and must be something the other record
// types' keys cannot be confused with: printable ASCII, at most 64 bytes, no comma, no leading #.
func FuzzPrepareDeviceRoundTrip(f *testing.F) {
	f.Add("HOST-1", "SERIAL-1", "a note")
	f.Add("a/b", "c%d", "#note, with commas")
	f.Add("..", "__x__", "")
	f.Add("USE#1", "PIN", "tab\there")
	f.Add("#x", "y", "z")
	f.Add("KıSS", "1", "")
	f.Fuzz(func(t *testing.T, host, serial, note string) {
		d, err := PrepareDevice(allowlist.Device{Hostname: host, Serial: serial, Note: note})
		if err != nil {
			return
		}
		for _, v := range []string{d.Hostname, d.Serial} {
			if v == "" || len(v) > 64 || strings.ContainsAny(v, ",\r\n\x00") || strings.ToUpper(v) != v {
				t.Fatalf("accepted a hostname or serial that is not in normal form: %q", v)
			}
			for i := 0; i < len(v); i++ {
				if v[i] < 0x20 || v[i] > 0x7e {
					t.Fatalf("accepted a non-printable or non-ASCII byte in %q", v)
				}
			}
		}
		if strings.HasPrefix(d.Hostname, "#") || len(d.Note) > MaxNoteLen || strings.ContainsAny(d.Note, "\r\n\x00") {
			t.Fatalf("accepted %+v", d)
		}
		line := d.Hostname + "," + d.Serial
		if d.Note != "" {
			line += "," + d.Note
		}
		back, blank, err := allowlist.ParseLine(line)
		if blank || err != nil || back != d {
			t.Fatalf("export line %q imports as %+v (blank %v, err %v), want %+v", line, back, blank, err, d)
		}
	})
}

// A device named like another record type's key must not touch that record, in either direction.
func TestSecDeviceNamesDoNotTouchOtherRecords(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)

		// Real records of every other kind.
		id, err := s.AddPhrase(ctx, "sec-"+testsecret.Token(), now, now.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		host := testsecret.Hostname()
		key := []byte("pub-" + testsecret.Token())
		if ok, err := s.Enroll(ctx, id, host, "txn", key, now); err != nil || !ok {
			t.Fatalf("Enroll: %v %v", ok, err)
		}
		serial := strings.ToLower(testsecret.Serial())
		if err := s.RecordIssued(ctx, Issued{Serial: serial, Host: host, Provisioner: "p", NotBefore: now, NotAfter: now.Add(time.Hour), KeySHA256: "k", RecordedAt: now}); err != nil {
			t.Fatal(err)
		}

		// Devices whose names look like the keys those records live under.
		names := []string{"PIN", "PHRASE", "PHRASEIDX", "META", "COUNTER", "ISSUED", "USE#" + host, "DEVICE", "DEVSERIAL", host, serial}
		for i, n := range names {
			if err := s.PutDevice(ctx, allowlist.Device{Hostname: n, Serial: "SEC" + strings.Repeat("X", i) + testsecret.Serial()}); err != nil {
				t.Fatalf("PutDevice(%q): %v", n, err)
			}
		}
		for _, n := range names {
			if ok, err := s.DeleteDevice(ctx, n); err != nil || !ok {
				t.Fatalf("DeleteDevice(%q) = %v, %v", n, ok, err)
			}
		}

		// Everything else is as it was, and the phrase counter still counts.
		if got, ok, _ := s.PinFor(ctx, host); !ok || string(got) != string(key) {
			t.Error("a device operation changed the pin")
		}
		if _, ok, _ := s.GetIssued(ctx, serial); !ok {
			t.Error("a device operation removed the ledger row")
		}
		if uses, _ := s.ListUses(ctx); len(uses) != 1 {
			t.Errorf("uses = %d, want 1", len(uses))
		}
		if ph, _ := s.ActivePhrases(ctx, now); len(ph) != 1 {
			t.Errorf("active phrases = %d, want 1", len(ph))
		}
		id2, err := s.AddPhrase(ctx, "sec2-"+testsecret.Token(), now, now.Add(time.Hour))
		if err != nil || id2 != id+1 {
			t.Errorf("phrase counter: id %d then %d, err %v", id, id2, err)
		}
		if n, _ := s.CountDevices(ctx); n != 0 {
			t.Errorf("devices left: %d", n)
		}
	})
}
