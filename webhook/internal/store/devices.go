package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/challenge"
)

// The device list. By default the devices that may enroll are read from a file
// (package allowlist). The same list can instead live in the datastore, next to
// the phrases and pins, which is what these methods are for. It keeps what the
// file promises: hostnames and serial numbers are normalised the way
// challenge.NormalizeSerial does, each hostname has one record, no two records
// share a serial number, and a record may carry a note.
//
// Looking a device up is a read by key (a document get, a GetItem, an indexed
// SELECT), never a scan or a list, so it costs the same with ten devices or a
// hundred thousand. Listing is for the admin commands only.

var (
	// ErrSerialInUse is returned by PutDevice when another host has the serial.
	ErrSerialInUse = errors.New("serial number already belongs to another device")
	// ErrBadNote is returned for a note that cannot be stored.
	ErrBadNote = errors.New("invalid note")
)

// MaxNoteLen bounds a device's note, in bytes. The file format has no limit; a
// datastore record does, and a note is a label, not a document.
const MaxNoteLen = 512

// Devices is the device list in the datastore. Every Store implements it.
type Devices interface {
	// PutDevice adds the device, or replaces the record for its hostname. It
	// fails with ErrSerialInUse if another host already has the serial number,
	// and changes nothing in that case.
	PutDevice(ctx context.Context, d allowlist.Device) error
	// GetDevice returns the device with the hostname, and whether there is one.
	// It is the lookup the server makes on every request: one read by key.
	GetDevice(ctx context.Context, hostname string) (allowlist.Device, bool, error)
	// DeleteDevice removes a host's record and reports whether there was one.
	DeleteDevice(ctx context.Context, hostname string) (bool, error)
	// ListDevices returns up to limit devices ordered by hostname, starting after
	// the hostname given ("" starts at the beginning). It is for the admin
	// commands; use AllDevices to read the lot.
	ListDevices(ctx context.Context, after string, limit int) ([]allowlist.Device, error)
	// CountDevices returns how many devices there are.
	CountDevices(ctx context.Context) (int64, error)
}

// PrepareDevice returns d in the form the store keeps, or says why it cannot be
// stored: the hostname and serial as allowlist.NewDevice normalises them, and a
// note without line breaks or other control characters, at most MaxNoteLen bytes.
func PrepareDevice(d allowlist.Device) (allowlist.Device, error) {
	out, err := allowlist.NewDevice(d.Hostname, d.Serial, d.Note)
	if err != nil {
		return allowlist.Device{}, err
	}
	// The file format splits on commas and treats a leading # as a comment, so a
	// record containing them could not be exported and imported back.
	if strings.Contains(out.Hostname, ",") || strings.Contains(out.Serial, ",") || strings.HasPrefix(out.Hostname, "#") {
		return allowlist.Device{}, errors.New("a hostname or serial number may not contain a comma, and a hostname may not start with #")
	}
	if len(out.Note) > MaxNoteLen {
		return allowlist.Device{}, fmt.Errorf("%w: longer than %d bytes", ErrBadNote, MaxNoteLen)
	}
	for _, r := range out.Note {
		if r != '\t' && (unicode.IsControl(r) || r == 0xFFFD) {
			return allowlist.Device{}, fmt.Errorf("%w: contains a control or invalid character", ErrBadNote)
		}
	}
	return out, nil
}

// normHost normalises a hostname for a lookup. ok is false for a string that can
// never be a device's hostname.
func normHost(hostname string) (string, bool) {
	h, err := challenge.NormalizeSerial(hostname)
	return h, err == nil
}

const listPage = 1000

// AllDevices reads the whole list, a page at a time, ordered by hostname.
func AllDevices(ctx context.Context, d Devices) ([]allowlist.Device, error) {
	var out []allowlist.Device
	after := ""
	for {
		page, err := d.ListDevices(ctx, after, listPage)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < listPage {
			return out, nil
		}
		after = page[len(page)-1].Hostname
	}
}

// DeviceChange is a device whose serial number or note differs from the list.
type DeviceChange struct {
	Old, New allowlist.Device
}

// DeviceDiff is what importing a list would do to the stored one.
type DeviceDiff struct {
	Add       []allowlist.Device
	Change    []DeviceChange
	Remove    []allowlist.Device // only with prune
	Unchanged int
}

// Writes is how many records the import has to write or delete.
func (d DeviceDiff) Writes() int { return len(d.Add) + len(d.Change) + len(d.Remove) }

