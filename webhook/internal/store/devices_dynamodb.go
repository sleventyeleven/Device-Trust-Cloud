package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/allowlist"
)

// Device records in the table (see the layout in the DynamoDB comment):
//
//	DEVICE    / <host>     host, serial, note
//	DEVSERIAL / <serial>   host   (makes the serial number unique)
//
// The hot path, GetDevice, is one strongly consistent GetItem on the first. The
// second exists only so two hosts cannot share a serial; both are written in one
// transaction. Listing is a Query on the DEVICE partition, which holds nothing else.

var _ Devices = (*DynamoDB)(nil)

const (
	devicePK = "DEVICE"
	serialPK = "DEVSERIAL"

	// A write that races another write to the same host starts over; this many
	// tries is far more than any real contention needs.
	deviceWriteTries = 12
)

func deviceFromItem(it map[string]types.AttributeValue) allowlist.Device {
	return allowlist.Device{Hostname: getS(it, "host"), Serial: getS(it, "serial"), Note: getS(it, "note")}
}

func (s *DynamoDB) getDeviceItem(ctx context.Context, host string) (map[string]types.AttributeValue, error) {
	got, err := s.c.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.table, Key: key(devicePK, host), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return nil, err
	}
	return got.Item, nil
}

// GetDevice returns the device with the hostname: one consistent GetItem.
func (s *DynamoDB) GetDevice(ctx context.Context, hostname string) (allowlist.Device, bool, error) {
	host, ok := normHost(hostname)
	if !ok {
		return allowlist.Device{}, false, nil
	}
	it, err := s.getDeviceItem(ctx, host)
	if err != nil || len(it) == 0 {
		return allowlist.Device{}, false, err
	}
	return deviceFromItem(it), true, nil
}

// PutDevice adds the device or replaces the record for its hostname.
func (s *DynamoDB) PutDevice(ctx context.Context, d allowlist.Device) error {
	d, err := PrepareDevice(d)
	if err != nil {
		return err
	}
	for try := 0; try < deviceWriteTries; try++ {
		cur, err := s.getDeviceItem(ctx, d.Hostname)
		if err != nil {
			return err
		}
		oldSerial := getS(cur, "serial")

		hostVal := map[string]types.AttributeValue{":h": str(d.Hostname)}
		devCond := aws.String("attribute_not_exists(pk)")
		var devVals map[string]types.AttributeValue
		if len(cur) > 0 {
			devCond = aws.String("serial = :old")
			devVals = map[string]types.AttributeValue{":old": str(oldSerial)}
		}
		items := []types.TransactWriteItem{
			{Put: &types.Put{TableName: &s.table, ConditionExpression: devCond, ExpressionAttributeValues: devVals,
				Item: map[string]types.AttributeValue{"pk": str(devicePK), "sk": str(d.Hostname), "host": str(d.Hostname),
					"serial": str(d.Serial), "note": str(d.Note)}}},
			{Put: &types.Put{TableName: &s.table, ConditionExpression: aws.String("attribute_not_exists(pk) OR #h = :h"),
				ExpressionAttributeNames:  map[string]string{"#h": "host"},
				ExpressionAttributeValues: hostVal,
				Item:                      map[string]types.AttributeValue{"pk": str(serialPK), "sk": str(d.Serial), "host": str(d.Hostname)}}},
		}
		if len(cur) > 0 && oldSerial != d.Serial {
			items = append(items, types.TransactWriteItem{Delete: &types.Delete{TableName: &s.table, Key: key(serialPK, oldSerial),
				ConditionExpression: aws.String("#h = :h"), ExpressionAttributeNames: map[string]string{"#h": "host"}, ExpressionAttributeValues: hostVal}})
		}
		_, err = s.c.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
		switch {
		case err == nil:
			return nil
		case condFailed(err, 0), condFailed(err, 2), isTxConflict(err):
			if err := pause(ctx, try); err != nil {
				return err
			}
			continue // the host's record changed under us: read it again
		case condFailed(err, 1):
			return ErrSerialInUse
		default:
			return err
		}
	}
	return fmt.Errorf("device %s: too many concurrent changes, try again", d.Hostname)
}

// isTxConflict reports a transaction cancelled because another one touched the
// same items at the same time.
func isTxConflict(err error) bool {
	var tx *types.TransactionCanceledException
	if errors.As(err, &tx) {
		for _, r := range tx.CancellationReasons {
			if c := aws.ToString(r.Code); c == "TransactionConflict" {
				return true
			}
		}
	}
	var inProg *types.TransactionInProgressException
	return errors.As(err, &inProg)
}

// DeleteDevice removes a host's record and reports whether there was one.
func (s *DynamoDB) DeleteDevice(ctx context.Context, hostname string) (bool, error) {
	host, ok := normHost(hostname)
	if !ok {
		return false, nil
	}
	for try := 0; try < deviceWriteTries; try++ {
		cur, err := s.getDeviceItem(ctx, host)
		if err != nil || len(cur) == 0 {
			return false, err
		}
		serial := getS(cur, "serial")
		_, err = s.c.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
			{Delete: &types.Delete{TableName: &s.table, Key: key(devicePK, host),
				ConditionExpression: aws.String("serial = :s"), ExpressionAttributeValues: map[string]types.AttributeValue{":s": str(serial)}}},
			{Delete: &types.Delete{TableName: &s.table, Key: key(serialPK, serial)}},
		}})
		switch {
		case err == nil:
			return true, nil
		case condFailed(err, 0), isTxConflict(err):
			if err := pause(ctx, try); err != nil {
				return false, err
			}
			continue
		default:
			return false, err
		}
	}
	return false, fmt.Errorf("device %s: too many concurrent changes, try again", host)
}

// ListDevices returns up to limit devices ordered by hostname, after the hostname given.
func (s *DynamoDB) ListDevices(ctx context.Context, after string, limit int) ([]allowlist.Device, error) {
	in := &dynamodb.QueryInput{
		TableName:                 &s.table,
		KeyConditionExpression:    aws.String("pk = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": str(devicePK)},
		ConsistentRead:            aws.Bool(true),
	}
	if after != "" {
		in.ExclusiveStartKey = key(devicePK, after)
	}
	if limit > 0 {
		in.Limit = aws.Int32(int32(min(limit, math.MaxInt32)))
	}
	var out []allowlist.Device
	for {
		page, err := s.c.Query(ctx, in)
		if err != nil {
			return nil, err
		}
		for _, it := range page.Items {
			out = append(out, deviceFromItem(it))
		}
		if limit > 0 && len(out) >= limit || len(page.LastEvaluatedKey) == 0 {
			return out, nil
		}
		in.ExclusiveStartKey = page.LastEvaluatedKey
	}
}

// CountDevices returns how many devices there are.
func (s *DynamoDB) CountDevices(ctx context.Context) (int64, error) {
	in := &dynamodb.QueryInput{
		TableName:                 &s.table,
		KeyConditionExpression:    aws.String("pk = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": str(devicePK)},
		ConsistentRead:            aws.Bool(true),
		Select:                    types.SelectCount,
	}
	var n int64
	for {
		page, err := s.c.Query(ctx, in)
		if err != nil {
			return 0, err
		}
		n += int64(page.Count)
		if len(page.LastEvaluatedKey) == 0 {
			return n, nil
		}
		in.ExclusiveStartKey = page.LastEvaluatedKey
	}
}

// pause waits a little, a bit longer each try and never the same twice, before a
// write that lost a race to another writer is repeated.
func pause(ctx context.Context, try int) error {
	d := time.Duration(5*(try+1)+rand.IntN(10*(try+1))) * time.Millisecond
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
