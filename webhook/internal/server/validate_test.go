package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/store"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/testsecret"
)

// A bearer token for /validate, made when the test binary starts like the
// other secrets.
var validateToken = testsecret.Token()

func newValidateEnv(t *testing.T) *env {
	t.Helper()
	return newEnv(t, func(c *Config) { c.ValidateToken = validateToken })
}

// validate asks /validate about a serial the way nginx's auth_request would: a
// GET carrying the token and the serial in a header.
func (e *env) validate(token, serial string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, ValidatePath, nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if serial != "" {
		r.Header.Set(ClientSerialHeader, serial)
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

// issueFor has step-ca "issue" a certificate: it generates a key, makes a
// certificate for host with the given serial and expiry, and delivers the
// NOTIFYING webhook for it, so the ledger entry is built by the real notify
// path. It returns the key as the enrollment pin holds it (PKIX DER).
func issueFor(t *testing.T, e *env, host string, serial int64, notAfter time.Time) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: now.Add(-time.Minute), NotAfter: notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	body := notification(t, enrollProv, fmt.Sprintf("txn-%d", serial), der)
	if w := e.postTo(NotifyPath, body, sign(enrollSecret, body)); w.Code != http.StatusOK {
		t.Fatalf("notify: status %d", w.Code)
	}
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// pin enrolls host with pub, as a successful enrollment does.
func pin(t *testing.T, e *env, host string, pub []byte) {
	t.Helper()
	ctx := context.Background()
	phrases, err := e.store.ActivePhrases(ctx, now)
	if err != nil || len(phrases) == 0 {
		t.Fatalf("phrases = %+v, %v", phrases, err)
	}
	if ok, err := e.store.Enroll(ctx, phrases[0].ID, host, "txn-pin", pub, now); err != nil || !ok {
		t.Fatalf("Enroll = %v, %v", ok, err)
	}
}

func TestValidateIsOffUnlessATokenIsConfigured(t *testing.T) {
	e := newEnv(t, nil)
	if w := e.validate(validateToken, "ab"); w.Code != http.StatusNotFound {
		t.Errorf("status %d, want 404 when no token is configured", w.Code)
	}
}

func TestValidateAllowsACurrentCertificate(t *testing.T) {
	e := newValidateEnv(t)
	pub := issueFor(t, e, fixtureHost, 0xABCDEF, now.Add(24*time.Hour))
	pin(t, e, fixtureHost, pub)

	// nginx's $ssl_client_serial is upper-case hex, and may be zero padded; the
	// ledger holds lower-case hex without leading zeros.
	for _, serial := range []string{"abcdef", "ABCDEF", "00ABCDEF", " abcdef "} {
		w := e.validate(validateToken, serial)
		if w.Code != http.StatusOK {
			t.Errorf("serial %q: status %d (%s), want 200", serial, w.Code, w.Header().Get(ReasonHeader))
			continue
		}
		if got := w.Header().Get(DeviceHostHeader); got != fixtureHost {
			t.Errorf("serial %q: %s = %q, want %q", serial, DeviceHostHeader, got, fixtureHost)
		}
	}
}

func TestValidateRequiresTheToken(t *testing.T) {
	e := newValidateEnv(t)
	pub := issueFor(t, e, fixtureHost, 0xABCDEF, now.Add(time.Hour))
	pin(t, e, fixtureHost, pub)

	other := testsecret.Token()
	for name, auth := range map[string]string{
		"no header":    "",
		"wrong token":  "Bearer " + other,
		"no scheme":    validateToken,
		"basic scheme": "Basic " + validateToken,
		"empty bearer": "Bearer ",
		"prefix only":  "Bearer " + validateToken[:len(validateToken)-1],
		"extra suffix": "Bearer " + validateToken + "x",
	} {
		r := httptest.NewRequest(http.MethodGet, ValidatePath, nil)
		r.Header.Set(ClientSerialHeader, "abcdef")
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, w.Code)
		}
		if w.Header().Get(DeviceHostHeader) != "" {
			t.Errorf("%s: an unauthenticated caller was told the device's host", name)
		}
	}
	// The scheme name is case-insensitive.
	r := httptest.NewRequest(http.MethodGet, ValidatePath, nil)
	r.Header.Set("Authorization", "bearer "+validateToken)
	r.Header.Set(ClientSerialHeader, "abcdef")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("lower-case scheme: status %d, want 200", w.Code)
	}
}

