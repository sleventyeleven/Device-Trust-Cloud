package store

import (
	"context"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestMeasureEnrollmentCost prints what the enrollment check costs as the table
// grows. It is a measurement, not a check, so it runs only when asked:
//
//	DTW_BENCH_SIZES=1500,10000,100000 go test -run MeasureEnrollmentCost -v ./internal/store
//
// It also fills the device list with that many devices and times the lookup the
// server makes for each request, which must not depend on it.
//
// (with DTW_TEST_DYNAMODB_ENDPOINT and/or the Firestore emulator set, as for the
// other store tests). For each size it fills the datastore with that many ledger
// rows and use records, then times the call the server makes on every enrollment
// (ActivePhrases) next to the call it used to make, which was the same as
// ListPhrases: it read all of the rows to count the uses.
func TestMeasureEnrollmentCost(t *testing.T) {
	sizes := benchSizes(t)
	if len(sizes) == 0 {
		t.Skip("set DTW_BENCH_SIZES to run")
	}
	for _, b := range meteredBackends() {
		t.Run(b.name, func(t *testing.T) {
			s, m := b.open(t)
			defer s.Close()
			ctx := context.Background()
			id, err := s.AddPhrase(ctx, phrase, t0, t0.Add(24*time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			have := 0
			run := "B" + randomName()
			t.Logf("%-9s  %-34s  %-34s  %-40s", "rows", "ActivePhrases", "GetDevice", "old ActivePhrases (= ListPhrases: whole table)")
			for _, n := range sizes {
				// Top up to n ledger rows and n use records.
				seedLedgerRange(t, s, have+1, n)
				seedUsesRange(t, s, id, have+1, n)
				seedDevices(t, s, run, have+1, n)
				have = n

				cur, curT := timed(m, func() { s.ActivePhrases(ctx, t0.Add(time.Minute)) })
				lookup, lookupT := timed(m, func() {
					if _, ok, err := s.GetDevice(ctx, devName(run, n/2)); !ok || err != nil {
						t.Errorf("GetDevice: %v %v", ok, err)
					}
				})
				old, oldT := timed(m, func() { s.ListPhrases(ctx) })
				t.Logf("%-9d  %-34s  %-34s  %-40s", n, fmtCost(cur, curT), fmtCost(lookup, lookupT), fmtCost(old, oldT))
			}
		})
	}
}

func benchSizes(t *testing.T) []int {
	var out []int
	for _, f := range strings.Split(os.Getenv("DTW_BENCH_SIZES"), ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		n, err := strconv.Atoi(f)
		if err != nil || n < 1 {
			t.Fatalf("DTW_BENCH_SIZES: %q is not a positive number", f)
		}
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

// timed runs fn five times and returns the cost of one run and the median time.
func timed(m *meter, fn func()) (usage, time.Duration) {
	var ds []time.Duration
	var u usage
	for i := 0; i < 5; i++ {
		start := time.Now()
		u = m.measure(fn)
		ds = append(ds, time.Since(start))
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	return u, ds[len(ds)/2]
}

func fmtCost(u usage, d time.Duration) string {
	var b strings.Builder
	b.WriteString(strconv.FormatInt(u.Items, 10) + " items")
	if u.Units > 0 {
		b.WriteString(", " + strconv.FormatFloat(u.Units, 'f', 1, 64) + " RCU")
	}
	b.WriteString(", " + d.Round(time.Millisecond).String())
	return b.String()
}
