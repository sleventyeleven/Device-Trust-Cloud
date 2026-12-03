package devicelist

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/store"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/testsecret"
)

// fakeSource is a datastore that can be changed and broken, and counts its reads.
type fakeSource struct {
	mu      sync.Mutex
	devices map[string]allowlist.Device
	err     error
	block   chan struct{} // if set, reads wait on it (or their context)
	reads   atomic.Int64
}

func newFake(ds ...allowlist.Device) *fakeSource {
	f := &fakeSource{devices: map[string]allowlist.Device{}}
	for _, d := range ds {
		f.devices[d.Hostname] = d
	}
	return f
}

func (f *fakeSource) GetDevice(ctx context.Context, host string) (allowlist.Device, bool, error) {
	f.reads.Add(1)
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return allowlist.Device{}, false, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return allowlist.Device{}, false, f.err
	}
	d, ok := f.devices[host]
	return d, ok, nil
}

func (f *fakeSource) set(d allowlist.Device) { f.mu.Lock(); f.devices[d.Hostname] = d; f.mu.Unlock() }
func (f *fakeSource) remove(h string)        { f.mu.Lock(); delete(f.devices, h); f.mu.Unlock() }
func (f *fakeSource) fail(err error)         { f.mu.Lock(); f.err = err; f.mu.Unlock() }

func newDevice() allowlist.Device {
	return allowlist.Device{Hostname: testsecret.Hostname(), Serial: testsecret.Serial(), Note: "note"}
}

func TestLookupReadsTheSourceEveryTimeByDefault(t *testing.T) {
	d := newDevice()
	src := newFake(d)
	l, err := New(src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		got, ok, err := l.Lookup(" " + strings.ToLower(d.Hostname) + "\r\n")
		if err != nil || !ok || got != d {
			t.Fatalf("Lookup = %+v, %v, %v", got, ok, err)
		}
	}
	if src.reads.Load() != 3 {
		t.Errorf("%d reads for 3 lookups; want 3 (no cache by default)", src.reads.Load())
	}
	// Removal is seen at once.
	src.remove(d.Hostname)
	if _, ok, err := l.Lookup(d.Hostname); ok || err != nil {
		t.Errorf("a removed device was still found: %v, %v", ok, err)
	}
}

func TestLookupRefusesWhatCannotBeAHostnameWithoutReading(t *testing.T) {
	src := newFake()
	l, _ := New(src, Options{})
	for _, h := range []string{"", "  ", "bad\x01", strings.Repeat("A", 65), "ünï"} {
		if _, ok, err := l.Lookup(h); ok || err != nil {
			t.Errorf("Lookup(%q) = %v, %v; want not found", h, ok, err)
		}
	}
	if src.reads.Load() != 0 {
		t.Errorf("%d reads for hostnames that cannot match", src.reads.Load())
	}
}

func TestStoreErrorsFailClosed(t *testing.T) {
	d := newDevice()
	boom := errors.New("datastore unavailable")
	for _, ttl := range []time.Duration{0, time.Minute} {
		t.Run(fmt.Sprint("cache=", ttl), func(t *testing.T) {
			src := newFake(d)
			now := time.Now()
			l, _ := New(src, Options{CacheTTL: ttl, Now: func() time.Time { return now }})
			if _, ok, err := l.Lookup(d.Hostname); !ok || err != nil {
				t.Fatalf("setup: %v %v", ok, err)
			}
			src.fail(boom)
			now = now.Add(2 * time.Minute) // past any cached entry
			got, ok, err := l.Lookup(d.Hostname)
			if !errors.Is(err, boom) || ok || got != (allowlist.Device{}) {
				t.Errorf("Lookup during an outage = %+v, %v, %v; want the error and no device", got, ok, err)
			}
		})
	}
}