func TestValidateRefuses(t *testing.T) {
	e := newValidateEnv(t)

	// good: current, listed, enrolled with its key
	pubGood := issueFor(t, e, fixtureHost, 0x1001, now.Add(time.Hour))
	pin(t, e, fixtureHost, pubGood)

	// expired: otherwise fine
	pubOld := issueFor(t, e, otherHost, 0x2002, now.Add(-time.Second))
	pin(t, e, otherHost, pubOld)

	// not on the allowlist any more
	pubGone := issueFor(t, e, strangerHost, 0x3003, now.Add(time.Hour))
	pin(t, e, strangerHost, pubGone)

	ctx := context.Background()

	// A certificate for a key the host is no longer enrolled with: issued for
	// one key, then the host's pin was replaced.
	_ = issueFor(t, e, fixtureHost, 0x4004, now.Add(time.Hour))
	// (the pin still holds pubGood, not the key of 0x4004)

	cases := []struct {
		name, serial, reason string
	}{
		{"never issued", "deadbeef", "not in the issuance ledger"},
		{"expired", "2002", "expired"},
		{"host removed from the allowlist", "3003", "no longer on the allowlist"},
		{"issued for a key the host is not enrolled with", "4004", "not for the key"},
	}
	for _, tc := range cases {
		w := e.validate(validateToken, tc.serial)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", tc.name, w.Code)
			continue
		}
		if got := w.Header().Get(ReasonHeader); !strings.Contains(got, tc.reason) {
			t.Errorf("%s: reason %q, want it to mention %q", tc.name, got, tc.reason)
		}
		if w.Header().Get(DeviceHostHeader) != "" {
			t.Errorf("%s: a refusal named the host", tc.name)
		}
	}
	if w := e.validate(validateToken, "1001"); w.Code != http.StatusOK {
		t.Fatalf("control: the good certificate got %d", w.Code)
	}

	// Clearing the host's pin revokes its certificates at once...
	if cleared, err := e.store.ClearPin(ctx, fixtureHost); err != nil || !cleared {
		t.Fatalf("ClearPin = %v, %v", cleared, err)
	}
	w := e.validate(validateToken, "1001")
	if w.Code != http.StatusForbidden || !strings.Contains(w.Header().Get(ReasonHeader), "no enrolled key") {
		t.Errorf("after clearing the pin: status %d, reason %q", w.Code, w.Header().Get(ReasonHeader))
	}
	// ...and enrolling again with the same key restores them (a renewal is for the enrolled key).
	pin(t, e, fixtureHost, pubGood)
	if w := e.validate(validateToken, "1001"); w.Code != http.StatusOK {
		t.Errorf("after re-enrolling with the same key: status %d", w.Code)
	}
}

// A host that re-enrolls with a new key revokes every certificate for the old one.
func TestValidateReEnrollingRevokesTheOldKey(t *testing.T) {
	e := newValidateEnv(t)
	oldPub := issueFor(t, e, fixtureHost, 0x5005, now.Add(time.Hour))
	pin(t, e, fixtureHost, oldPub)
	if w := e.validate(validateToken, "5005"); w.Code != http.StatusOK {
		t.Fatalf("before: status %d", w.Code)
	}

	if _, err := e.store.ClearPin(context.Background(), fixtureHost); err != nil {
		t.Fatal(err)
	}
	newPub := issueFor(t, e, fixtureHost, 0x6006, now.Add(time.Hour))
	pin(t, e, fixtureHost, newPub)

	if w := e.validate(validateToken, "5005"); w.Code != http.StatusForbidden {
		t.Errorf("certificate for the old key: status %d, want 403", w.Code)
	}
	if w := e.validate(validateToken, "6006"); w.Code != http.StatusOK {
		t.Errorf("certificate for the new key: status %d, want 200", w.Code)
	}
}

