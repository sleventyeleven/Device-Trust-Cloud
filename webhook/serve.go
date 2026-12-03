package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/devicelist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/server"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/store"
)

func cmdServe(args []string, e env) error {
	var envErr error // a malformed value in an environment variable that sets a flag default
	fs := newFlags("serve", e)
	db := dbFlag(fs, e)
	devices := fs.String("devices", e.getenv("DTW_DEVICES"), "allowlist file, lines of HOSTNAME,SERIAL[,note] (env DTW_DEVICES)")
	fromStore := fs.Bool("devices-from-store", envBool(e, "DTW_DEVICES_FROM_STORE", &envErr), "read the device list from the datastore (see 'devices import') instead of a file; exclusive with -devices (env DTW_DEVICES_FROM_STORE)")
	deviceCache := fs.Duration("device-cache", envDuration(e, "DTW_DEVICE_CACHE", &envErr), "with -devices-from-store, remember a device for this long instead of reading it on every request; off (0) by default. A device removed from the list stays allowed for up to this long on a server that has it cached (env DTW_DEVICE_CACHE)")
	retention := fs.Duration("ledger-retention", envDuration(e, "DTW_LEDGER_RETENTION", &envErr), "make the datastore delete ledger and use records this long after they are written (DynamoDB TTL, Firestore TTL policy; both must be enabled on the datastore, see the README). Off (0) by default, nothing expires. Must be at least -cert-lifetime plus 7 days. Not for SQLite: use the prune command (env DTW_LEDGER_RETENTION)")
	certLifetime := fs.Duration("cert-lifetime", envDuration(e, "DTW_CERT_LIFETIME", &envErr), "the lifetime step-ca gives certificates, which -ledger-retention is checked against (env DTW_CERT_LIFETIME)")
	enrollProv := fs.String("enroll-provisioner", e.getenv("DTW_ENROLL_PROVISIONER"), "name of the SCEP provisioner for enrollment: phrase challenge, single use, pins the host's key (env DTW_ENROLL_PROVISIONER)")
	renewProv := fs.String("renew-provisioner", e.getenv("DTW_RENEW_PROVISIONER"), "name of the SCEP provisioner for renewal: allowed only with the key the host enrolled with, no phrase (env DTW_RENEW_PROVISIONER)")
	listen := fs.String("listen", "127.0.0.1:8081", "address to listen on")
	tlsCert := fs.String("tls-cert", e.getenv("DTW_TLS_CERT"), "TLS certificate (PEM) step-ca will trust; re-read when the file changes (env DTW_TLS_CERT)")
	tlsKey := fs.String("tls-key", e.getenv("DTW_TLS_KEY"), "TLS private key (PEM) (env DTW_TLS_KEY)")
	insecure := fs.Bool("insecure-http", false, "serve plain HTTP. step-ca only calls https webhook URLs, so this is for local testing")
	noSecret := fs.Bool("no-signing-secret", false, "accept step-ca's empty-key signature. A step-ca configured through a static ca.json cannot hold a webhook signing secret and signs with an empty key; keep the server on a private interface")
	secretFile := fs.String("signing-secrets-file", "", "file holding the webhook signing secrets, instead of $DTW_SIGNING_SECRETS")
	validateFile := fs.String("validate-token-file", "", "turn on GET /validate for a gateway's auth_request, protected by the bearer token in this file, instead of $DTW_VALIDATE_TOKEN. Off unless a token is given")
	if err := parse(fs, args); err != nil {
		return err
	}

	if envErr != nil {
		return usageErr(e, "%v", envErr)
	}
	switch {
	case *devices != "" && *fromStore:
		return usageErr(e, "choose one device list, not both: -devices FILE (DTW_DEVICES) or -devices-from-store (DTW_DEVICES_FROM_STORE)")
	case *devices == "" && !*fromStore:
		return usageErr(e, "an allowlist is required: pass -devices FILE (or set DTW_DEVICES), or -devices-from-store (or set DTW_DEVICES_FROM_STORE) to keep it in the datastore")
	case *deviceCache != 0 && !*fromStore:
		return usageErr(e, "-device-cache only applies with -devices-from-store")
	}
	if *retention != 0 {
		if err := store.ValidateRetention(*retention, *certLifetime); err != nil {
			return usageErr(e, "-ledger-retention: %v", err)
		}
	}
	if *enrollProv == "" && *renewProv == "" {
		return usageErr(e, "name the provisioner(s) to serve: -enroll-provisioner and/or -renew-provisioner")
	}
	useTLS := *tlsCert != "" || *tlsKey != ""
	switch {
	case useTLS && (*tlsCert == "" || *tlsKey == ""):
		return usageErr(e, "-tls-cert and -tls-key must be given together")
	case !useTLS && !*insecure:
		return usageErr(e, "step-ca only calls https webhook URLs: pass -tls-cert and -tls-key (or -insecure-http for local testing)")
	case useTLS && *insecure:
		return usageErr(e, "-insecure-http and -tls-cert/-tls-key are mutually exclusive")
	}
	raw, err := readSecret(e, *secretFile, "DTW_SIGNING_SECRETS")
	if err != nil {
		return err
	}
	// step-ca generates a signing secret per webhook; accept several, separated
	// by whitespace or commas.
	secrets := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	if len(secrets) == 0 && !*noSecret {
		return usageErr(e, "the webhook signing secret(s) are required: set DTW_SIGNING_SECRETS or -signing-secrets-file (or -no-signing-secret for a static ca.json)")
	}

	validateToken, err := readSecret(e, *validateFile, "DTW_VALIDATE_TOKEN")
	if err != nil {
		return err
	}
	if *validateFile != "" && validateToken == "" {
		return usageErr(e, "-validate-token-file is empty")
	}

	var list *allowlist.List
	if !*fromStore {
		if list, err = allowlist.Load(*devices); err != nil {
			return err
		}
	}
	st, err := store.OpenWith(*db, store.Options{LedgerRetention: *retention})
	if err != nil {
		return err
	}
	defer st.Close()

	logger := slog.New(slog.NewTextHandler(e.stderr, nil))
	var devs server.Allowlist
	var deviceCount any
	if !*fromStore {
		devs, deviceCount = list, list.Len()
	} else {
		dl, err := devicelist.New(st, devicelist.Options{CacheTTL: *deviceCache})
		if err != nil {
			return usageErr(e, "%v", err)
		}
		devs = dl
		deviceCount = "datastore"
		// One cheap read, so an empty list or an unreachable datastore shows in the log at start.
		if first, err := st.ListDevices(context.Background(), "", 1); err != nil {
			logger.Warn("could not read the device list; requests will fail until the datastore answers", "error", err)
		} else if len(first) == 0 {
			logger.Warn("the device list in the datastore is empty, so every request is refused; add devices with 'devices import'")
		}
	}

	h, err := server.New(server.Config{
		Allowlist:         devs,
		State:             st,
		SigningSecrets:    secrets,
		AllowEmptySecret:  *noSecret,
		EnrollProvisioner: *enrollProv,
		RenewProvisioner:  *renewProv,
		ValidateToken:     validateToken,
		Logger:            logger,
	})
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              *listen,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
	}
	if useTLS {
		kp, err := newKeyPairReloader(*tlsCert, *tlsKey)
		if err != nil {
			return err
		}
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: kp.GetCertificate}
	}
	logger.Info("listening", "addr", *listen, "tls", useTLS, "path", server.ChallengePath, "devices", deviceCount, "device-cache", *deviceCache, "ledger-retention", *retention,
		"enroll-provisioner", *enrollProv, "renew-provisioner", *renewProv, "unsigned-ok", *noSecret,
		"validate", validateToken != "")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() {
		if useTLS {
			errc <- srv.ListenAndServeTLS("", "")
		} else {
			errc <- srv.ListenAndServe()
		}
	}()
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// keyPairReloader serves a TLS certificate from files and picks up a renewed
// certificate without a restart: the files are re-read when either one changes.
type keyPairReloader struct {
	certFile, keyFile string

	mu      sync.Mutex
	cert    *tls.Certificate
	certMod time.Time
	keyMod  time.Time
}

