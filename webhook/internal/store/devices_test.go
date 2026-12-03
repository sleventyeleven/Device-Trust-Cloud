package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/testsecret"
)

// Hostnames and serial numbers are generated for each test run, never written into
// the source (see the testsecret package).
func dev(note string) allowlist.Device {
	return allowlist.Device{Hostname: testsecret.Hostname(), Serial: testsecret.Serial(), Note: note}
}

func mustPut(t *testing.T, s Store, d allowlist.Device) {
	t.Helper()
	if err := s.PutDevice(context.Background(), d); err != nil {
		t.Fatalf("PutDevice(%+v): %v", d, err)
	}
}

func mustGet(t *testing.T, s Store, host string) (allowlist.Device, bool) {
	t.Helper()
	d, ok, err := s.GetDevice(context.Background(), host)
	if err != nil {
		t.Fatalf("GetDevice(%q): %v", host, err)
	}
	return d, ok
}

func TestDeviceCRUD(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		a, b := dev("laptop, with a comma"), dev("")

		if _, ok := mustGet(t, s, a.Hostname); ok {
			t.Fatal("device present before it was added")
		}
		// Lower case, padded input is stored and found in normal form.
		mustPut(t, s, allowlist.Device{Hostname: " " + strings.ToLower(a.Hostname) + "\r\n", Serial: strings.ToLower(a.Serial), Note: "  " + a.Note + " "})
		mustPut(t, s, b)
		got, ok := mustGet(t, s, strings.ToLower(a.Hostname))
		if !ok || got != a {
			t.Errorf("GetDevice = %+v, %v; want %+v", got, ok, a)
		}
		if got, ok := mustGet(t, s, b.Hostname); !ok || got != b {
			t.Errorf("GetDevice(b) = %+v, %v", got, ok)
		}
		// A serial number is not a hostname, and junk is "not found", not an error.
		for _, id := range []string{a.Serial, "", "bad\x01", strings.Repeat("X", 65), "ünïcode"} {
			if _, ok, err := s.GetDevice(ctx, id); ok || err != nil {
				t.Errorf("GetDevice(%q) = %v, %v; want not found", id, ok, err)
			}
		}
		if n, err := s.CountDevices(ctx); err != nil || n != 2 {
			t.Errorf("CountDevices = %d, %v; want 2", n, err)
		}

		// Putting a host again replaces its record: note only, then serial.
		a.Note = "new note"
		mustPut(t, s, a)
		if got, _ := mustGet(t, s, a.Hostname); got != a {
			t.Errorf("note change: %+v", got)
		}
		oldSerial := a.Serial
		a.Serial = testsecret.Serial()
		mustPut(t, s, a)
		if got, _ := mustGet(t, s, a.Hostname); got != a {
			t.Errorf("serial change: %+v", got)
		}
		// ...which frees the old serial number for someone else, and no longer blocks nothing it should.
		c := allowlist.Device{Hostname: testsecret.Hostname(), Serial: oldSerial}
		mustPut(t, s, c)

		// A serial number cannot be shared, and a refused write changes nothing.
		clash := allowlist.Device{Hostname: b.Hostname, Serial: " " + strings.ToLower(c.Serial), Note: "tried to take it"}
		if err := s.PutDevice(ctx, clash); !errors.Is(err, ErrSerialInUse) {
			t.Errorf("duplicate serial: got %v, want ErrSerialInUse", err)
		}
		if got, _ := mustGet(t, s, b.Hostname); got != b {
			t.Errorf("a refused write changed the record: %+v", got)
		}
		if err := s.PutDevice(ctx, allowlist.Device{Hostname: testsecret.Hostname(), Serial: a.Serial}); !errors.Is(err, ErrSerialInUse) {
			t.Errorf("new host with an existing serial: got %v", err)
		}

		// Invalid records are refused.
		for name, bad := range map[string]allowlist.Device{
			"empty host":       {Hostname: " ", Serial: "S"},
			"empty serial":     {Hostname: "H", Serial: ""},
			"control char":     {Hostname: "H\x01", Serial: "S"},
			"non-ascii":        {Hostname: "Hé", Serial: "S"},
			"too long":         {Hostname: strings.Repeat("H", 65), Serial: "S"},
			"comma in host":    {Hostname: "A,B", Serial: "S"},
			"comma in serial":  {Hostname: "AB", Serial: "S,1"},
			"comment host":     {Hostname: "#AB", Serial: "S"},
			"newline in note":  {Hostname: "AB", Serial: "S", Note: "a\nb"},
			"control in note":  {Hostname: "AB", Serial: "S", Note: "a\x00b"},
			"note too long":    {Hostname: "AB", Serial: "S", Note: strings.Repeat("n", MaxNoteLen+1)},
			"note bad utf8":    {Hostname: "AB", Serial: "S", Note: "a\xffb"},
			"serial too short": {Hostname: "AB", Serial: "\t"},
		} {
			if err := s.PutDevice(ctx, bad); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
		if n, _ := s.CountDevices(ctx); n != 3 {
			t.Errorf("count after refused writes = %d, want 3", n)
		}

		// Delete.
		if ok, err := s.DeleteDevice(ctx, strings.ToLower(a.Hostname)); err != nil || !ok {
			t.Errorf("DeleteDevice = %v, %v", ok, err)
		}
		if _, ok := mustGet(t, s, a.Hostname); ok {
			t.Error("device still there after it was removed")
		}
		if ok, err := s.DeleteDevice(ctx, a.Hostname); err != nil || ok {
			t.Errorf("deleting twice = %v, %v; want false", ok, err)
		}
		if ok, err := s.DeleteDevice(ctx, "bad\x01"); err != nil || ok {
			t.Errorf("deleting junk = %v, %v", ok, err)
		}
		// Its serial number is free again.
		mustPut(t, s, allowlist.Device{Hostname: testsecret.Hostname(), Serial: a.Serial})
	})
}