func TestSlowSourceTimesOut(t *testing.T) {
	src := newFake(newDevice())
	src.block = make(chan struct{})
	defer close(src.block)
	l, _ := New(src, Options{Timeout: 30 * time.Millisecond})
	start := time.Now()
	_, ok, err := l.Lookup("any")
	if err == nil || ok {
		t.Errorf("a read that never answers should be an error, got %v, %v", ok, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("took %v", time.Since(start))
	}
}

func TestCache(t *testing.T) {
	d := newDevice()
	src := newFake(d)
	now := time.Now()
	l, err := New(src, Options{CacheTTL: time.Minute, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(h string) bool {
		t.Helper()
		_, ok, err := l.Lookup(h)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	if !lookup(d.Hostname) || !lookup(strings.ToLower(d.Hostname)) || !lookup(d.Hostname) {
		t.Fatal("device not found")
	}
	if src.reads.Load() != 1 {
		t.Errorf("%d reads for 3 lookups within the cache time; want 1", src.reads.Load())
	}

	// The cost of the cache: a removed device stays allowed until its entry expires.
	src.remove(d.Hostname)
	now = now.Add(59 * time.Second)
	if !lookup(d.Hostname) {
		t.Error("expected the cached entry to still answer (that is the documented delay)")
	}
	now = now.Add(2 * time.Second)
	if lookup(d.Hostname) {
		t.Error("a removed device is still allowed after the cache time")
	}

	// A device that is not listed is never remembered, so adding one works at once.
	other := newDevice()
	if lookup(other.Hostname) {
		t.Fatal("unlisted device found")
	}
	src.set(other)
	if !lookup(other.Hostname) {
		t.Error("a newly added device was not found straight away")
	}
	// A changed serial number is also only picked up after the cache time.
	changed := other
	changed.Serial = testsecret.Serial()
	src.set(changed)
	if got, _, _ := l.Lookup(other.Hostname); got.Serial != other.Serial {
		t.Errorf("serial changed early: %+v", got)
	}
	now = now.Add(2 * time.Minute)
	if got, _, _ := l.Lookup(other.Hostname); got.Serial != changed.Serial {
		t.Errorf("serial change not picked up after the cache time: %+v", got)
	}
}

func TestCacheIsBounded(t *testing.T) {
	src := newFake()
	l, err := New(src, Options{CacheTTL: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxCached+10; i++ {
		l.remember(fmt.Sprint("H", i), allowlist.Device{Hostname: fmt.Sprint("H", i)})
	}
	if n := len(l.cache); n > maxCached {
		t.Errorf("cache grew to %d entries, limit %d", n, maxCached)
	}
}

func TestCacheTimeLimits(t *testing.T) {
	src := newFake()
	for _, bad := range []time.Duration{-time.Second, MaxCacheTTL + time.Second, 24 * time.Hour} {
		if _, err := New(src, Options{CacheTTL: bad}); err == nil || !strings.Contains(err.Error(), "device cache") {
			t.Errorf("CacheTTL %v accepted: %v", bad, err)
		}
	}
	for _, ok := range []time.Duration{0, time.Second, MaxCacheTTL} {
		if _, err := New(src, Options{CacheTTL: ok}); err != nil {
			t.Errorf("CacheTTL %v refused: %v", ok, err)
		}
	}
}

func TestConcurrentLookups(t *testing.T) {
	d := newDevice()
	src := newFake(d)
	l, _ := New(src, Options{CacheTTL: 50 * time.Millisecond})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if i == 0 && j%50 == 0 {
					src.set(newDevice())
				}
				if _, ok, err := l.Lookup(d.Hostname); !ok || err != nil {
					t.Errorf("Lookup = %v, %v", ok, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}

// With the real store behind it, a device removed through the store is refused on
// the very next lookup (no cache).
func TestWithTheStore(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d := newDevice()
	if err := st.PutDevice(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	l, _ := New(st, Options{})
	if got, ok, err := l.Lookup(d.Hostname); err != nil || !ok || got != d {
		t.Fatalf("Lookup = %+v, %v, %v", got, ok, err)
	}
	if ok, err := st.DeleteDevice(context.Background(), d.Hostname); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, ok, err := l.Lookup(d.Hostname); ok || err != nil {
		t.Errorf("removed device: %v, %v", ok, err)
	}
	// A closed store is an error, not "not listed".
	st.Close()
	if _, ok, err := l.Lookup(d.Hostname); err == nil || ok {
		t.Errorf("closed store: %v, %v; want an error", ok, err)
	}
}
