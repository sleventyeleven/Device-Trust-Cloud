package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/store"
)

func TestPruneCommand(t *testing.T) {
	db := filepath.Join(t.TempDir(), "p.db")
	environ := map[string]string{"DTW_DB": db}
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for serial, notAfter := range map[string]time.Time{"aa": now.Add(-90 * 24 * time.Hour), "bb": now.Add(time.Hour)} {
		if err := st.RecordIssued(context.Background(), store.Issued{Serial: serial, Host: cliHost, NotBefore: now.Add(-100 * 24 * time.Hour), NotAfter: notAfter, RecordedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	if r := runCLI(t, "", environ, "prune", "-dry-run"); r.code != 0 || !strings.Contains(r.out, "would delete 1 ledger row(s) and 0 use record(s)") {
		t.Fatalf("dry run: %+v", r)
	}
	if r := runCLI(t, "", environ, "prune", "-older-than", "1h"); r.code != 0 || !strings.Contains(r.out, "deleted 1 ledger row(s)") {
		t.Fatalf("prune: %+v", r)
	}
	if r := runCLI(t, "", environ, "issued", "list"); strings.Contains(r.out, "aa") && strings.Contains(r.out, "\naa") || !strings.Contains(r.out, "bb") {
		t.Errorf("after prune: %+v", r)
	}
	if r := runCLI(t, "", environ, "prune", "extra"); r.code != 2 {
		t.Errorf("stray argument: %+v", r)
	}
}

func TestServeRetentionFlags(t *testing.T) {
	dir := t.TempDir()
	devices := filepath.Join(dir, "devices.csv")
	os.WriteFile(devices, []byte("ABC,SN1\n"), 0o600)
	base := map[string]string{"DTW_DB": filepath.Join(dir, "s.db"), "DTW_DEVICES": devices, "DTW_SIGNING_SECRETS": "c2VjcmV0"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	serve := []string{"serve", "-insecure-http", "-enroll-provisioner", "e"}
	for name, tc := range map[string]struct {
		env  map[string]string
		args []string
		want string
	}{
		"no cert lifetime":     {with(), []string{"-ledger-retention", "2160h"}, "certificate lifetime"},
		"too short, flags":     {with(), []string{"-ledger-retention", "720h", "-cert-lifetime", "720h"}, "must be at least"},
		"too short, env":       {with("DTW_LEDGER_RETENTION", "100h", "DTW_CERT_LIFETIME", "720h"), nil, "must be at least"},
		"negative":             {with(), []string{"-ledger-retention", "-1h", "-cert-lifetime", "720h"}, "positive"},
		"bad duration in env":  {with("DTW_LEDGER_RETENTION", "ninety"), nil, "must be a duration"},
		"sqlite has no expiry": {with(), []string{"-ledger-retention", "2160h", "-cert-lifetime", "720h"}, "prune"},
	} {
		r := runCLI(t, "", tc.env, append(append([]string{}, serve...), tc.args...)...)
		if r.code == 0 || !strings.Contains(r.errOut, tc.want) {
			t.Errorf("%s: %+v", name, r)
		}
	}
}
