package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/store"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/testsecret"
)

func devEnv(t *testing.T) map[string]string {
	return map[string]string{"DTW_DB": filepath.Join(t.TempDir(), "devices.db")}
}

func TestDevicesAddRemoveListCount(t *testing.T) {
	environ := devEnv(t)
	h1, s1, h2, s2 := testsecret.Hostname(), testsecret.Serial(), testsecret.Hostname(), testsecret.Serial()

	if r := runCLI(t, "", environ, "devices", "add", strings.ToLower(h1), strings.ToLower(s1), "front", "desk, 2nd floor"); r.code != 0 || !strings.Contains(r.out, "added "+h1) {
		t.Fatalf("add: %+v", r)
	}
	if r := runCLI(t, "", environ, "devices", "add", h2, s2); r.code != 0 {
		t.Fatalf("add: %+v", r)
	}
	// Adding what is there is not an error; changing it needs -replace.
	if r := runCLI(t, "", environ, "devices", "add", h2, s2); r.code != 0 || !strings.Contains(r.out, "already") {
		t.Errorf("add again: %+v", r)
	}
	if r := runCLI(t, "", environ, "devices", "add", h2, testsecret.Serial()); r.code != 1 || !strings.Contains(r.errOut, "-replace") {
		t.Errorf("add over an existing host: %+v", r)
	}
	newSerial := testsecret.Serial()
	if r := runCLI(t, "", environ, "devices", "add", h2, newSerial, "-replace"); r.code != 0 || !strings.Contains(r.out, "updated "+h2) {
		t.Errorf("-replace after the arguments: %+v", r)
	}
	if r := runCLI(t, "", environ, "devices", "add", testsecret.Hostname(), s1); r.code != 1 || !strings.Contains(r.errOut, "already belongs") {
		t.Errorf("a serial already in use: %+v", r)
	}
	for _, bad := range [][]string{{"devices", "add", "only-a-host"}, {"devices", "add", "H,1", "S"}, {"devices", "add", "H", "S", "bad\nnote"}} {
		if r := runCLI(t, "", environ, bad...); r.code == 0 {
			t.Errorf("%v accepted: %+v", bad, r)
		}
	}

	if r := runCLI(t, "", environ, "devices", "count"); r.code != 0 || strings.TrimSpace(r.out) != "2" {
		t.Errorf("count: %+v", r)
	}
	r := runCLI(t, "", environ, "devices", "list")
	if r.code != 0 || !strings.Contains(r.out, h1) || !strings.Contains(r.out, "front desk, 2nd floor") || !strings.Contains(r.out, newSerial) || strings.Contains(r.out, s2) {
		t.Errorf("list: %+v", r)
	}
	if r := runCLI(t, "", environ, "devices", "list", "-n", "1"); strings.Count(strings.TrimSpace(r.out), "\n") != 1 {
		t.Errorf("list -n 1 should show a header and one device: %+v", r)
	}

	if r := runCLI(t, "", environ, "devices", "remove", strings.ToLower(h1)); r.code != 0 || !strings.Contains(r.out, "removed "+h1) {
		t.Errorf("remove: %+v", r)
	}
	if r := runCLI(t, "", environ, "devices", "remove", h1); r.code != 1 || !strings.Contains(r.errOut, "not in the list") {
		t.Errorf("remove again: %+v", r)
	}
	if r := runCLI(t, "", environ, "devices", "count"); strings.TrimSpace(r.out) != "1" {
		t.Errorf("count after remove: %+v", r)
	}
	for _, args := range [][]string{{"devices"}, {"devices", "bogus"}, {"devices", "remove"}, {"devices", "count", "extra"}, {"devices", "list", "-n", "-1"}} {
		if r := runCLI(t, "", environ, args...); r.code != 2 {
			t.Errorf("%v: %+v", args, r)
		}
	}
}

