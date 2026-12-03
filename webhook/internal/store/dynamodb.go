package store

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go/middleware"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/challenge"
)

// DynamoDB is a Store held in one Amazon DynamoDB table.
//
// Target: dynamodb://TABLE[?region=REGION][&endpoint=URL][&create=1]. The table
// has a string partition key "pk" and a string sort key "sk" and is normally
// created by Terraform; create=1 makes it (on-demand billing) if it is missing,
// which is meant for development and tests, and endpoint points at DynamoDB
// Local. Credentials come from the usual AWS credential chain.
//
// Layout (all items share the table):
//
//	META    / COUNTER          next phrase ID
//	PHRASE  / <id>             one per phrase
//	PHRASEIDX / <sha256>       makes the phrase text unique
//	USE#<host> / <phrase id>   one per (phrase, host)
//	PIN     / <host>
//	ISSUED  / <serial>
//	DEVICE  / <host>          the device list, when it lives here (devices.go)
//	DEVSERIAL / <serial>      makes each device serial number unique
//
// Enroll uses a transaction, so a use and its pin are written together or not at
// all, and the "use" write is conditional so a phrase can only be consumed once.
type DynamoDB struct {
	c     *dynamodb.Client
	table string

	// retention, if positive, puts a "ttl" attribute (epoch seconds) on ledger and use
	// items, which DynamoDB deletes after when TTL is enabled on that attribute
	// (see retention.go).
	retention time.Duration
}

func (s *DynamoDB) setRetention(d time.Duration) { s.retention = d }

var (
	_ Store    = (*DynamoDB)(nil)
	_ retainer = (*DynamoDB)(nil)
	_ pruner   = (*DynamoDB)(nil)
)

// ttlAttr is the attribute DynamoDB TTL is told to watch (aws-lite/state.tf).
const ttlAttr = "ttl"

func openDynamo(target string) (Store, error) { return openDynamoOpts(target, nil) }

// openDynamoOpts is openDynamo with extra SDK middleware, which the tests use to
// count the requests the store makes.
func openDynamoOpts(target string, apiOpts []func(*middleware.Stack) error) (Store, error) {
	u, err := url.Parse(target)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("dynamodb target must look like dynamodb://TABLE: %q", target)
	}
	q := u.Query()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var opts []func(*config.LoadOptions) error
	if r := q.Get("region"); r != "" {
		opts = append(opts, config.WithRegion(r))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("load AWS configuration: %w", err)
	}
	c := dynamodb.NewFromConfig(cfg, func(o *dynamodb.Options) {
		o.APIOptions = append(o.APIOptions, apiOpts...)
		if ep := q.Get("endpoint"); ep != "" {
			o.BaseEndpoint = aws.String(ep)
		}
	})
	s := &DynamoDB{c: c, table: u.Host}
	if q.Get("create") == "1" {
		if err := s.ensureTable(ctx); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *DynamoDB) ensureTable(ctx context.Context) error {
	if _, err := s.c.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: &s.table}); err == nil {
		return nil
	}
	_, err := s.c.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName: &s.table,
		AttributeDefinitions: []types.AttributeDefinition{
			{AttributeName: aws.String("pk"), AttributeType: types.ScalarAttributeTypeS},
			{AttributeName: aws.String("sk"), AttributeType: types.ScalarAttributeTypeS},
		},
		KeySchema: []types.KeySchemaElement{
			{AttributeName: aws.String("pk"), KeyType: types.KeyTypeHash},
			{AttributeName: aws.String("sk"), KeyType: types.KeyTypeRange},
		},
		BillingMode: types.BillingModePayPerRequest,
	})
	var inUse *types.ResourceInUseException
	if err != nil && !errors.As(err, &inUse) {
		return fmt.Errorf("create table: %w", err)
	}
	return dynamodb.NewTableExistsWaiter(s.c).Wait(ctx, &dynamodb.DescribeTableInput{TableName: &s.table}, 2*time.Minute)
}

// Close releases nothing; the client holds no connection that needs closing.
func (s *DynamoDB) Close() error { return nil }

func str(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
func num(v int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(v, 10)}
}
func blob(v []byte) types.AttributeValue { return &types.AttributeValueMemberB{Value: v} }

func key(pk, sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": str(pk), "sk": str(sk)}
}

func getS(m map[string]types.AttributeValue, k string) string {
	if v, ok := m[k].(*types.AttributeValueMemberS); ok {
		return v.Value
	}
	return ""
}

func getN(m map[string]types.AttributeValue, k string) int64 {
	if v, ok := m[k].(*types.AttributeValueMemberN); ok {
		n, _ := strconv.ParseInt(v.Value, 10, 64)
		return n
	}
	return 0
}