// Names that are awkward as Firestore document IDs, or look like each other once
// encoded, still work and stay distinct.
func TestDeviceAwkwardNames(t *testing.T) {
	names := []string{"__A__", "____", "A/B", "A%2FB", "%5F_A__", ".", "..", "A B", "A?B#C", "a\\b", "\"q\""}
	each(t, func(t *testing.T, s Store) {
		for i, n := range names {
			serial := fmt.Sprintf("S%d%s", i, testsecret.Serial())
			if err := s.PutDevice(context.Background(), allowlist.Device{Hostname: n, Serial: serial}); err != nil {
				// "#..." hostnames are refused, but only a leading one; none of these start with it.
				t.Fatalf("PutDevice(%q): %v", n, err)
			}
		}
		for _, n := range names {
			got, ok := mustGet(t, s, n)
			if !ok || got.Hostname != strings.ToUpper(n) {
				t.Errorf("GetDevice(%q) = %+v, %v", n, got, ok)
			}
		}
		if n, _ := s.CountDevices(context.Background()); int(n) != len(names) {
			t.Errorf("count = %d, want %d (two names collided)", n, len(names))
		}
	})
}

func TestListDevicesPagesInHostnameOrder(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		run := testsecret.Hostname()
		const n = 25
		var want []string
		for i := 0; i < n; i++ {
			d := allowlist.Device{Hostname: fmt.Sprintf("%s-%02d", run, i), Serial: fmt.Sprintf("S-%s-%02d", run, n-i)}
			mustPut(t, s, d)
			want = append(want, d.Hostname)
		}
		page, err := s.ListDevices(ctx, "", 10)
		if err != nil || len(page) != 10 || page[0].Hostname != want[0] || page[9].Hostname != want[9] {
			t.Fatalf("first page = %+v, %v", page, err)
		}
		page, _ = s.ListDevices(ctx, page[9].Hostname, 10)
		if len(page) != 10 || page[0].Hostname != want[10] {
			t.Fatalf("second page = %+v", page)
		}
		page, _ = s.ListDevices(ctx, page[9].Hostname, 10)
		if len(page) != 5 || page[4].Hostname != want[24] {
			t.Fatalf("last page = %+v", page)
		}
		if page, _ := s.ListDevices(ctx, want[24], 10); len(page) != 0 {
			t.Errorf("past the end: %+v", page)
		}
		all, err := AllDevices(ctx, s)
		if err != nil || len(all) != n {
			t.Fatalf("AllDevices = %d, %v", len(all), err)
		}
		for i, d := range all {
			if d.Hostname != want[i] {
				t.Fatalf("not in hostname order at %d: %s, want %s", i, d.Hostname, want[i])
			}
		}
		if got, _ := s.ListDevices(ctx, "", 0); len(got) != n {
			t.Errorf("no limit returned %d, want %d", len(got), n)
		}
	})
}

