package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
)

var (
	_ Devices     = (*SQLite)(nil)
	_ diffApplier = (*SQLite)(nil)
)

func isSerialConflict(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: devices.serial")
}

// PutDevice adds the device or replaces the record for its hostname.
func (s *SQLite) PutDevice(ctx context.Context, d allowlist.Device) error {
	d, err := PrepareDevice(d)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO devices (host, serial, note) VALUES (?, ?, ?)
		 ON CONFLICT(host) DO UPDATE SET serial = excluded.serial, note = excluded.note`,
		d.Hostname, d.Serial, d.Note)
	if isSerialConflict(err) {
		return ErrSerialInUse
	}
	return err
}

// GetDevice returns the device with the hostname.
func (s *SQLite) GetDevice(ctx context.Context, hostname string) (allowlist.Device, bool, error) {
	host, ok := normHost(hostname)
	if !ok {
		return allowlist.Device{}, false, nil
	}
	d := allowlist.Device{Hostname: host}
	err := s.db.QueryRowContext(ctx, `SELECT serial, note FROM devices WHERE host = ?`, host).Scan(&d.Serial, &d.Note)
	if errors.Is(err, sql.ErrNoRows) {
		return allowlist.Device{}, false, nil
	}
	if err != nil {
		return allowlist.Device{}, false, err
	}
	return d, true, nil
}

// DeleteDevice removes a host's record and reports whether there was one.
func (s *SQLite) DeleteDevice(ctx context.Context, hostname string) (bool, error) {
	host, ok := normHost(hostname)
	if !ok {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM devices WHERE host = ?`, host)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListDevices returns up to limit devices ordered by hostname, after the hostname given.
func (s *SQLite) ListDevices(ctx context.Context, after string, limit int) ([]allowlist.Device, error) {
	if limit <= 0 {
		limit = -1 // no limit
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT host, serial, note FROM devices WHERE host > ? ORDER BY host LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []allowlist.Device
	for rows.Next() {
		var d allowlist.Device
		if err := rows.Scan(&d.Hostname, &d.Serial, &d.Note); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// CountDevices returns how many devices there are.
func (s *SQLite) CountDevices(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM devices`).Scan(&n)
	return n, err
}

// applyDeviceDiff applies an import in one transaction: everything or nothing.
// Records whose serial is changing are deleted first, so hosts may swap serials.
func (s *SQLite) applyDeviceDiff(ctx context.Context, diff DeviceDiff) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	del := func(host string) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM devices WHERE host = ?`, host)
		return err
	}
	for _, d := range diff.Remove {
		if err := del(d.Hostname); err != nil {
			return err
		}
	}
	for _, c := range diff.Change {
		if err := del(c.Old.Hostname); err != nil {
			return err
		}
	}
	put := func(d allowlist.Device) error {
		d, err := PrepareDevice(d)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO devices (host, serial, note) VALUES (?, ?, ?)`, d.Hostname, d.Serial, d.Note)
		if isSerialConflict(err) {
			return ErrSerialInUse
		}
		return err
	}
	for _, d := range diff.Add {
		if err := put(d); err != nil {
			return err
		}
	}
	for _, c := range diff.Change {
		if err := put(c.New); err != nil {
			return err
		}
	}
	return tx.Commit()
}