func getB(m map[string]types.AttributeValue, k string) []byte {
	if v, ok := m[k].(*types.AttributeValueMemberB); ok {
		return v.Value
	}
	return nil
}

func padID(id int64) string { return fmt.Sprintf("%020d", id) }

// condFailed reports whether err is a conditional-check failure, either of a
// single write or of the item at position idx in a cancelled transaction.
func condFailed(err error, idx int) bool {
	var single *types.ConditionalCheckFailedException
	if errors.As(err, &single) {
		return true
	}
	var tx *types.TransactionCanceledException
	if errors.As(err, &tx) && idx >= 0 && idx < len(tx.CancellationReasons) {
		return aws.ToString(tx.CancellationReasons[idx].Code) == "ConditionalCheckFailed"
	}
	return false
}

func (s *DynamoDB) query(ctx context.Context, pk string) ([]map[string]types.AttributeValue, error) {
	var out []map[string]types.AttributeValue
	p := dynamodb.NewQueryPaginator(s.c, &dynamodb.QueryInput{
		TableName:                 &s.table,
		KeyConditionExpression:    aws.String("pk = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": str(pk)},
		ConsistentRead:            aws.Bool(true),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Items...)
	}
	return out, nil
}

func (s *DynamoDB) scanPrefix(ctx context.Context, prefix string) ([]map[string]types.AttributeValue, error) {
	var out []map[string]types.AttributeValue
	p := dynamodb.NewScanPaginator(s.c, &dynamodb.ScanInput{
		TableName:                 &s.table,
		FilterExpression:          aws.String("begins_with(pk, :p)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":p": str(prefix)},
		ConsistentRead:            aws.Bool(true),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Items...)
	}
	return out, nil
}

// AddPhrase stores a new phrase that expires at expires.
func (s *DynamoDB) AddPhrase(ctx context.Context, phrase string, now, expires time.Time) (int64, error) {
	if err := challenge.ValidatePhrase(phrase); err != nil {
		return 0, err
	}
	if !expires.After(now) {
		return 0, errors.New("expiry must be in the future")
	}
	hash := phraseHash(phrase)

	// Cheap early exit; the transaction below is what actually enforces it.
	got, err := s.c.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.table, Key: key("PHRASEIDX", hash), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return 0, err
	}
	if len(got.Item) > 0 {
		return 0, fmt.Errorf("phrase %w", ErrExists)
	}

	// The counter is bumped atomically on its own; a phrase that then loses the
	// race leaves a gap in the IDs, which does not matter.
	upd, err := s.c.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &s.table,
		Key:                       key("META", "COUNTER"),
		UpdateExpression:          aws.String("ADD n :one"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":one": num(1)},
		ReturnValues:              types.ReturnValueUpdatedNew,
	})
	if err != nil {
		return 0, err
	}
	id := getN(upd.Attributes, "n")

	notExists := aws.String("attribute_not_exists(pk)")
	_, err = s.c.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Put: &types.Put{TableName: &s.table, ConditionExpression: notExists, Item: map[string]types.AttributeValue{
			"pk": str("PHRASEIDX"), "sk": str(hash), "id": num(id),
		}}},
		{Put: &types.Put{TableName: &s.table, ConditionExpression: notExists, Item: map[string]types.AttributeValue{
			"pk": str("PHRASE"), "sk": str(padID(id)), "id": num(id), "phrase": str(phrase),
			"created": num(ts(now)), "expires": num(ts(expires)),
		}}},
	}})
	if err != nil {
		if condFailed(err, 0) {
			return 0, fmt.Errorf("phrase %w", ErrExists)
		}
		return 0, err
	}
	return id, nil
}

