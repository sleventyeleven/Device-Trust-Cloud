package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/devicelist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/store"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/testsecret"
)

// These tests run the handler with the device list in the datastore (what
// serve -devices-from-store does) instead of an allowlist file. Everything the
// file-backed tests check about enrollment, renewal and /validate must hold here.

// flakyDevices wraps a store to count device reads and, on demand, make them fail.
type flakyDevices struct {
	store.Store
	reads atomic.Int64
	fail  atomic.Bool
}

var errDatastore = errors.New("datastore unavailable")

func (f *flakyDevices) GetDevice(ctx context.Context, host string) (allowlist.Device, bool, error) {
	f.reads.Add(1)
	if f.fail.Load() {
		return allowlist.Device{}, false, errDatastore
	}
	return f.Store.GetDevice(ctx, host)
}

// storeEnv is newEnv with the fixture's two devices in the datastore and the
// allowlist read from there. cache is the device cache time (0 for none).
func storeEnv(t *testing.T, cache time.Duration, mod func(*Config)) (*env, *flakyDevices) {
	t.Helper()
	f := &flakyDevices{}
	e := newEnv(t, func(c *Config) {
		f.Store = c.State.(store.Store)
		for _, d := range []allowlist.Device{
			{Hostname: fixtureHost, Serial: fixtureSerial, Note: "fixture"},
			{Hostname: otherHost, Serial: otherSerial},
		} {
			if err := f.Store.PutDevice(context.Background(), d); err != nil {
				t.Fatal(err)
			}
		}
		l, err := devicelist.New(f, devicelist.Options{CacheTTL: cache, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		c.Allowlist = l
		c.State = f
		if mod != nil {
			mod(c)
		}
	})
	return e, f
}

func TestStoreListEnrollsAndRenews(t *testing.T) {
	e, _ := storeEnv(t, 0, nil)
	e.setChallenge(t, phrase, strings.ToLower(fixtureSerial))
	e.setCN(strings.ToLower(fixtureHost))
	wantAllow(t, e.do(t), true)

	e.asRenew()
	wantAllow(t, e.do(t), true)

	// A host that is not in the datastore is refused, however it asks.
	e.asEnroll()
	e.setHost(strangerHost)
	e.setChallenge(t, phrase, fixtureSerial)
	wantAllow(t, e.do(t), false)
	e.asRenew()
	wantAllow(t, e.do(t), false)
}

func TestStoreListChallengeFollowsTheStoredSerial(t *testing.T) {
	e, f := storeEnv(t, 0, nil)
	newSerial := testsecret.Serial()
	if err := f.PutDevice(context.Background(), allowlist.Device{Hostname: fixtureHost, Serial: newSerial}); err != nil {
		t.Fatal(err)
	}
	e.setChallenge(t, phrase, fixtureSerial) // the old serial no longer works
	wantAllow(t, e.do(t), false)
	e.setChallenge(t, phrase, newSerial)
	wantAllow(t, e.do(t), true)
}

// The point of keeping the list in the datastore: removing a device takes effect on
// the next request, with no redeploy, for enrollment, renewal and /validate.
func TestRemovedDeviceIsRefusedAtOnce(t *testing.T) {
	e, f := storeEnv(t, 0, func(c *Config) { c.ValidateToken = validateToken })
	e.setChallenge(t, phrase, fixtureSerial)
	wantAllow(t, e.do(t), true)
	pub := issueFor(t, e, fixtureHost, 0xABC123, now.Add(time.Hour))
	// Re-enroll with the key of the certificate just issued, using a second phrase.
	id2, err := e.store.AddPhrase(context.Background(), "one-two-three-four-five", now, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := e.store.Enroll(context.Background(), id2, fixtureHost, "txn-re", pub, now); err != nil || !ok {
		t.Fatalf("Enroll = %v, %v", ok, err)
	}

	e.asRenew()
	e.setKey(base64.StdEncoding.EncodeToString(pub))
	wantAllow(t, e.do(t), true)
	if w := e.validate(validateToken, "abc123"); w.Code != http.StatusOK {
		t.Fatalf("validate before removal: %d", w.Code)
	}

	if ok, err := f.DeleteDevice(context.Background(), fixtureHost); err != nil || !ok {
		t.Fatal(ok, err)
	}
	wantAllow(t, e.do(t), false) // renewal
	e.asEnroll()
	e.setChallenge(t, phrase, fixtureSerial)
	e.body["scepTransactionID"] = "txn-new"
	wantAllow(t, e.do(t), false) // enrollment
	w := e.validate(validateToken, "abc123")
	if w.Code != http.StatusForbidden || !strings.Contains(w.Header().Get(ReasonHeader), "allowlist") {
		t.Errorf("validate after removal: %d %q", w.Code, w.Header().Get(ReasonHeader))
	}

	// Putting it back brings it back.
	if err := f.PutDevice(context.Background(), allowlist.Device{Hostname: fixtureHost, Serial: fixtureSerial}); err != nil {
		t.Fatal(err)
	}
	e.asRenew()
	wantAllow(t, e.do(t), true)
}

// One datastore read for the device per request, however many devices there are.
func TestStoreListReadsOnceByKeyPerRequest(t *testing.T) {
	e, f := storeEnv(t, 0, func(c *Config) { c.ValidateToken = validateToken })
	run := testsecret.Hostname()
	for i := 0; i < 200; i++ { // a crowd of other devices changes nothing
		d := allowlist.Device{Hostname: run + "-" + string(rune('A'+i%26)) + string(rune('a'+i/26)), Serial: run + "-S" + string(rune('A'+i%26)) + string(rune('a'+i/26))}
		if err := f.PutDevice(context.Background(), d); err != nil {
			t.Fatal(err)
		}
	}

	e.setChallenge(t, phrase, fixtureSerial)
	f.reads.Store(0)
	wantAllow(t, e.do(t), true)
	if n := f.reads.Load(); n != 1 {
		t.Errorf("an enrollment made %d device reads, want 1", n)
	}
	e.asRenew()
	f.reads.Store(0)
	wantAllow(t, e.do(t), true)
	if n := f.reads.Load(); n != 1 {
		t.Errorf("a renewal made %d device reads, want 1", n)
	}
	pub := issueFor(t, e, otherHost, 0xABC124, now.Add(time.Hour))
	pin(t, e, otherHost, pub)
	f.reads.Store(0)
	if w := e.validate(validateToken, "abc124"); w.Code != http.StatusOK {
		t.Fatalf("validate: %d", w.Code)
	}
	if n := f.reads.Load(); n != 1 {
		t.Errorf("a validation made %d device reads, want 1", n)
	}
}

func TestStoreListFailsClosed(t *testing.T) {
	e, f := storeEnv(t, 0, func(c *Config) { c.ValidateToken = validateToken })
	e.setChallenge(t, phrase, fixtureSerial)
	wantAllow(t, e.do(t), true) // the fixture host enrolls
	pub := issueFor(t, e, otherHost, 0xABC125, now.Add(time.Hour))
	pin(t, e, otherHost, pub)
	f.fail.Store(true)

	for name, do := range map[string]func() int{
		"enroll": func() int { e.asEnroll(); e.setChallenge(t, phrase, fixtureSerial); return e.do(t).Code },
		"renew":  func() int { e.asRenew(); return e.do(t).Code },
		"validate": func() int {
			return e.validate(validateToken, "abc125").Code
		},
	} {
		if code := do(); code != http.StatusInternalServerError {
			t.Errorf("%s with the datastore down: status %d, want 500 (never an allow)", name, code)
		}
	}
	// A 200 with {"allow": false} would be a refusal the device treats as final;
	// a 500 makes step-ca retry, and nothing was recorded.
	if pins, _ := f.ListPins(context.Background()); len(pins) != 2 {
		t.Errorf("pins changed during the outage: %+v", pins)
	}
	f.fail.Store(false)
	e.asRenew()
	wantAllow(t, e.do(t), true)
}

// With the cache on, a removal waits out the cache time: the documented cost.
func TestStoreListCacheDelaysRemoval(t *testing.T) {
	e, f := storeEnv(t, time.Minute, nil)
	e.setChallenge(t, phrase, fixtureSerial)
	wantAllow(t, e.do(t), true)
	e.asRenew()
	f.reads.Store(0)
	wantAllow(t, e.do(t), true)
	if f.reads.Load() != 0 {
		t.Errorf("a cached device was read again (%d reads)", f.reads.Load())
	}

	if _, err := f.DeleteDevice(context.Background(), fixtureHost); err != nil {
		t.Fatal(err)
	}
	wantAllow(t, e.do(t), true) // still cached
}

func TestStoreListCacheExpires(t *testing.T) {
	clock := now
	f := &flakyDevices{}
	e := newEnv(t, func(c *Config) {
		f.Store = c.State.(store.Store)
		f.Store.PutDevice(context.Background(), allowlist.Device{Hostname: fixtureHost, Serial: fixtureSerial})
		l, err := devicelist.New(f, devicelist.Options{CacheTTL: time.Minute, Now: func() time.Time { return clock }})
		if err != nil {
			t.Fatal(err)
		}
		c.Allowlist, c.State = l, f
	})
	e.setChallenge(t, phrase, fixtureSerial)
	wantAllow(t, e.do(t), true)
	e.asRenew()
	f.DeleteDevice(context.Background(), fixtureHost)
	wantAllow(t, e.do(t), true) // within the cache time
	clock = clock.Add(61 * time.Second)
	wantAllow(t, e.do(t), false) // after it
}

// Malformed names and certificate requests never reach an allow, whatever the
// list is kept in, and never crash the handler.
func TestStoreListMalformedHostnames(t *testing.T) {
	hostile := []string{
		"", " ", "\x00", "A\x00B", strings.Repeat("A", 65), strings.Repeat("A", 4096), "../../" + fixtureHost,
		fixtureHost + "\x00", fixtureHost + ",EVIL", "*", "%", "'; DROP TABLE devices; --", "__A__", ".", "..", "A/B",
		"\xff\xfe", "ünï" + fixtureHost, fixtureHost + ".", "." + fixtureHost, strings.ToLower(fixtureHost) + " x",
	}
	e, _ := storeEnv(t, 0, nil)
	for _, h := range hostile {
		for _, who := range []func(){e.asEnroll, e.asRenew} {
			who()
			e.setHost(h)
			e.setChallenge(t, phrase, fixtureSerial)
			w := e.do(t)
			if w.Code == http.StatusOK {
				wantAllow(t, w, false)
			} else if w.Code != http.StatusInternalServerError && w.Code != http.StatusBadRequest {
				t.Errorf("hostname %q: unexpected status %d", h, w.Code)
			}
		}
	}
	if pins, _ := e.store.ListPins(context.Background()); len(pins) != 0 {
		t.Errorf("a malformed request pinned a key: %+v", pins)
	}
}

// FuzzStoreListHostname feeds arbitrary common names through the handler with the
// device list in the datastore. Only the fixture's own name (in any case, with
// surrounding blanks) may be allowed; nothing may panic.
func FuzzStoreListHostname(f *testing.F) {
	for _, s := range []string{fixtureHost, strings.ToLower(fixtureHost), " " + fixtureHost + "\n", otherHost, strangerHost,
		"", "\x00", "a/b", "__x__", fixtureHost + "x", "x" + fixtureHost} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, cn string) {
		e, _ := storeEnv(t, 0, nil)
		e.setCN(cn)
		e.setSANs() // no SANs: only the CN names the host
		e.setChallenge(t, phrase, fixtureSerial)
		w := e.do(t)
		switch w.Code {
		case http.StatusOK:
			var resp struct{ Allow bool }
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("not JSON: %q", w.Body.String())
			}
			if resp.Allow && strings.ToUpper(strings.Trim(cn, " \t\r\n")) != fixtureHost {
				t.Errorf("allowed %q, which is not the fixture host", cn)
			}
		case http.StatusInternalServerError, http.StatusBadRequest:
		default:
			t.Errorf("status %d for %q", w.Code, cn)
		}
	})
}