func newKeyPairReloader(certFile, keyFile string) (*keyPairReloader, error) {
	r := &keyPairReloader{certFile: certFile, keyFile: keyFile}
	if _, err := r.GetCertificate(nil); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *keyPairReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	cs, err := os.Stat(r.certFile)
	if err != nil {
		return nil, err
	}
	ks, err := os.Stat(r.keyFile)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cert != nil && cs.ModTime().Equal(r.certMod) && ks.ModTime().Equal(r.keyMod) {
		return r.cert, nil
	}
	c, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		if r.cert != nil {
			return r.cert, nil // a half-written renewal: keep serving the last good one
		}
		return nil, err
	}
	r.cert, r.certMod, r.keyMod = &c, cs.ModTime(), ks.ModTime()
	return r.cert, nil
}

// envBool reads a boolean flag default from the environment. A value that is set
// but not a boolean is recorded in *bad rather than silently read as false, which
// for DTW_DEVICES_FROM_STORE would mean serving a different list than intended.
func envBool(e env, name string, bad *error) bool {
	v := strings.TrimSpace(e.getenv(name))
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil && *bad == nil {
		*bad = fmt.Errorf("%s must be true or false, not %q", name, v)
	}
	return b
}

// envDuration reads a duration flag default from the environment, such as "30s".
func envDuration(e env, name string, bad *error) time.Duration {
	v := strings.TrimSpace(e.getenv(name))
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil && *bad == nil {
		*bad = fmt.Errorf("%s must be a duration such as 30s or 2m, not %q", name, v)
	}
	return d
}
