// Package server is the HTTP side of the webhook: it receives step-ca's
// SCEPCHALLENGE webhook calls and decides whether to allow the request. It
// serves two SCEP provisioners, told apart by the (signed) provisionerName in
// the request:
//
// Enrollment: the device sends a challenge computed from its serial number and
// a current enrollment phrase. The webhook looks the CSR's hostname up in the
// allowlist, recomputes the challenge from the serial recorded there, and if it
// matches and the phrase has not already been used by that host, allows the
// request and pins the CSR's public key to the host.
//
// Renewal: no phrase. The webhook allows the request only if the host is still
// on the allowlist and the CSR carries the public key the host enrolled with.
// A certificate issued for that key is useless to anyone without the private
// key, so renewing needs no shared secret at all.
//
// In both cases the host is the CSR's common name (or, if empty, its first DNS
// name), and the CSR may ask for nothing else (see identify).
//
// step-ca signs each call with an HMAC-SHA256 of the body (hex, in
// X-Smallstep-Signature) keyed with the webhook's signing secret, and expects
// {"allow": true|false} in reply. The tests build a request in step-ca's layout
// around a generated CSR.
//
// Notifications: step-ca can also call a NOTIFYING webhook after it has issued a
// certificate (or failed to). The server records each issued certificate in the
// store's ledger, which stands in for the audit trail a managed CA would keep.
// step-ca ignores a failed notification, so the ledger is best effort.
//
// Validation (optional, off unless a token is configured): a relying party such
// as an mTLS gateway can ask, through nginx's auth_request, whether a client
// certificate it has already verified is still welcome. This is what stands in
// for revocation, since there is no CRL or OCSP. See handleValidate.
package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/challenge"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/store"
)

const (
	// ChallengePath is where step-ca should send SCEPCHALLENGE webhook calls.
	ChallengePath = "/scep/challenge"
	// NotifyPath is where step-ca should send NOTIFYING webhook calls, which report
	// each issued certificate and each failure. Append ?provisioner=<name> to the
	// URL, because step-ca does not say which provisioner a SCEP notification is for.
	NotifyPath = "/scep/notify"
	// HealthPath answers 200 without authentication.
	HealthPath = "/healthz"
	// ValidatePath is the optional endpoint a gateway calls (GET, with the
	// client certificate's serial number) to ask whether to accept a certificate
	// it has already verified. It exists only when Config.ValidateToken is set.
	ValidatePath = "/validate"
	// ClientSerialHeader carries the serial number to validate. With nginx:
	// proxy_set_header X-Client-Serial $ssl_client_serial;
	ClientSerialHeader = "X-Client-Serial"
	// DeviceHostHeader is set on an allowed response, so the gateway can pass the
	// device's hostname on to the application with auth_request_set.
	DeviceHostHeader = "X-Device-Host"
	// ReasonHeader explains a refusal. It is for the gateway's logs; the device
	// never sees it.
	ReasonHeader = "X-Dtw-Reason"

	// minValidateToken is the shortest bearer token accepted. A token made with
	// `openssl rand -hex 32` is 64 characters.
	minValidateToken = 24

	maxBody = 1 << 20

	oidSubjectAltName = "2.5.29.17"
)

// Allowlist maps hostnames to devices.
type Allowlist interface {
	Lookup(hostname string) (allowlist.Device, bool, error)
}

// State is the part of the database the handler needs.
type State interface {
	ActivePhrases(ctx context.Context, now time.Time) ([]store.Phrase, error)
	Enroll(ctx context.Context, phraseID int64, host, txn string, pubkey []byte, now time.Time) (bool, error)
	PinFor(ctx context.Context, host string) ([]byte, bool, error)
	RecordIssued(ctx context.Context, c store.Issued) error
	GetIssued(ctx context.Context, serial string) (store.Issued, bool, error)
}

// Config configures a Handler.
type Config struct {
	Allowlist Allowlist
	State     State

	// SigningSecrets are the webhook signing secrets exactly as step-ca shows
	// them (base64). step-ca generates one per webhook, so a server handling two
	// provisioners usually has two. A request is accepted if it is signed with
	// any of them.
	SigningSecrets []string
	// AllowEmptySecret also accepts a signature made with an empty key. A
	// step-ca configured through a static ca.json cannot hold a webhook signing
	// secret (the field is not read from the file) and signs with an empty key.
	// That still detects corruption but proves nothing about the sender, so only
	// use it on a private interface.
	AllowEmptySecret bool

	// EnrollProvisioner and RenewProvisioner are the names of the SCEP
	// provisioners served in each mode. At least one is required; a request
	// from any other provisioner is refused.
	EnrollProvisioner string
	RenewProvisioner  string

	// ValidateToken turns on the /validate endpoint. Callers must present it as
	// "Authorization: Bearer <token>". Empty leaves the endpoint off.
	ValidateToken string

	Now    func() time.Time // defaults to time.Now
	Logger *slog.Logger     // defaults to slog.Default()
}