func TestDevicesImport(t *testing.T) {
	environ := devEnv(t)
	dir := t.TempDir()
	run := testsecret.Hostname() + "-"
	file := filepath.Join(dir, "devices.csv")
	write := func(s string) {
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("# fleet\n" + run + "A,SN-" + run + "1,note one\n" + run + "B,SN-" + run + "2\n")

	r := runCLI(t, "", environ, "devices", "import", file, "-dry-run")
	if r.code != 0 || !strings.Contains(r.out, "dry run: would add 2") || !strings.Contains(r.out, "+ "+run+"A") {
		t.Fatalf("dry run: %+v", r)
	}
	if r := runCLI(t, "", environ, "devices", "count"); strings.TrimSpace(r.out) != "0" {
		t.Fatalf("a dry run wrote something: %+v", r)
	}
	if r := runCLI(t, "", environ, "devices", "import", file); r.code != 0 || !strings.Contains(r.out, "added 2, changed 0, removed 0, unchanged 0") {
		t.Fatalf("import: %+v", r)
	}
	// The same file again changes nothing.
	if r := runCLI(t, "", environ, "devices", "import", file); r.code != 0 || !strings.Contains(r.out, "added 0, changed 0, removed 0, unchanged 2") {
		t.Errorf("repeat: %+v", r)
	}

	// Changes show up as changes; a host missing from the file is kept, with a hint.
	write(run + "A,SN-" + run + "9,note one\n" + run + "C,SN-" + run + "3\n")
	r = runCLI(t, "", environ, "devices", "import", file)
	if r.code != 0 || !strings.Contains(r.out, "added 1, changed 1, removed 0") || !strings.Contains(r.out, "~ "+run+"A serial SN-"+run+"1 -> SN-"+run+"9") ||
		!strings.Contains(r.errOut, "1 stored device(s) are not in the file") {
		t.Errorf("second import: %+v", r)
	}
	if r := runCLI(t, "", environ, "devices", "count"); strings.TrimSpace(r.out) != "3" {
		t.Errorf("count: %+v", r)
	}
	// -prune, given before or after the file, removes B.
	r = runCLI(t, "", environ, "devices", "import", "-prune", file)
	if r.code != 0 || !strings.Contains(r.out, "removed 1") || !strings.Contains(r.out, "- "+run+"B") {
		t.Errorf("prune: %+v", r)
	}
	// From standard input.
	if r := runCLI(t, run+"D,SN-"+run+"4\n", environ, "devices", "import", "-"); r.code != 0 || !strings.Contains(r.out, "added 1") {
		t.Errorf("stdin: %+v", r)
	}

	// Mistakes are refused whole, naming the line, and write nothing.
	for name, tc := range map[string]struct{ content, want string }{
		"bad line":         {run + "E,SN1\njusthost\n", "line 2"},
		"duplicate serial": {run + "E,SNX\n" + run + "F,snx\n", "already used"},
		"long note":        {run + "E,SN1," + strings.Repeat("n", store.MaxNoteLen+1) + "\n", "note"},
		"serial clash":     {run + "E,SN-" + run + "9\n", "-prune"},
	} {
		write(tc.content)
		r := runCLI(t, "", environ, "devices", "import", file)
		if r.code != 1 || !strings.Contains(r.errOut, tc.want) {
			t.Errorf("%s: %+v", name, r)
		}
	}
	if r := runCLI(t, "", environ, "devices", "count"); strings.TrimSpace(r.out) != "3" {
		t.Errorf("refused imports changed the list: %+v", r)
	}
	// An empty file would, with -prune, remove everything: refused.
	write("# nothing\n")
	if r := runCLI(t, "", environ, "devices", "import", "-prune", file); r.code != 1 || !strings.Contains(r.errOut, "refusing") {
		t.Errorf("empty file with -prune: %+v", r)
	}
	if r := runCLI(t, "", environ, "devices", "import", filepath.Join(dir, "missing.csv")); r.code != 1 {
		t.Errorf("missing file: %+v", r)
	}
	if r := runCLI(t, "", environ, "devices", "import"); r.code != 2 {
		t.Errorf("no file: %+v", r)
	}
}

// What export prints, import reads back, and the allowlist file reader accepts it as
// the same list: moving to the datastore and back loses nothing.
func TestDevicesExportRoundTrips(t *testing.T) {
	dir := t.TempDir()
	run := testsecret.Hostname() + "-"
	original := filepath.Join(dir, "original.csv")
	content := "# inventory\n\xef\xbb\xbf" + strings.ToLower(run) + "a , sn-" + run + "1 ,laptop, with a comma\n" +
		run + "B,SN-" + run + "2\n\n" + run + "C,SN-" + run + "3,  spaced note \n"
	if err := os.WriteFile(original, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	want, err := allowlist.Load(original)
	if err != nil {
		t.Fatal(err)
	}

	environ := devEnv(t)
	if r := runCLI(t, "", environ, "devices", "import", original); r.code != 0 {
		t.Fatalf("import: %+v", r)
	}
	exp := runCLI(t, "", environ, "devices", "export")
	if exp.code != 0 || !strings.Contains(exp.out, run+"A,SN-"+run+"1,laptop, with a comma\n") || !strings.Contains(exp.out, run+"B,SN-"+run+"2\n") {
		t.Fatalf("export: %+v", exp)
	}
	exported := filepath.Join(dir, "exported.csv")
	os.WriteFile(exported, []byte(exp.out), 0o600)

	// As an allowlist file it holds the same devices.
	got, err := allowlist.Load(exported)
	if err != nil || got.Len() != want.Len() {
		t.Fatalf("exported file: %v (len %d, want %d)", err, got.Len(), want.Len())
	}
	for _, h := range []string{run + "A", run + "B", run + "C"} {
		w, _, _ := want.Lookup(h)
		g, ok, _ := got.Lookup(h)
		if !ok || g != w {
			t.Errorf("%s: exported %+v, original %+v", h, g, w)
		}
	}
	// Imported into a fresh datastore it changes nothing, and exports identically.
	other := devEnv(t)
	if r := runCLI(t, "", other, "devices", "import", exported); r.code != 0 || !strings.Contains(r.out, "added 3") {
		t.Fatalf("re-import: %+v", r)
	}
	if again := runCLI(t, "", other, "devices", "export"); again.out != exp.out {
		t.Errorf("second export differs:\n%s\nvs\n%s", again.out, exp.out)
	}
	if r := runCLI(t, "", environ, "devices", "import", exported); !strings.Contains(r.out, "unchanged 3") {
		t.Errorf("importing the export back into the same store changed something: %+v", r)
	}
}

func TestDevicesImportAndExportLargeLists(t *testing.T) {
	environ := devEnv(t)
	run := testsecret.Hostname()
	var b strings.Builder
	const n = 2500 // more than a page of 1,000
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "%s-%05d,SN%s%05d\n", run, i, run, i)
	}
	file := filepath.Join(t.TempDir(), "big.csv")
	os.WriteFile(file, []byte(b.String()), 0o600)
	if r := runCLI(t, "", environ, "devices", "import", file); r.code != 0 || !strings.Contains(r.out, fmt.Sprintf("added %d", n)) {
		t.Fatalf("import: %+v", r)
	}
	exp := runCLI(t, "", environ, "devices", "export")
	if exp.out != b.String() {
		t.Errorf("export of %d devices does not match the file (len %d vs %d)", n, len(exp.out), b.Len())
	}
	if r := runCLI(t, "", environ, "devices", "list", "-n", "1500"); strings.Count(r.out, "\n") != 1501 {
		t.Errorf("list -n 1500 printed %d lines", strings.Count(r.out, "\n"))
	}
}