// loadPhrases reads the phrase records (one Query on the PHRASE partition, which
// holds nothing else). Only withUses also counts how many hosts used each phrase,
// which takes a scan of the whole table, so only the admin listing asks for it.
func (s *DynamoDB) loadPhrases(ctx context.Context, withUses bool) ([]Phrase, error) {
	uses := map[int64]int{}
	if withUses {
		useItems, err := s.scanPrefix(ctx, "USE#")
		if err != nil {
			return nil, err
		}
		for _, it := range useItems {
			uses[getN(it, "phrase_id")]++
		}
	}
	items, err := s.query(ctx, "PHRASE")
	if err != nil {
		return nil, err
	}
	var out []Phrase
	for _, it := range items {
		p := Phrase{ID: getN(it, "id"), Phrase: getS(it, "phrase"), CreatedAt: fromTS(getN(it, "created")),
			ExpiresAt: fromTS(getN(it, "expires"))}
		p.Uses = uses[p.ID]
		if r := getN(it, "revoked"); r != 0 {
			t := fromTS(r)
			p.RevokedAt = &t
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// ListPhrases returns every phrase, oldest first, with its use count.
func (s *DynamoDB) ListPhrases(ctx context.Context) ([]Phrase, error) {
	return s.loadPhrases(ctx, true)
}

// ActivePhrases returns the phrases that are neither revoked nor expired at now.
// It reads only the phrase records, whatever else the table holds, and leaves
// Uses at zero.
func (s *DynamoDB) ActivePhrases(ctx context.Context, now time.Time) ([]Phrase, error) {
	all, err := s.loadPhrases(ctx, false)
	if err != nil {
		return nil, err
	}
	var out []Phrase
	for _, p := range all {
		if p.Status(now) == "active" {
			out = append(out, p)
		}
	}
	return out, nil
}

// RevokePhrase invalidates a phrase immediately. Revoking twice is not an error.
func (s *DynamoDB) RevokePhrase(ctx context.Context, id int64, now time.Time) error {
	_, err := s.c.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &s.table,
		Key:                       key("PHRASE", padID(id)),
		UpdateExpression:          aws.String("SET revoked = :t"),
		ConditionExpression:       aws.String("attribute_exists(pk) AND attribute_not_exists(revoked)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":t": num(ts(now))},
	})
	if err == nil || !condFailed(err, -1) {
		return err
	}
	// Either it does not exist or it is already revoked.
	got, gerr := s.c.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.table, Key: key("PHRASE", padID(id)), ConsistentRead: aws.Bool(true)})
	if gerr != nil {
		return gerr
	}
	if len(got.Item) == 0 {
		return phraseNotFound(id)
	}
	return nil
}

// Enroll consumes a phrase for a host and pins the host's public key.
func (s *DynamoDB) Enroll(ctx context.Context, phraseID int64, host, txn string, pubkey []byte, now time.Time) (bool, error) {
	if len(pubkey) == 0 {
		return false, errors.New("no public key to pin")
	}
	usePK := "USE#" + host
	pinItem := map[string]types.AttributeValue{
		"pk": str("PIN"), "sk": str(host), "host": str(host), "pubkey": blob(pubkey),
		"phrase_id": num(phraseID), "set_at": num(ts(now)),
	}
	useItem := map[string]types.AttributeValue{
		"pk": str(usePK), "sk": str(padID(phraseID)), "device": str(host), "phrase_id": num(phraseID),
		"txn": str(txn), "used_at": num(ts(now)),
	}
	if s.retention > 0 {
		// A use must outlive its phrase, or the phrase could be used again.
		expires := now
		if got, err := s.c.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.table, Key: key("PHRASE", padID(phraseID)), ConsistentRead: aws.Bool(true)}); err != nil {
			return false, err
		} else if len(got.Item) > 0 {
			expires = fromTS(getN(got.Item, "expires"))
		}
		useItem[ttlAttr] = num(ts(useExpiry(s.retention, now, expires)))
	}
	_, err := s.c.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Put: &types.Put{TableName: &s.table, ConditionExpression: aws.String("attribute_not_exists(pk)"), Item: useItem}},
		{Put: &types.Put{TableName: &s.table, Item: pinItem}},
	}})
	if err == nil {
		return true, nil
	}
	if !condFailed(err, 0) {
		return false, err
	}
	// Already used. It is only allowed again if it is the same request retrying.
	got, gerr := s.c.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.table, Key: key(usePK, padID(phraseID)), ConsistentRead: aws.Bool(true)})
	if gerr != nil {
		return false, gerr
	}
	if txn == "" || getS(got.Item, "txn") != txn {
		return false, nil
	}
	if _, perr := s.c.PutItem(ctx, &dynamodb.PutItemInput{TableName: &s.table, Item: pinItem}); perr != nil {
		return false, perr
	}
	return true, nil
}

// PinFor returns the public key the host enrolled with.
func (s *DynamoDB) PinFor(ctx context.Context, host string) ([]byte, bool, error) {
	got, err := s.c.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.table, Key: key("PIN", host), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return nil, false, err
	}
	k := getB(got.Item, "pubkey")
	return k, len(k) > 0, nil
}

