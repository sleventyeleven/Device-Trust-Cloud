// Package devicelist is the allowlist when the devices live in the datastore
// instead of a file. It implements the same Lookup the server asks of an
// allowlist file (server.Allowlist), with one read by key per call, optionally
// remembered for a short time.
//
// A failed read is an error, never "not listed": the server answers 500 and
// step-ca refuses the request, so a datastore outage fails closed.
package devicelist

import (
	"context"
	"sync"
	"time"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/challenge"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/store"
)

// Source is the part of the datastore the list reads: one device by hostname.
type Source interface {
	GetDevice(ctx context.Context, hostname string) (allowlist.Device, bool, error)
}

var _ Source = store.Devices(nil)

const (
	// DefaultTimeout bounds one read. step-ca gives a webhook call 10 seconds in
	// all, so a read that has not answered by then is an error to retry, not a wait.
	DefaultTimeout = 5 * time.Second

	// MaxCacheTTL is the longest the cache may be told to remember a device. The
	// cache delays the effect of removing a device by up to this long, so it is
	// kept to minutes.
	MaxCacheTTL = 10 * time.Minute

	// maxCached bounds the memory the cache can take. A full cache drops what has
	// expired and, if that is not enough, everything.
	maxCached = 50_000
)

// Options configures a List. The zero value reads the datastore on every call.
type Options struct {
	// CacheTTL, if positive, remembers a device that is on the list for that long.
	// Removing a device (or changing its serial number) from the datastore then
	// takes up to CacheTTL to reach a server that has it cached. Devices that are
	// not on the list are never remembered, so adding one takes effect at once.
	CacheTTL time.Duration
	// Timeout bounds each datastore read; DefaultTimeout if zero.
	Timeout time.Duration
	// Now is the clock; time.Now if nil.
	Now func() time.Time
}

// List answers allowlist lookups from the datastore.
type List struct {
	src     Source
	timeout time.Duration
	ttl     time.Duration
	now     func() time.Time

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	dev     allowlist.Device
	expires time.Time
}

// New returns a List reading from src. It fails if the cache TTL is negative or
// longer than MaxCacheTTL.
func New(src Source, opt Options) (*List, error) {
	if opt.CacheTTL < 0 || opt.CacheTTL > MaxCacheTTL {
		return nil, &TTLError{opt.CacheTTL}
	}
	l := &List{src: src, timeout: opt.Timeout, ttl: opt.CacheTTL, now: opt.Now}
	if l.timeout <= 0 {
		l.timeout = DefaultTimeout
	}
	if l.now == nil {
		l.now = time.Now
	}
	if l.ttl > 0 {
		l.cache = map[string]cached{}
	}
	return l, nil
}

// TTLError is the error New returns for a cache TTL it will not accept.
type TTLError struct{ TTL time.Duration }

func (e *TTLError) Error() string {
	return "the device cache time must be between 0 and " + MaxCacheTTL.String() + ", not " + e.TTL.String() +
		": a cached device stays allowed for that long after it is removed"
}

func normalize(hostname string) (string, bool) {
	h, err := challenge.NormalizeSerial(hostname)
	return h, err == nil
}

// Lookup returns the device with the given hostname.
func (l *List) Lookup(hostname string) (allowlist.Device, bool, error) {
	// Normalise first, so the cache is keyed the way the datastore is and a
	// hostname that can never match costs no read.
	norm, ok := normalize(hostname)
	if !ok {
		return allowlist.Device{}, false, nil
	}
	if l.ttl > 0 {
		if d, ok := l.cached(norm); ok {
			return d, true, nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), l.timeout)
	defer cancel()
	d, found, err := l.src.GetDevice(ctx, norm)
	if err != nil || !found {
		return allowlist.Device{}, false, err
	}
	if l.ttl > 0 {
		l.remember(norm, d)
	}
	return d, true, nil
}

func (l *List) cached(host string) (allowlist.Device, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c, ok := l.cache[host]
	if !ok {
		return allowlist.Device{}, false
	}
	if !l.now().Before(c.expires) {
		delete(l.cache, host)
		return allowlist.Device{}, false
	}
	return c.dev, true
}

func (l *List) remember(host string, d allowlist.Device) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.cache) >= maxCached {
		for k, c := range l.cache {
			if !now.Before(c.expires) {
				delete(l.cache, k)
			}
		}
		if len(l.cache) >= maxCached {
			l.cache = map[string]cached{}
		}
	}
	l.cache[host] = cached{dev: d, expires: now.Add(l.ttl)}
}