func TestServeDeviceListSelection(t *testing.T) {
	dir := t.TempDir()
	devices := filepath.Join(dir, "devices.csv")
	os.WriteFile(devices, []byte("ABC,SN1\n"), 0o600)
	base := map[string]string{"DTW_DB": filepath.Join(dir, "s.db"), "DTW_SIGNING_SECRETS": "c2VjcmV0"}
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
		"neither":                  {with(), nil, "allowlist is required"},
		"both, by flags":           {with(), []string{"-devices", devices, "-devices-from-store"}, "choose one"},
		"both, by environment":     {with("DTW_DEVICES", devices, "DTW_DEVICES_FROM_STORE", "true"), nil, "choose one"},
		"file in env, store flag":  {with("DTW_DEVICES", devices), []string{"-devices-from-store"}, "choose one"},
		"cache needs the store":    {with("DTW_DEVICES", devices), []string{"-device-cache", "30s"}, "only applies with -devices-from-store"},
		"cache from env, no store": {with("DTW_DEVICES", devices, "DTW_DEVICE_CACHE", "30s"), nil, "only applies"},
		"cache too long":           {with("DTW_DEVICES_FROM_STORE", "1"), []string{"-device-cache", "2h"}, "device cache time"},
		"cache negative":           {with("DTW_DEVICES_FROM_STORE", "1"), []string{"-device-cache", "-5s"}, "device cache time"},
		"bad bool in env":          {with("DTW_DEVICES_FROM_STORE", "perhaps"), nil, "must be true or false"},
		"bad duration in env":      {with("DTW_DEVICES_FROM_STORE", "1", "DTW_DEVICE_CACHE", "soon"), nil, "must be a duration"},
	} {
		r := runCLI(t, "", tc.env, append(append([]string{}, serve...), tc.args...)...)
		if r.code == 0 || !strings.Contains(r.errOut, tc.want) {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

// serve -devices-from-store starts, answers /healthz, warns when the list is empty
// and reads devices from the datastore (not a file).
func TestServeFromStoreStarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("serve is stopped with SIGTERM")
	}
	db := filepath.Join(t.TempDir(), "s.db")
	addr := "127.0.0.1:" + freePort(t)
	environ := map[string]string{"DTW_DB": db, "DTW_SIGNING_SECRETS": "c2VjcmV0", "DTW_DEVICES_FROM_STORE": "true", "DTW_DEVICE_CACHE": "20s"}

	var out, errOut safeBuf
	done := make(chan int, 1)
	go func() {
		done <- run([]string{"serve", "-insecure-http", "-enroll-provisioner", "e", "-listen", addr},
			env{stdout: &out, stderr: &errOut, stdin: strings.NewReader(""), getenv: func(k string) string { return environ[k] }})
	}()
	var up bool
	for i := 0; i < 100 && !up; i++ {
		if resp, err := http.Get("http://" + addr + "/healthz"); err == nil {
			resp.Body.Close()
			up = resp.StatusCode == 200
		} else {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if !up {
		t.Fatalf("server did not come up: %s", errOut.String())
	}
	logs := errOut.String()
	if !strings.Contains(logs, "device list in the datastore is empty") || !strings.Contains(logs, "devices=datastore") || !strings.Contains(logs, "device-cache=20s") {
		t.Errorf("startup log: %s", logs)
	}
	self, _ := os.FindProcess(os.Getpid())
	self.Signal(syscall.SIGTERM) // serve shuts down gracefully on it
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit code %d: %s", code, errOut.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("server did not shut down")
	}
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if n, _ := st.CountDevices(context.Background()); n != 0 {
		t.Errorf("serve wrote %d devices", n)
	}
}

// safeBuf is a bytes.Buffer that the server goroutine and the test can both use.
type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *safeBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}