func TestValidateRejectsAnUnusableSerial(t *testing.T) {
	e := newValidateEnv(t)
	for name, serial := range map[string]string{
		"missing":       "",
		"not hex":       "xyz",
		"with a colon":  "ab:cd",
		"with a space":  "ab cd",
		"too long":      strings.Repeat("a", 65),
		"sql-ish":       "1; DROP TABLE issued",
		"path-ish":      "../../etc",
		"only a prefix": "0x",
	} {
		if w := e.validate(validateToken, serial); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, w.Code)
		}
	}
	// An all-zero serial is well formed; it is simply not in the ledger.
	if w := e.validate(validateToken, "000"); w.Code != http.StatusForbidden {
		t.Errorf("zero serial: status %d, want 403", w.Code)
	}
}

// The serial comes only from the header: nothing in the query string or the
// request line can stand in for it, so a client cannot choose what is looked up
// by anything but the header the gateway sets.
func TestValidateReadsTheSerialFromTheHeaderOnly(t *testing.T) {
	e := newValidateEnv(t)
	pub := issueFor(t, e, fixtureHost, 0xABCDEF, now.Add(time.Hour))
	pin(t, e, fixtureHost, pub)
	r := httptest.NewRequest(http.MethodGet, ValidatePath+"?serial=abcdef", nil)
	r.Header.Set("Authorization", "Bearer "+validateToken)
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status %d, want 400 when only the query string names a serial", w.Code)
	}
}

func TestValidateOnlyAnswersGet(t *testing.T) {
	e := newValidateEnv(t)
	r := httptest.NewRequest(http.MethodPost, ValidatePath, bytes.NewReader(nil))
	r.Header.Set("Authorization", "Bearer "+validateToken)
	r.Header.Set(ClientSerialHeader, "abcdef")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d, want 405", w.Code)
	}
}

func TestValidateReportsAStoreFailure(t *testing.T) {
	e := newValidateEnv(t)
	e.store.Close() // the next read fails
	if w := e.validate(validateToken, "abcdef"); w.Code != http.StatusInternalServerError {
		t.Errorf("status %d, want 500 so the gateway can fail closed", w.Code)
	}
}

func TestValidateReportsAnUnreadableAllowlist(t *testing.T) {
	// The allowlist file has become unreadable (it reloads when it changes): a
	// refusal here would look like a revocation, so the gateway has to be told it
	// is an error.
	e := newEnv(t, func(c *Config) {
		c.ValidateToken = validateToken
		c.Allowlist = failingList{}
	})
	pub := issueFor(t, e, fixtureHost, 0xABCDEF, now.Add(time.Hour))
	pin(t, e, fixtureHost, pub)
	if w := e.validate(validateToken, "abcdef"); w.Code != http.StatusInternalServerError {
		t.Errorf("status %d, want 500", w.Code)
	}
}

func TestNewRejectsAShortValidateToken(t *testing.T) {
	base := Config{Allowlist: fakeList{}, State: &store.SQLite{}, SigningSecrets: []string{enrollSecret},
		EnrollProvisioner: "a", RenewProvisioner: "b"}
	for _, tok := range []string{"x", strings.Repeat("a", minValidateToken-1)} {
		c := base
		c.ValidateToken = tok
		if _, err := New(c); err == nil {
			t.Errorf("a %d character token was accepted", len(tok))
		}
	}
	c := base
	c.ValidateToken = strings.Repeat("a", minValidateToken)
	if _, err := New(c); err != nil {
		t.Errorf("a %d character token was refused: %v", minValidateToken, err)
	}
}

func TestValidateLogsDoNotContainTheToken(t *testing.T) {
	var buf bytes.Buffer
	e := newEnv(t, func(c *Config) {
		c.ValidateToken = validateToken
		c.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	})
	pub := issueFor(t, e, fixtureHost, 0xABCDEF, now.Add(time.Hour))
	pin(t, e, fixtureHost, pub)
	wrong := testsecret.Token()
	e.validate(validateToken, "abcdef")
	e.validate(wrong, "abcdef")
	e.validate(validateToken, "nope")

	logs := buf.String()
	if !strings.Contains(logs, "scep validate") {
		t.Fatal("expected the decision to be logged")
	}
	for _, secret := range []string{validateToken, wrong} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs contain a token: %q", secret)
		}
	}
}

// failingList is an allowlist that cannot be read.
type failingList struct{}

func (failingList) Lookup(string) (allowlist.Device, bool, error) {
	return allowlist.Device{}, false, io.ErrUnexpectedEOF
}
