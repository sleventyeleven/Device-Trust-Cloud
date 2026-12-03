package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// A list over the 64 MiB the import reads must be refused, not silently cut where the limit falls: with -prune, the
// devices after the cut would be removed from the datastore, and the line cut in half would be taken for a real device.
func TestDevicesImportRefusesAFileOverTheLimit(t *testing.T) {
	environ := devEnv(t)
	note := strings.Repeat("n", 400)
	var b strings.Builder
	for i := 0; b.Len() <= 64<<20+4096; i++ {
		fmt.Fprintf(&b, "H%07d,S%07d,%s\n", i, i, note)
	}
	r := runCLI(t, b.String(), environ, "devices", "import", "-")
	if r.code == 0 {
		t.Fatalf("a list over the limit was imported: exit 0, %q", firstLine(r.out))
	}
	if !strings.Contains(r.errOut, "larger than") {
		t.Errorf("the error does not say why: %q", r.errOut)
	}
	if r := runCLI(t, "", environ, "devices", "count"); strings.TrimSpace(r.out) != "0" {
		t.Errorf("the refused import still wrote devices: %q", r.out)
	}
}

// Exactly at the limit is fine.
func TestDevicesImportAcceptsAFileAtTheLimit(t *testing.T) {
	environ := map[string]string{"DTW_DB": filepath.Join(t.TempDir(), "d.db")}
	line := "HOST-1,SERIAL-1,"
	pad := strings.Repeat("x", 64<<20-len(line)-1)
	in := line + pad + "\n"
	if len(in) != 64<<20 {
		t.Fatalf("test input is %d bytes", len(in))
	}
	// A note over 512 bytes is refused for its own reason, so this only checks the size gate does not fire.
	r := runCLI(t, in, environ, "devices", "import", "-")
	if strings.Contains(r.errOut, "larger than") {
		t.Errorf("a file of exactly the limit was refused as too large: %q", r.errOut)
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