func devs(run string, pairs ...string) []allowlist.Device {
	var out []allowlist.Device
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, allowlist.Device{Hostname: run + pairs[i], Serial: run + pairs[i+1]})
	}
	return out
}

func stored(t *testing.T, s Store) map[string]string {
	t.Helper()
	all, err := AllDevices(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	seen := map[string]bool{}
	for _, d := range all {
		if seen[d.Serial] {
			t.Fatalf("two devices have serial %s", d.Serial)
		}
		seen[d.Serial] = true
		out[d.Hostname] = d.Serial
	}
	return out
}

func TestImportDevices(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		r := testsecret.Hostname() + "-" // makes every name here unique to this run

		// First import: everything is new.
		diff, err := ImportDevices(ctx, s, devs(r, "A", "1", "B", "2", "C", "3"), ImportOptions{})
		if err != nil || len(diff.Add) != 3 || diff.Writes() != 3 {
			t.Fatalf("first import: %+v, %v", diff, err)
		}
		// The same list again writes nothing.
		diff, err = ImportDevices(ctx, s, devs(r, "A", "1", "B", "2", "C", "3"), ImportOptions{})
		if err != nil || diff.Writes() != 0 || diff.Unchanged != 3 {
			t.Fatalf("repeat import: %+v, %v", diff, err)
		}
		// A change in a note or serial, plus a new host; D stays since there is no prune.
		list := devs(r, "A", "1", "B", "22", "E", "5")
		list[0].Note = "now with a note"
		diff, err = ImportDevices(ctx, s, list, ImportOptions{DryRun: true})
		if err != nil || len(diff.Add) != 1 || len(diff.Change) != 2 || len(diff.Remove) != 0 || diff.Unchanged != 0 {
			t.Fatalf("dry run: %+v, %v", diff, err)
		}
		if got := stored(t, s); len(got) != 3 || got[r+"B"] != r+"2" {
			t.Fatalf("a dry run wrote something: %v", got)
		}
		if _, err := ImportDevices(ctx, s, list, ImportOptions{}); err != nil {
			t.Fatal(err)
		}
		got := stored(t, s)
		if len(got) != 4 || got[r+"B"] != r+"22" || got[r+"C"] != r+"3" || got[r+"E"] != r+"5" {
			t.Errorf("after import: %v", got)
		}
		if d, _ := mustGet(t, s, r+"A"); d.Note != "now with a note" {
			t.Errorf("note not imported: %+v", d)
		}
		// B's old serial, "2", is free now.
		mustPut(t, s, allowlist.Device{Hostname: r + "F", Serial: r + "2"})

		// Prune removes what is not listed; its serials become free.
		diff, err = ImportDevices(ctx, s, devs(r, "A", "1", "G", "3"), ImportOptions{Prune: true})
		if err != nil || len(diff.Remove) != 4 || len(diff.Add) != 1 {
			t.Fatalf("prune: %+v, %v", diff, err)
		}
		if got := stored(t, s); len(got) != 2 || got[r+"G"] != r+"3" {
			t.Errorf("after prune: %v", got)
		}
	})
}

func TestImportDevicesSerialClash(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		r := testsecret.Hostname() + "-"
		if _, err := ImportDevices(ctx, s, devs(r, "A", "1", "B", "2"), ImportOptions{}); err != nil {
			t.Fatal(err)
		}
		// New host C wants B's serial, but B is not in the list and is kept: refuse everything.
		_, err := ImportDevices(ctx, s, devs(r, "A", "1", "C", "2"), ImportOptions{})
		if !errors.Is(err, ErrSerialInUse) || !strings.Contains(err.Error(), r+"C") || !strings.Contains(err.Error(), "-prune") {
			t.Errorf("clash: got %v", err)
		}
		if got := stored(t, s); len(got) != 2 || got[r+"B"] != r+"2" {
			t.Errorf("a refused import changed something: %v", got)
		}
		// With prune, B goes and C takes its serial.
		if _, err := ImportDevices(ctx, s, devs(r, "A", "1", "C", "2"), ImportOptions{Prune: true}); err != nil {
			t.Fatalf("with prune: %v", err)
		}
		if got := stored(t, s); len(got) != 2 || got[r+"C"] != r+"2" {
			t.Errorf("after prune: %v", got)
		}
	})
}

