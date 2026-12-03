package store

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
)

// Bulk loaders for tests and measurements. They write the rows the store itself
// would, directly and in bulk, so a test can put tens of thousands of rows next to
// the ones it is examining without making a request per row.

// seedLedger adds n certificates to the ledger, serials 1..n (lower-case hex).
func seedLedger(t testing.TB, s Store, n int) { seedLedgerRange(t, s, 1, n) }

// seedLedgerRange adds certificates with serials from..to.
func seedLedgerRange(t testing.TB, s Store, from, to int) {
	t.Helper()
	ctx := context.Background()
	switch st := s.(type) {
	case *DynamoDB:
		seedDynamoItems(t, st, from, to, func(i int) map[string]types.AttributeValue {
			serial := strconv.FormatInt(int64(i), 16)
			return map[string]types.AttributeValue{
				"pk": str("ISSUED"), "sk": str(serial), "serial": str(serial), "host": str("H" + serial),
				"provisioner": str("renew"), "txn": str(""), "not_before": num(ts(t0)),
				"not_after": num(ts(t0.Add(45 * 24 * 3600e9))), "key_sha256": str("aa"), "dns_names": str(""),
				"recorded_at": num(ts(t0)),
			}
		})
	case *Firestore:
		bw := st.c.BulkWriter(ctx)
		for i := from; i <= to; i++ {
			serial := strconv.FormatInt(int64(i), 16)
			if _, err := bw.Set(st.col("issued").Doc(docID(serial)), map[string]any{
				"serial": serial, "host": "H" + serial, "provisioner": "renew", "txn": "", "not_before": ts(t0),
				"not_after": ts(t0.Add(45 * 24 * 3600e9)), "key_sha256": "aa", "dns_names": "", "recorded_at": ts(t0),
			}); err != nil {
				t.Fatal(err)
			}
		}
		bw.End()
	default:
		for i := from; i <= to; i++ {
			serial := strconv.FormatInt(int64(i), 16)
			if err := s.RecordIssued(ctx, Issued{Serial: serial, Host: "H" + serial, NotBefore: t0, NotAfter: t0.Add(45 * 24 * 3600e9), RecordedAt: t0}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// seedUses adds n use records for phrase id, hosts UH1..UHn.
func seedUses(t testing.TB, s Store, phraseID int64, n int) { seedUsesRange(t, s, phraseID, 1, n) }

// seedUsesRange adds use records for hosts UH<from>..UH<to>.
func seedUsesRange(t testing.TB, s Store, phraseID int64, from, to int) {
	t.Helper()
	ctx := context.Background()
	switch st := s.(type) {
	case *DynamoDB:
		seedDynamoItems(t, st, from, to, func(i int) map[string]types.AttributeValue {
			host := "UH" + strconv.Itoa(i)
			return map[string]types.AttributeValue{
				"pk": str("USE#" + host), "sk": str(padID(phraseID)), "device": str(host), "phrase_id": num(phraseID),
				"txn": str("t"), "used_at": num(ts(t0)),
			}
		})
	case *Firestore:
		bw := st.c.BulkWriter(ctx)
		for i := from; i <= to; i++ {
			host := "UH" + strconv.Itoa(i)
			if _, err := bw.Set(st.col("uses").Doc(useDoc(phraseID, host)), map[string]any{
				"phrase_id": phraseID, "device": host, "txn": "t", "used_at": ts(t0),
			}); err != nil {
				t.Fatal(err)
			}
		}
		bw.End()
	default:
		for i := from; i <= to; i++ {
			if ok, err := s.Enroll(ctx, phraseID, "UH"+strconv.Itoa(i), "t", []byte("k"), t0); err != nil || !ok {
				t.Fatalf("Enroll: %v %v", ok, err)
			}
		}
	}
}

func seedDynamoItems(t testing.TB, s *DynamoDB, from, to int, item func(i int) map[string]types.AttributeValue) {
	t.Helper()
	ctx := context.Background()
	for start := from; start <= to; start += 25 {
		var reqs []types.WriteRequest
		for i := start; i < start+25 && i <= to; i++ {
			reqs = append(reqs, types.WriteRequest{PutRequest: &types.PutRequest{Item: item(i)}})
		}
		for len(reqs) > 0 {
			out, err := s.c.BatchWriteItem(ctx, &dynamodb.BatchWriteItemInput{RequestItems: map[string][]types.WriteRequest{s.table: reqs}})
			if err != nil {
				t.Fatalf("seed: %v", err)
			}
			reqs = out.UnprocessedItems[s.table]
		}
	}
}

// devName and devSerial name the i'th bulk-seeded device. The run prefix is random,
// so nothing here resembles a real hostname or serial number.
func devName(run string, i int) string   { return strings.ToUpper("HOST-" + run + "-" + strconv.Itoa(i)) }
func devSerial(run string, i int) string { return strings.ToUpper("SN" + run + strconv.Itoa(i)) }

// seedDevices adds devices from..to directly (both records of each, as PutDevice
// would), in bulk.
func seedDevices(t testing.TB, s Store, run string, from, to int) {
	t.Helper()
	ctx := context.Background()
	switch st := s.(type) {
	case *DynamoDB:
		// Two items per device: write them as a flat range 2*from-1 .. 2*to.
		seedDynamoItems(t, st, 2*from-1, 2*to, func(k int) map[string]types.AttributeValue {
			i, host, serial := (k+1)/2, "", ""
			host, serial = devName(run, i), devSerial(run, i)
			if k%2 == 1 {
				return map[string]types.AttributeValue{"pk": str(devicePK), "sk": str(host), "host": str(host), "serial": str(serial), "note": str("")}
			}
			return map[string]types.AttributeValue{"pk": str(serialPK), "sk": str(serial), "host": str(host)}
		})
	case *Firestore:
		bw := st.c.BulkWriter(ctx)
		for i := from; i <= to; i++ {
			host, serial := devName(run, i), devSerial(run, i)
			if _, err := bw.Set(st.col("devices").Doc(devDocID(host)), map[string]any{"host": host, "serial": serial, "note": ""}); err != nil {
				t.Fatal(err)
			}
			if _, err := bw.Set(st.col("devserials").Doc(devDocID(serial)), map[string]any{"host": host}); err != nil {
				t.Fatal(err)
			}
		}
		bw.End()
	default:
		var ds []allowlist.Device
		for i := from; i <= to; i++ {
			ds = append(ds, allowlist.Device{Hostname: devName(run, i), Serial: devSerial(run, i)})
		}
		if _, err := ImportDevices(ctx, s, ds, ImportOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}
