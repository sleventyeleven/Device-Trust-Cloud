package store

import (
	"context"
	"errors"
	"strings"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
)

// Device records are documents in two collections:
//
//	<prefix>_devices     one per host: host, serial, note
//	<prefix>_devserials  one per serial number: host (makes the serial unique)
//
// The hot path, GetDevice, is one document get by ID. Listing orders by the "host"
// field, which Firestore indexes by itself, so no composite index is needed.

var _ Devices = (*Firestore)(nil)

// devDocID is the document ID for a hostname or serial number. Document IDs may
// not be "." or "..", nor look like "__name__", and may not contain "/"; hostnames
// and serials can be any printable ASCII, so those are escaped.
func devDocID(v string) string {
	id := docID(v)
	if id == "." || id == ".." || (len(id) >= 4 && strings.HasPrefix(id, "__") && strings.HasSuffix(id, "__")) {
		return "%" + strings.ToUpper(hex2(id[0])) + id[1:]
	}
	return id
}

func hex2(b byte) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[b>>4], digits[b&15]})
}

func deviceFromDoc(m map[string]any) allowlist.Device {
	var d allowlist.Device
	d.Hostname, _ = m["host"].(string)
	d.Serial, _ = m["serial"].(string)
	d.Note, _ = m["note"].(string)
	return d
}

// GetDevice returns the device with the hostname: one document get.
func (s *Firestore) GetDevice(ctx context.Context, hostname string) (allowlist.Device, bool, error) {
	host, ok := normHost(hostname)
	if !ok {
		return allowlist.Device{}, false, nil
	}
	snap, err := s.col("devices").Doc(devDocID(host)).Get(ctx)
	if notFound(err) {
		return allowlist.Device{}, false, nil
	}
	if err != nil {
		return allowlist.Device{}, false, err
	}
	return deviceFromDoc(snap.Data()), true, nil
}

// PutDevice adds the device or replaces the record for its hostname.
func (s *Firestore) PutDevice(ctx context.Context, d allowlist.Device) error {
	d, err := PrepareDevice(d)
	if err != nil {
		return err
	}
	return s.c.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		devRef := s.col("devices").Doc(devDocID(d.Hostname))
		serRef := s.col("devserials").Doc(devDocID(d.Serial))
		oldSerial := ""
		switch snap, err := tx.Get(devRef); {
		case err == nil:
			oldSerial = deviceFromDoc(snap.Data()).Serial
		case !notFound(err):
			return err
		}
		switch snap, err := tx.Get(serRef); {
		case err == nil:
			if owner, _ := snap.Data()["host"].(string); owner != d.Hostname {
				return ErrSerialInUse
			}
		case !notFound(err):
			return err
		}
		if oldSerial != "" && oldSerial != d.Serial {
			if err := tx.Delete(s.col("devserials").Doc(devDocID(oldSerial))); err != nil {
				return err
			}
		}
		if err := tx.Set(devRef, map[string]any{"host": d.Hostname, "serial": d.Serial, "note": d.Note}); err != nil {
			return err
		}
		return tx.Set(serRef, map[string]any{"host": d.Hostname})
	})
}

// DeleteDevice removes a host's record and reports whether there was one.
func (s *Firestore) DeleteDevice(ctx context.Context, hostname string) (bool, error) {
	host, ok := normHost(hostname)
	if !ok {
		return false, nil
	}
	var had bool
	err := s.c.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		had = false
		ref := s.col("devices").Doc(devDocID(host))
		snap, err := tx.Get(ref)
		if notFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		had = true
		if serial := deviceFromDoc(snap.Data()).Serial; serial != "" {
			if err := tx.Delete(s.col("devserials").Doc(devDocID(serial))); err != nil {
				return err
			}
		}
		return tx.Delete(ref)
	})
	return had && err == nil, err
}

// ListDevices returns up to limit devices ordered by hostname, after the hostname given.
func (s *Firestore) ListDevices(ctx context.Context, after string, limit int) ([]allowlist.Device, error) {
	q := s.col("devices").OrderBy("host", firestore.Asc)
	if after != "" {
		q = q.StartAfter(after)
	}
	if limit > 0 {
		q = q.Limit(limit)
	}
	it := q.Documents(ctx)
	defer it.Stop()
	var out []allowlist.Device
	for {
		d, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, deviceFromDoc(d.Data()))
	}
}

// CountDevices returns how many devices there are, with Firestore's count
// aggregation (billed as one read per 1,000 documents, and nothing is downloaded).
func (s *Firestore) CountDevices(ctx context.Context) (int64, error) {
	res, err := s.col("devices").NewAggregationQuery().WithCount("n").Get(ctx)
	if err != nil {
		return 0, err
	}
	switch v := res["n"].(type) {
	case interface{ GetIntegerValue() int64 }:
		return v.GetIntegerValue(), nil
	case int64:
		return v, nil
	}
	return 0, errors.New("firestore returned no count")
}
