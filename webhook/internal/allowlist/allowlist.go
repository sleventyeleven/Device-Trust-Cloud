// Package allowlist is the set of devices that may enroll, and the serial number
// of each, read from a plain text file (for example a Kubernetes ConfigMap
// mounted into the sidecar, or a file next to the binary). One device per line:
//
//	HOSTNAME,SERIAL[,note]
//
// Blank lines and lines starting with '#' are ignored. Hostnames and serial
// numbers are matched case-insensitively and must each be unique. The file is
// re-read whenever it changes on disk, so editing the ConfigMap takes effect
// without a restart.
package allowlist

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/challenge"
)

// Device is one allowlist entry, with Hostname and Serial in normalised form.
type Device struct {
	Hostname string
	Serial   string
	Note     string
}

// List is a reloading device allowlist.
type List struct {
	path string

	mu      sync.Mutex
	mtime   time.Time
	size    int64
	devices map[string]Device // by normalised hostname
}

// Load reads the file and returns a List, or an error if it cannot be read or
// has an invalid line.
func Load(path string) (*List, error) {
	l := &List{path: path}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.load(); err != nil {
		return nil, err
	}
	return l, nil
}

// Len returns the number of devices currently in the list.
func (l *List) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.devices)
}

// Lookup returns the device with the given hostname. It picks up changes to the
// file first; if the file has become unreadable or invalid it returns an error
// rather than a stale answer.
func (l *List) Lookup(hostname string) (Device, bool, error) {
	norm, err := challenge.NormalizeSerial(hostname)
	if err != nil {
		return Device{}, false, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.refresh(); err != nil {
		return Device{}, false, err
	}
	d, ok := l.devices[norm]
	return d, ok, nil
}

func (l *List) refresh() error {
	fi, err := os.Stat(l.path)
	if err != nil {
		return err
	}
	if fi.ModTime().Equal(l.mtime) && fi.Size() == l.size {
		return nil
	}
	return l.load()
}

func (l *List) load() error {
	f, err := os.Open(l.path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}

	list, err := Parse(f, l.path)
	if err != nil {
		return err
	}
	devices := make(map[string]Device, len(list))
	for _, d := range list {
		devices[d.Hostname] = d
	}
	l.devices, l.mtime, l.size = devices, fi.ModTime(), fi.Size()
	return nil
}

// NewDevice returns the device with hostname, serial and note in normalised
// form: the hostname and serial as challenge.NormalizeSerial makes them, the note
// trimmed. It is the one place a device's fields are checked, so every way of
// supplying a device (the file, a datastore import, the command line) agrees on
// what is acceptable.
func NewDevice(hostname, serial, note string) (Device, error) {
	host, err := challenge.NormalizeSerial(hostname)
	if err != nil {
		return Device{}, fmt.Errorf("hostname: %w", err)
	}
	ser, err := challenge.NormalizeSerial(serial)
	if err != nil {
		return Device{}, fmt.Errorf("serial: %w", err)
	}
	return Device{Hostname: host, Serial: ser, Note: strings.TrimSpace(note)}, nil
}

// ParseLine parses one line of the file format, HOSTNAME,SERIAL[,note]. Blank
// lines and '#' comments report blank. Errors do not name the line; Parse adds
// that.
func ParseLine(raw string) (d Device, blank bool, err error) {
	line := strings.TrimSpace(strings.TrimPrefix(raw, string(rune(0xFEFF))))
	if line == "" || strings.HasPrefix(line, "#") {
		return Device{}, true, nil
	}
	cols := strings.SplitN(line, ",", 3)
	if len(cols) < 2 {
		return Device{}, false, errExpectedColumns
	}
	note := ""
	if len(cols) == 3 {
		note = cols[2]
	}
	d, err = NewDevice(cols[0], cols[1], note)
	return d, false, err
}

var errExpectedColumns = fmt.Errorf("expected HOSTNAME,SERIAL[,note]")

// Parse reads a device list in the file format and returns its devices in file
// order. name is only used in error messages, which name the offending line. It
// enforces what the allowlist promises: each hostname appears once, and no two
// hosts share a serial number (they could answer for each other's challenge).
func Parse(r io.Reader, name string) ([]Device, error) {
	var out []Device
	hosts := map[string]bool{}
	serials := map[string]string{} // serial -> hostname that has it
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		d, blank, err := ParseLine(sc.Text())
		if blank {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %w", name, n, err)
		}
		if hosts[d.Hostname] {
			return nil, fmt.Errorf("%s line %d: hostname %s appears more than once", name, n, d.Hostname)
		}
		if other, dup := serials[d.Serial]; dup {
			return nil, fmt.Errorf("%s line %d: serial %s is already used by %s", name, n, d.Serial, other)
		}
		out = append(out, d)
		hosts[d.Hostname], serials[d.Serial] = true, d.Hostname
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