func TestImportDevicesSwapsAndChains(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		r := testsecret.Hostname() + "-"
		if _, err := ImportDevices(ctx, s, devs(r, "A", "1", "B", "2", "C", "3", "D", "4"), ImportOptions{}); err != nil {
			t.Fatal(err)
		}
		// A and B swap serials; C takes D's old serial while D takes a new one (a chain).
		if _, err := ImportDevices(ctx, s, devs(r, "A", "2", "B", "1", "C", "4", "D", "5"), ImportOptions{}); err != nil {
			t.Fatalf("swap: %v", err)
		}
		got := stored(t, s)
		if got[r+"A"] != r+"2" || got[r+"B"] != r+"1" || got[r+"C"] != r+"4" || got[r+"D"] != r+"5" {
			t.Errorf("after swap: %v", got)
		}
	})
}

func TestImportDevicesBadNote(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		bad := []allowlist.Device{{Hostname: "AB", Serial: "S1", Note: strings.Repeat("n", MaxNoteLen+1)}}
		if _, err := ImportDevices(context.Background(), s, bad, ImportOptions{}); err == nil {
			t.Error("an unstorable note was imported")
		}
		if n, _ := s.CountDevices(context.Background()); n != 0 {
			t.Errorf("%d devices stored after a failed import", n)
		}
	})
}

// The list's invariants hold when many writers race: one serial number is given to
// exactly one host, and a host has one record.
func TestDevicesStayConsistentUnderConcurrency(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		r := testsecret.Hostname()

		// Many hosts race for one serial number: exactly one gets it.
		const racers = 12
		var won atomic.Int32
		var wg sync.WaitGroup
		errs := make(chan error, racers)
		for i := 0; i < racers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				switch err := s.PutDevice(ctx, allowlist.Device{Hostname: fmt.Sprintf("%s-R%d", r, i), Serial: "SHARED-" + r}); {
				case err == nil:
					won.Add(1)
				case !errors.Is(err, ErrSerialInUse):
					errs <- err
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		if e := drain(errs); len(e) > 0 {
			t.Fatalf("unexpected errors: %v", e)
		}
		if won.Load() != 1 {
			t.Errorf("%d hosts got the same serial number; want exactly 1", won.Load())
		}
		if n, _ := s.CountDevices(ctx); n != 1 {
			t.Errorf("%d records after the race, want 1", n)
		}

		// One host is rewritten, with different serials, by many writers at once, while
		// another goroutine deletes it. Whatever order they land in, the list ends up
		// consistent: at most one record, and no serial left reserved by a host that lost.
		host := r + "-HOT"
		var wg2 sync.WaitGroup
		errs = make(chan error, 64)
		for i := 0; i < 16; i++ {
			wg2.Add(1)
			go func(i int) {
				defer wg2.Done()
				var err error
				if i%4 == 3 {
					_, err = s.DeleteDevice(ctx, host)
				} else {
					err = s.PutDevice(ctx, allowlist.Device{Hostname: host, Serial: fmt.Sprintf("HOT-%s-%d", r, i)})
				}
				if err != nil && !errors.Is(err, ErrSerialInUse) {
					errs <- err
				}
			}(i)
		}
		wg2.Wait()
		close(errs)
		if e := drain(errs); len(e) > 0 {
			t.Fatalf("unexpected errors: %v", e)
		}
		cur, present := mustGet(t, s, host)
		// Every serial that is not the survivor's must be free: another host can take it.
		for i := 0; i < 16; i++ {
			serial := fmt.Sprintf("HOT-%s-%d", r, i)
			if present && serial == cur.Serial {
				continue
			}
			other := fmt.Sprintf("%s-FREE%d", r, i)
			if err := s.PutDevice(ctx, allowlist.Device{Hostname: other, Serial: serial}); err != nil {
				t.Errorf("serial %s is still reserved after the race (host present=%v, serial %v): %v", serial, present, cur.Serial, err)
			}
		}
		if present {
			if err := s.PutDevice(ctx, allowlist.Device{Hostname: r + "-INTRUDER", Serial: cur.Serial}); !errors.Is(err, ErrSerialInUse) {
				t.Errorf("the surviving record's serial is not reserved: %v", err)
			}
		}
	})
}