// Handler serves the webhook.
type Handler struct {
	cfg     Config
	secrets [][]byte
	mux     *http.ServeMux
}

// New validates cfg and returns a Handler.
func New(cfg Config) (*Handler, error) {
	if cfg.Allowlist == nil || cfg.State == nil {
		return nil, errors.New("server: allowlist and state store are required")
	}
	if cfg.EnrollProvisioner == "" && cfg.RenewProvisioner == "" {
		return nil, errors.New("server: name at least one provisioner to serve")
	}
	if cfg.EnrollProvisioner == cfg.RenewProvisioner {
		return nil, errors.New("server: the enrollment and renewal provisioners must be different")
	}
	var secrets [][]byte
	for _, s := range cfg.SigningSecrets {
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
		if err != nil || len(b) == 0 {
			return nil, errors.New("server: signing secrets must be the base64 strings step-ca shows when a webhook is created")
		}
		secrets = append(secrets, b)
	}
	if cfg.AllowEmptySecret {
		secrets = append(secrets, []byte{})
	}
	if len(secrets) == 0 {
		return nil, errors.New("server: at least one signing secret is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.ValidateToken != "" && len(cfg.ValidateToken) < minValidateToken {
		return nil, fmt.Errorf("server: the validation token must be at least %d characters (try: openssl rand -hex 32)", minValidateToken)
	}
	h := &Handler{cfg: cfg, secrets: secrets, mux: http.NewServeMux()}
	h.mux.HandleFunc("POST "+ChallengePath, h.handleChallenge)
	h.mux.HandleFunc("POST "+NotifyPath, h.handleNotify)
	h.mux.HandleFunc("GET "+HealthPath, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") })
	if cfg.ValidateToken != "" {
		h.mux.HandleFunc("GET "+ValidatePath, h.handleValidate)
	}
	return h, nil
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// The subset of step-ca's request body this server reads.
type requestBody struct {
	ProvisionerName        string `json:"provisionerName"`
	X509CertificateRequest *struct {
		Subject struct {
			CommonName string `json:"commonName"`
		} `json:"subject"`
		Extensions []struct {
			ID    string `json:"id"`
			Value []byte `json:"value"` // DER, base64 in JSON
		} `json:"extensions"`
		PublicKey []byte `json:"publicKey"` // PKIX DER, base64 in JSON
	} `json:"x509CertificateRequest"`
	SCEPChallenge     string `json:"scepChallenge"`
	SCEPTransactionID string `json:"scepTransactionID"`
}

func (h *Handler) validSignature(body []byte, sig []byte) bool {
	ok := false
	for _, secret := range h.secrets { // try all of them, without stopping at the first
		mac := hmac.New(sha256.New, secret)
		mac.Write(body)
		if hmac.Equal(sig, mac.Sum(nil)) {
			ok = true
		}
	}
	return ok
}

// readSigned reads a request body and checks step-ca's signature on it. If it
// returns false it has already answered the request.
func (h *Handler) readSigned(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return nil, false
	}
	sig, err := hex.DecodeString(r.Header.Get("X-Smallstep-Signature"))
	if err != nil || !h.validSignature(body, sig) {
		h.cfg.Logger.Warn("rejected request with a missing or bad signature", "remote", r.RemoteAddr)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	return body, true
}

func (h *Handler) handleChallenge(w http.ResponseWriter, r *http.Request) {
	log := h.cfg.Logger

	body, ok := h.readSigned(w, r)
	if !ok {
		return
	}

	var req requestBody
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	host, allow, reason, err := h.decide(r.Context(), &req)
	if err != nil {
		// A 5xx makes step-ca retry once, which suits a transient failure.
		log.Error("could not evaluate request", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	log.Info("scep decision", "allow", allow, "reason", reason, "provisioner", req.ProvisionerName,
		"hostname", host, "transaction", req.SCEPTransactionID)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		Allow bool `json:"allow"`
	}{allow})
}

// The subset of step-ca's notification body this server reads.
type notifyBody struct {
	ProvisionerName        string `json:"provisionerName"`
	X509CertificateRequest *struct {
		Subject struct {
			CommonName string `json:"commonName"`
		} `json:"subject"`
	} `json:"x509CertificateRequest"`
	X509Certificate *struct {
		Raw []byte `json:"raw"` // DER, base64 in JSON
	} `json:"x509Certificate"`
	SCEPTransactionID    string `json:"scepTransactionID"`
	SCEPErrorCode        int    `json:"scepErrorCode"`
	SCEPErrorDescription string `json:"scepErrorDescription"`
}

// handleNotify records a certificate step-ca issued, or logs a failure. Nothing
// here can change what step-ca did, so every authenticated call is answered 200
// unless the ledger could not be written.
func (h *Handler) handleNotify(w http.ResponseWriter, r *http.Request) {
	log := h.cfg.Logger

	body, ok := h.readSigned(w, r)
	if !ok {
		return
	}
	var n notifyBody
	if err := json.Unmarshal(body, &n); err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	// step-ca does not put the provisioner's name in a SCEP notification, so each
	// provisioner's webhook URL carries it: /scep/notify?provisioner=<name>.
	if n.ProvisionerName == "" {
		if p := r.URL.Query().Get("provisioner"); len(p) <= 128 {
			n.ProvisionerName = p
		}
	}

	switch {
	case n.X509Certificate != nil && len(n.X509Certificate.Raw) > 0:
		cert, err := x509.ParseCertificate(n.X509Certificate.Raw)
		if err != nil {
			log.Warn("notification carried an unreadable certificate", "error", err)
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		name := cert.Subject.CommonName
		if name == "" && n.X509CertificateRequest != nil {
			name = n.X509CertificateRequest.Subject.CommonName
		}
		host, herr := challenge.NormalizeSerial(name)
		if herr != nil {
			host = name
		}
		keyHash := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
		issued := store.Issued{
			Serial:      strings.ToLower(cert.SerialNumber.Text(16)),
			Host:        host,
			Provisioner: n.ProvisionerName,
			Txn:         n.SCEPTransactionID,
			NotBefore:   cert.NotBefore.UTC(),
			NotAfter:    cert.NotAfter.UTC(),
			KeySHA256:   hex.EncodeToString(keyHash[:]),
			DNSNames:    cert.DNSNames,
			RecordedAt:  h.cfg.Now().UTC(),
		}
		if err := h.cfg.State.RecordIssued(r.Context(), issued); err != nil {
			log.Error("could not record issued certificate", "error", err, "serial", issued.Serial)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		log.Info("scep issued", "serial", issued.Serial, "hostname", host, "provisioner", n.ProvisionerName,
			"not_after", issued.NotAfter.Format(time.RFC3339), "key_sha256", issued.KeySHA256[:16],
			"transaction", n.SCEPTransactionID)
	case n.SCEPErrorCode != 0 || n.SCEPErrorDescription != "":
		host := ""
		if n.X509CertificateRequest != nil {
			host = strings.ToUpper(strings.TrimSpace(n.X509CertificateRequest.Subject.CommonName))
		}
		log.Warn("scep failed", "hostname", host, "provisioner", n.ProvisionerName, "code", n.SCEPErrorCode,
			"description", n.SCEPErrorDescription, "transaction", n.SCEPTransactionID)
	default:
		log.Info("scep notification with nothing to record", "provisioner", n.ProvisionerName, "transaction", n.SCEPTransactionID)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		Allow bool `json:"allow"`
	}{true})
}

// handleValidate answers a gateway's question "is this certificate still
// welcome?". The gateway has already checked the certificate's signature, chain
// and validity, so all it sends is the serial number; this adds what a CRL
// would have: the answer for a certificate that has not expired but should no
// longer work. Answers (for nginx's auth_request, 2xx lets the request through,
// 401 and 403 refuse it, anything else is treated as an error):
//
//	200  allowed; X-Device-Host names the device
//	403  refused; X-Dtw-Reason says why (for the gateway's log)
//	401  the bearer token is missing or wrong
//	400  no usable serial number
//	500  the database or allowlist could not be read (the gateway should fail closed)
//
// A certificate is allowed only if all of these hold:
//
//   - it is in the issuance ledger (so this server saw step-ca issue it; the
//     ledger is best effort, so a certificate whose notification was lost is
//     refused until the device renews, which fails closed)
//   - it has not expired
//   - its host is still on the allowlist (removing a host revokes its
//     certificate here at once, not at its expiry)
//   - the host still has an enrolled key, and it is the key in the certificate.
//     Re-enrolling a host with a new key therefore revokes every certificate for
//     the old key, and clearing the host's pin revokes them all.
func (h *Handler) handleValidate(w http.ResponseWriter, r *http.Request) {
	log := h.cfg.Logger

	if !h.validToken(r.Header.Get("Authorization")) {
		log.Warn("rejected a validation request with a missing or bad token", "remote", r.RemoteAddr)
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	serial, ok := normalizeCertSerial(r.Header.Get(ClientSerialHeader))
	if !ok {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	host, allow, reason, err := h.validate(r.Context(), serial)
	if err != nil {
		log.Error("could not validate certificate", "error", err, "serial", serial)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	log.Info("scep validate", "allow", allow, "reason", reason, "serial", serial, "hostname", host)
	if !allow {
		w.Header().Set(ReasonHeader, reason)
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	w.Header().Set(DeviceHostHeader, host)
	io.WriteString(w, "ok\n")
}

func (h *Handler) validToken(authorization string) bool {
	const prefix = "Bearer "
	if len(authorization) <= len(prefix) || !strings.EqualFold(authorization[:len(prefix)], prefix) {
		return false
	}
	// Hash both sides so the comparison takes the same time whatever the length.
	got := sha256.Sum256([]byte(strings.TrimSpace(authorization[len(prefix):])))
	want := sha256.Sum256([]byte(h.cfg.ValidateToken))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

// normalizeCertSerial turns a serial number as a gateway presents it (nginx's
// $ssl_client_serial is upper-case hex, possibly zero padded) into the form the
// ledger keeps: lower-case hex without leading zeros.
func normalizeCertSerial(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || len(s) > 64 {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	if s = strings.TrimLeft(s, "0"); s == "" {
		s = "0"
	}
	return s, true
}

// validate returns the host the certificate was issued to, whether to allow it,
// and a short reason. The error is non-nil only for internal failures.
func (h *Handler) validate(ctx context.Context, serial string) (host string, allow bool, reason string, err error) {
	c, found, err := h.cfg.State.GetIssued(ctx, serial)
	if err != nil {
		return "", false, "", err
	}
	if !found {
		return "", false, "certificate is not in the issuance ledger", nil
	}
	host = c.Host
	if !h.cfg.Now().Before(c.NotAfter) {
		return host, false, "certificate has expired", nil
	}
	if _, listed, err := h.cfg.Allowlist.Lookup(host); err != nil {
		return host, false, "", err
	} else if !listed {
		return host, false, "host is no longer on the allowlist", nil
	}
	pinned, ok, err := h.cfg.State.PinFor(ctx, host)
	if err != nil {
		return host, false, "", err
	}
	if !ok {
		return host, false, "host has no enrolled key", nil
	}
	sum := sha256.Sum256(pinned)
	if hex.EncodeToString(sum[:]) != c.KeySHA256 {
		return host, false, "certificate is not for the key the host is enrolled with", nil
	}
	return host, true, "certificate is current", nil
}

// identify returns the normalised hostname the request claims, after checking
// that the CSR asks for nothing else: every SAN must be a DNS name equal to the
// hostname or one of its subdomains. This matters because the certificate
// template copies the CSR's subject and SANs into the certificate, so a host
// allowed to enroll as "A" could otherwise ask for a certificate naming "B".
func identify(req *requestBody) (string, error) {
	csr := req.X509CertificateRequest
	if csr == nil {
		return "", errors.New("request has no certificate request")
	}

	var dns []string
	sans := 0
	for _, ext := range csr.Extensions {
		if ext.ID != oidSubjectAltName {
			continue
		}
		if sans++; sans > 1 {
			return "", errors.New("certificate request has more than one SAN extension")
		}
		names, err := dnsNames(ext.Value)
		if err != nil {
			return "", err
		}
		dns = names
	}

	name := csr.Subject.CommonName
	if strings.TrimSpace(name) == "" && len(dns) > 0 {
		name = dns[0]
	}
	host, err := challenge.NormalizeSerial(name)
	if err != nil {
		return "", errors.New("certificate request has no usable common name or DNS name")
	}
	for _, n := range dns {
		n = strings.ToUpper(n)
		if n != host && !strings.HasPrefix(n, host+".") {
			return host, fmt.Errorf("certificate request asks for DNS name %q, which is not %s or a subdomain of it", n, host)
		}
	}
	return host, nil
}

// dnsNames decodes a SAN extension value and returns its names, failing if it
// holds anything other than DNS names (email, IP, URI, otherName, ...).
func dnsNames(der []byte) ([]string, error) {
	var seq asn1.RawValue
	if rest, err := asn1.Unmarshal(der, &seq); err != nil || len(rest) != 0 ||
		seq.Class != asn1.ClassUniversal || seq.Tag != asn1.TagSequence {
		return nil, errors.New("certificate request has an unreadable SAN extension")
	}
	var names []string
	for rest := seq.Bytes; len(rest) > 0; {
		var gn asn1.RawValue
		var err error
		if rest, err = asn1.Unmarshal(rest, &gn); err != nil {
			return nil, errors.New("certificate request has an unreadable SAN extension")
		}
		if gn.Class != asn1.ClassContextSpecific || gn.Tag != 2 { // 2 = dNSName
			return nil, errors.New("certificate request has a SAN that is not a DNS name")
		}
		names = append(names, string(gn.Bytes))
	}
	return names, nil
}

// decide returns the hostname it found, whether to allow, and a short reason
// for the log. The error is non-nil only for internal failures, never a denial.
func (h *Handler) decide(ctx context.Context, req *requestBody) (host string, allow bool, reason string, err error) {
	var renew bool
	switch {
	case h.cfg.EnrollProvisioner != "" && req.ProvisionerName == h.cfg.EnrollProvisioner:
	case h.cfg.RenewProvisioner != "" && req.ProvisionerName == h.cfg.RenewProvisioner:
		renew = true
	default:
		return "", false, "request is from a provisioner this server does not serve", nil
	}

	host, ierr := identify(req)
	if ierr != nil {
		return host, false, ierr.Error(), nil
	}
	pub := req.X509CertificateRequest.PublicKey
	if len(pub) == 0 {
		return host, false, "request carries no public key", nil
	}

	dev, listed, err := h.cfg.Allowlist.Lookup(host)
	if err != nil {
		return host, false, "", err
	}
	if !listed {
		return host, false, "hostname is not on the allowlist", nil
	}

	if renew {
		return h.decideRenew(ctx, host, pub)
	}
	return h.decideEnroll(ctx, req, dev, pub)
}

func (h *Handler) decideRenew(ctx context.Context, host string, pub []byte) (string, bool, string, error) {
	pinned, ok, err := h.cfg.State.PinFor(ctx, host)
	if err != nil {
		return host, false, "", err
	}
	if !ok {
		return host, false, "host has no enrolled key: it must enroll first", nil
	}
	if !bytes.Equal(pinned, pub) {
		return host, false, "public key differs from the one the host enrolled with", nil
	}
	return host, true, "renewal with the enrolled key", nil
}

func (h *Handler) decideEnroll(ctx context.Context, req *requestBody, dev allowlist.Device, pub []byte) (string, bool, string, error) {
	host := dev.Hostname
	if req.SCEPChallenge == "" {
		return host, false, "no challenge presented", nil
	}
	now := h.cfg.Now()
	phrases, err := h.cfg.State.ActivePhrases(ctx, now)
	if err != nil {
		return host, false, "", err
	}

	// Compare against every active phrase without stopping at the first match.
	presented := []byte(req.SCEPChallenge)
	var matched []store.Phrase
	for _, p := range phrases {
		want, cerr := challenge.Compute(p.Phrase, dev.Serial)
		if cerr != nil {
			return host, false, "", cerr
		}
		if subtle.ConstantTimeCompare(presented, []byte(want)) == 1 {
			matched = append(matched, p)
		}
	}
	if len(matched) == 0 {
		return host, false, "challenge does not match an active phrase", nil
	}
	for _, p := range matched {
		ok, err := h.cfg.State.Enroll(ctx, p.ID, host, req.SCEPTransactionID, pub, now)
		if err != nil {
			return host, false, "", err
		}
		if ok {
			return host, true, fmt.Sprintf("enrolled with phrase %d; key pinned", p.ID), nil
		}
	}
	return host, false, "phrase already used by this host", nil
}