// DiffDevices compares the stored devices with the list to import. Records not
// in the list are kept unless prune is set. Both slices must be normalised, and
// the list must hold each hostname and serial once (allowlist.Parse checks that).
// It fails if the result would give one serial to two hosts, which can happen when
// a record that stays has the serial a listed host is to take.
func DiffDevices(existing, desired []allowlist.Device, prune bool) (DeviceDiff, error) {
	have := make(map[string]allowlist.Device, len(existing))
	for _, d := range existing {
		have[d.Hostname] = d
	}
	want := make(map[string]bool, len(desired))
	var diff DeviceDiff
	for _, d := range desired {
		want[d.Hostname] = true
		switch old, ok := have[d.Hostname]; {
		case !ok:
			diff.Add = append(diff.Add, d)
		case old == d:
			diff.Unchanged++
		default:
			diff.Change = append(diff.Change, DeviceChange{Old: old, New: d})
		}
	}
	for _, d := range existing {
		if !want[d.Hostname] && prune {
			diff.Remove = append(diff.Remove, d)
		}
	}

	// The serials the list will leave on the hosts it does not mention.
	keptSerial := map[string]string{}
	if !prune {
		for _, d := range existing {
			if !want[d.Hostname] {
				keptSerial[d.Serial] = d.Hostname
			}
		}
	}
	var clashes []string
	for _, d := range desired {
		if other, ok := keptSerial[d.Serial]; ok {
			clashes = append(clashes, fmt.Sprintf("%s wants serial %s, which %s still has", d.Hostname, d.Serial, other))
		}
	}
	if len(clashes) > 0 {
		sort.Strings(clashes)
		more := ""
		if len(clashes) > 5 {
			more = fmt.Sprintf(" (and %d more)", len(clashes)-5)
			clashes = clashes[:5]
		}
		return DeviceDiff{}, fmt.Errorf("%w: %s%s; remove the other host or import with -prune", ErrSerialInUse, strings.Join(clashes, "; "), more)
	}
	return diff, nil
}

// ImportOptions controls ImportDevices.
type ImportOptions struct {
	// Prune also removes stored devices that are not in the list.
	Prune bool
	// DryRun works out the diff and writes nothing.
	DryRun bool
}

// diffApplier is implemented by a store that can apply a whole diff at once (in
// one transaction), which is faster and never leaves a half-applied import.
type diffApplier interface {
	applyDeviceDiff(ctx context.Context, diff DeviceDiff) error
}

// importWorkers is how many records are written at once. Each write is its own
// transaction, so concurrent imports and admin edits cannot break the list's
// invariants; this only decides how fast a large first import goes.
const importWorkers = 16

// ImportDevices makes the stored list match devices (which must be normalised
// and unique, as allowlist.Parse returns them): it adds the new ones, updates
// the changed ones, and with Prune removes the rest, writing only records that
// differ. It returns the diff it found; with DryRun nothing is written.
//
// A host whose serial number is taken by a host that is also changing is retried
// after the other write lands; if hosts are swapping serial numbers, those hosts
// are briefly absent from the list while the import runs.
func ImportDevices(ctx context.Context, d Devices, devices []allowlist.Device, opt ImportOptions) (DeviceDiff, error) {
	existing, err := AllDevices(ctx, d)
	if err != nil {
		return DeviceDiff{}, err
	}
	diff, err := DiffDevices(existing, devices, opt.Prune)
	if err != nil || opt.DryRun || diff.Writes() == 0 {
		return diff, err
	}
	if a, ok := d.(diffApplier); ok {
		return diff, a.applyDeviceDiff(ctx, diff)
	}

	// Removals first, so a serial number moving from a removed host to a new one is free.
	if err := runParallel(ctx, len(diff.Remove), func(i int) error {
		_, err := d.DeleteDevice(ctx, diff.Remove[i].Hostname)
		return err
	}); err != nil {
		return diff, err
	}

	pending := append([]allowlist.Device(nil), diff.Add...)
	for _, c := range diff.Change {
		pending = append(pending, c.New)
	}
	released := false
	for len(pending) > 0 {
		var mu sync.Mutex
		var blocked []allowlist.Device
		if err := runParallel(ctx, len(pending), func(i int) error {
			switch err := d.PutDevice(ctx, pending[i]); {
			case err == nil:
				return nil
			case errors.Is(err, ErrSerialInUse):
				mu.Lock()
				blocked = append(blocked, pending[i])
				mu.Unlock()
				return nil
			default:
				return err
			}
		}); err != nil {
			return diff, err
		}
		if len(blocked) == len(pending) { // no progress: hosts are swapping serials
			if released {
				return diff, fmt.Errorf("%w: could not place %d device(s), another writer is changing the list", ErrSerialInUse, len(blocked))
			}
			released = true
			// Take the stuck hosts out of the way; each is then put back under its new serial.
			for _, b := range blocked {
				if _, err := d.DeleteDevice(ctx, b.Hostname); err != nil {
					return diff, err
				}
			}
		}
		sort.Slice(blocked, func(i, j int) bool { return blocked[i].Hostname < blocked[j].Hostname })
		pending = blocked
	}
	return diff, nil
}

// runParallel calls fn(0..n-1) on importWorkers goroutines and returns the first
// error, after which no further calls start.
func runParallel(ctx context.Context, n int, fn func(i int) error) error {
	if n == 0 {
		return nil
	}
	parent := ctx
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	idx := make(chan int)
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	for w := 0; w < importWorkers && w < n; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				if err := fn(i); err != nil {
					once.Do(func() { first = err; cancel() })
					return
				}
			}
		}()
	}
feed:
	for i := 0; i < n; i++ {
		select {
		case idx <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(idx)
	wg.Wait()
	if first == nil {
		first = parent.Err()
	}
	return first
}