// Two imports of different lists run at once: the stored list is always a mix that
// obeys the invariants, never a half-applied one that breaks them.
func TestConcurrentImportsKeepInvariants(t *testing.T) {
	each(t, func(t *testing.T, s Store) {
		ctx := context.Background()
		r := testsecret.Hostname() + "-"
		var one, two []allowlist.Device
		for i := 0; i < 40; i++ {
			one = append(one, allowlist.Device{Hostname: fmt.Sprintf("%sH%02d", r, i), Serial: fmt.Sprintf("%sA%02d", r, i)})
			// The second list gives every host a serial from the first list's range, shifted by one.
			two = append(two, allowlist.Device{Hostname: fmt.Sprintf("%sH%02d", r, i), Serial: fmt.Sprintf("%sA%02d", r, (i+1)%40)})
		}
		var wg sync.WaitGroup
		for _, l := range [][]allowlist.Device{one, two} {
			wg.Add(1)
			go func(l []allowlist.Device) {
				defer wg.Done()
				// Either may be refused or give up when it meets the other; neither may corrupt the list.
				ImportDevices(ctx, s, l, ImportOptions{})
			}(l)
		}
		wg.Wait()
		stored(t, s) // fails on a duplicate serial
		// Whatever is stored must still be usable: re-importing one list now settles it.
		if _, err := ImportDevices(ctx, s, two, ImportOptions{}); err != nil {
			t.Fatalf("settling import: %v", err)
		}
		got := stored(t, s)
		if len(got) != 40 || got[r+"H00"] != r+"A01" {
			t.Errorf("after settling: %d devices, H00 has %s", len(got), got[r+"H00"])
		}
	})
}

// The enrollment path's device lookup must cost the same however many devices there
// are: exactly one read by key, no scan or list.
func TestGetDeviceCostDoesNotGrowWithDevices(t *testing.T) {
	for _, b := range meteredBackends() {
		t.Run(b.name, func(t *testing.T) {
			s, m := b.open(t)
			defer s.Close()
			ctx := context.Background()
			target := dev("")
			mustPut(t, s, target)

			var found bool
			before := m.measure(func() { _, found, _ = s.GetDevice(ctx, target.Hostname) })
			if !found {
				t.Fatal("device not found")
			}

			run := testsecret.Hostname()
			seedDevices(t, s, run, 1, 400)
			seedLedger(t, s, 400)
			seedUses(t, s, 1, 400)

			var d allowlist.Device
			after := m.measure(func() { d, found, _ = s.GetDevice(ctx, target.Hostname) })
			if !found || d != target {
				t.Fatalf("GetDevice = %+v, %v", d, found)
			}
			if !sameCost(before, after) {
				t.Errorf("GetDevice cost changed when 400 devices, 400 ledger rows and 400 uses were added:\n  before: %s\n  after:  %s", before, after)
			}
			if after.Items != 1 || after.count("Scan") != 0 || after.count("Query") != 0 || after.count("RunQuery") != 0 {
				t.Errorf("GetDevice was not a single read by key: %s", after)
			}
			// A device that is not there is also one read.
			miss := m.measure(func() { _, found, _ = s.GetDevice(ctx, testsecret.Hostname()) })
			if found || miss.Items > 1 || miss.count("Scan") != 0 {
				t.Errorf("a missing device: found=%v, %s", found, miss)
			}
			t.Logf("GetDevice with 400 devices beside it: %s", after)

			if n, err := s.CountDevices(ctx); err != nil || n != 401 {
				t.Errorf("CountDevices = %d, %v; want 401", n, err)
			}
		})
	}
}