// ListPins returns every pin, ordered by host.
func (s *DynamoDB) ListPins(ctx context.Context) ([]Pin, error) {
	items, err := s.query(ctx, "PIN")
	if err != nil {
		return nil, err
	}
	var out []Pin
	for _, it := range items {
		out = append(out, Pin{Host: getS(it, "host"), Key: getB(it, "pubkey"), PhraseID: getN(it, "phrase_id"), SetAt: fromTS(getN(it, "set_at"))})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out, nil
}

// ClearPin forgets a host's pinned key. It reports whether there was a pin.
func (s *DynamoDB) ClearPin(ctx context.Context, host string) (bool, error) {
	out, err := s.c.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &s.table, Key: key("PIN", host), ReturnValues: types.ReturnValueAllOld})
	if err != nil {
		return false, err
	}
	return len(out.Attributes) > 0, nil
}

// ListUses returns every recorded use, oldest first.
func (s *DynamoDB) ListUses(ctx context.Context) ([]Use, error) {
	items, err := s.scanPrefix(ctx, "USE#")
	if err != nil {
		return nil, err
	}
	var out []Use
	for _, it := range items {
		out = append(out, Use{PhraseID: getN(it, "phrase_id"), Device: getS(it, "device"), Txn: getS(it, "txn"), UsedAt: fromTS(getN(it, "used_at"))})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.UsedAt.Equal(b.UsedAt) {
			return a.UsedAt.Before(b.UsedAt)
		}
		if a.PhraseID != b.PhraseID {
			return a.PhraseID < b.PhraseID
		}
		return a.Device < b.Device
	})
	return out, nil
}

// ResetUses forgets a host's uses.
func (s *DynamoDB) ResetUses(ctx context.Context, host string) (int64, error) {
	items, err := s.query(ctx, "USE#"+host)
	if err != nil {
		return 0, err
	}
	for _, it := range items {
		if _, err := s.c.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &s.table, Key: key(getS(it, "pk"), getS(it, "sk"))}); err != nil {
			return 0, err
		}
	}
	return int64(len(items)), nil
}

// RecordIssued adds a certificate to the ledger.
func (s *DynamoDB) RecordIssued(ctx context.Context, c Issued) error {
	if c.Serial == "" {
		return errors.New("certificate has no serial number")
	}
	item := map[string]types.AttributeValue{
		"pk": str("ISSUED"), "sk": str(c.Serial), "serial": str(c.Serial), "host": str(c.Host),
		"provisioner": str(c.Provisioner), "txn": str(c.Txn), "not_before": num(ts(c.NotBefore)),
		"not_after": num(ts(c.NotAfter)), "key_sha256": str(c.KeySHA256),
		"dns_names": str(strings.Join(c.DNSNames, ",")), "recorded_at": num(ts(c.RecordedAt)),
	}
	if s.retention > 0 {
		item[ttlAttr] = num(ts(ledgerExpiry(s.retention, c)))
	}
	_, err := s.c.PutItem(ctx, &dynamodb.PutItemInput{TableName: &s.table, Item: item})
	return err
}

// ListIssued returns the ledger, newest first.
func (s *DynamoDB) ListIssued(ctx context.Context) ([]Issued, error) {
	items, err := s.query(ctx, "ISSUED")
	if err != nil {
		return nil, err
	}
	var out []Issued
	for _, it := range items {
		out = append(out, issuedFromItem(it))
	}
	sortIssued(out)
	return out, nil
}

// GetIssued returns the ledger entry for a serial.
func (s *DynamoDB) GetIssued(ctx context.Context, serial string) (Issued, bool, error) {
	got, err := s.c.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.table, Key: key("ISSUED", serial), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return Issued{}, false, err
	}
	if len(got.Item) == 0 {
		return Issued{}, false, nil
	}
	return issuedFromItem(got.Item), true, nil
}

func issuedFromItem(it map[string]types.AttributeValue) Issued {
	c := Issued{Serial: getS(it, "serial"), Host: getS(it, "host"), Provisioner: getS(it, "provisioner"), Txn: getS(it, "txn"),
		NotBefore: fromTS(getN(it, "not_before")), NotAfter: fromTS(getN(it, "not_after")),
		KeySHA256: getS(it, "key_sha256"), RecordedAt: fromTS(getN(it, "recorded_at"))}
	if names := getS(it, "dns_names"); names != "" {
		c.DNSNames = strings.Split(names, ",")
	}
	return c
}

// deleteIssued removes one ledger row (used by Prune).
func (s *DynamoDB) deleteIssued(ctx context.Context, serial string) error {
	_, err := s.c.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &s.table, Key: key("ISSUED", serial)})
	return err
}

// deleteUse removes one use record (used by Prune).
func (s *DynamoDB) deleteUse(ctx context.Context, phraseID int64, host string) error {
	_, err := s.c.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &s.table, Key: key("USE#"+host, padID(phraseID))})
	return err
}
