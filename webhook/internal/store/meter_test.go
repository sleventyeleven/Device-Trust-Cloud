package store

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/firestore/apiv1/firestorepb"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go/middleware"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// usage is what a store call cost the datastore: how many requests of each kind it
// made, how many items (DynamoDB) or documents (Firestore) those read or scanned,
// and, on DynamoDB, the read capacity units consumed.
type usage struct {
	Ops   map[string]int
	Items int64
	Units float64
}

func (u usage) String() string {
	var names []string
	for n, c := range u.Ops {
		names = append(names, fmt.Sprintf("%s×%d", n, c))
	}
	sort.Strings(names)
	return fmt.Sprintf("%s, %d items, %.1f units", strings.Join(names, " "), u.Items, u.Units)
}

func (u usage) count(op string) int { return u.Ops[op] }

// meter counts datastore requests. A store opened through a meter (see
// openMetered) reports into it.
type meter struct {
	mu sync.Mutex
	u  usage
}

func (m *meter) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.u = usage{}
}

func (m *meter) snapshot() usage {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := usage{Ops: map[string]int{}, Items: m.u.Items, Units: m.u.Units}
	for k, v := range m.u.Ops {
		out.Ops[k] = v
	}
	return out
}

func (m *meter) add(op string, items int64, units float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.u.Ops == nil {
		m.u.Ops = map[string]int{}
	}
	m.u.Ops[op]++
	m.u.Items += items
	m.u.Units += units
}

// measure runs fn and returns what it cost.
func (m *meter) measure(fn func()) usage {
	m.reset()
	fn()
	return m.snapshot()
}

// dynamoMeter returns SDK middleware that counts DynamoDB requests and asks the
// service to report the capacity each read used.
func dynamoMeter(m *meter) []func(*middleware.Stack) error {
	return []func(*middleware.Stack) error{func(st *middleware.Stack) error {
		ask := middleware.InitializeMiddlewareFunc("dtwMeterAsk", func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			switch p := in.Parameters.(type) {
			case *dynamodb.GetItemInput:
				p.ReturnConsumedCapacity = types.ReturnConsumedCapacityTotal
			case *dynamodb.QueryInput:
				p.ReturnConsumedCapacity = types.ReturnConsumedCapacityTotal
			case *dynamodb.ScanInput:
				p.ReturnConsumedCapacity = types.ReturnConsumedCapacityTotal
			}
			return next.HandleInitialize(ctx, in)
		})
		if err := st.Initialize.Add(ask, middleware.After); err != nil {
			return err
		}
		count := middleware.DeserializeMiddlewareFunc("dtwMeterCount", func(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler) (middleware.DeserializeOutput, middleware.Metadata, error) {
			out, md, err := next.HandleDeserialize(ctx, in)
			op := awsmiddleware.GetOperationName(ctx)
			var items int64
			var units float64
			cap := func(c *types.ConsumedCapacity) {
				if c != nil && c.CapacityUnits != nil {
					units = *c.CapacityUnits
				}
			}
			switch r := out.Result.(type) {
			case *dynamodb.ScanOutput:
				items = int64(r.ScannedCount)
				cap(r.ConsumedCapacity)
			case *dynamodb.QueryOutput:
				items = int64(r.ScannedCount)
				cap(r.ConsumedCapacity)
			case *dynamodb.GetItemOutput:
				items = 1
				cap(r.ConsumedCapacity)
			}
			m.add(op, items, units)
			return out, md, err
		})
		return st.Deserialize.Add(count, middleware.Before)
	}}
}

// firestoreMeter dials the emulator itself so it can count the requests, and
// returns the client option to use that connection. Counted: every unary call and
// streamed call by name, and the documents the streams carried.
func firestoreMeter(m *meter, addr string) (option.ClientOption, error) {
	conn, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(emulatorOwner{}),
		grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			m.add(shortMethod(method), 0, 0)
			return invoker(ctx, method, req, reply, cc, opts...)
		}),
		grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			s, err := streamer(ctx, desc, cc, method, opts...)
			if err != nil {
				return nil, err
			}
			m.add(shortMethod(method), 0, 0)
			return &countingStream{ClientStream: s, m: m}, nil
		}))
	if err != nil {
		return nil, err
	}
	return option.WithGRPCConn(conn), nil
}

func shortMethod(full string) string {
	if i := strings.LastIndex(full, "/"); i >= 0 {
		return full[i+1:]
	}
	return full
}

type countingStream struct {
	grpc.ClientStream
	m *meter
}

func (c *countingStream) RecvMsg(msg any) error {
	err := c.ClientStream.RecvMsg(msg)
	if err == nil {
		switch r := msg.(type) {
		case *firestorepb.RunQueryResponse:
			if r.Document != nil {
				c.m.add("doc", 1, 0)
			}
		case *firestorepb.BatchGetDocumentsResponse:
			c.m.add("doc", 1, 0)
		case *firestorepb.RunAggregationQueryResponse:
			c.m.add("aggregation", 1, 0)
		}
	}
	return err
}

// emulatorOwner is the credential the Firestore emulator accepts.
type emulatorOwner struct{}

func (emulatorOwner) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer owner"}, nil
}
func (emulatorOwner) RequireTransportSecurity() bool { return false }

// meteredBackends returns, for each datastore available to this test run, a way to
// open a fresh empty store that reports into a meter. SQLite is not included: a
// local file has no requests to count.
func meteredBackends() []struct {
	name string
	open func(t *testing.T) (Store, *meter)
} {
	type mb = struct {
		name string
		open func(t *testing.T) (Store, *meter)
	}
	var out []mb
	if endpoint := os.Getenv("DTW_TEST_DYNAMODB_ENDPOINT"); endpoint != "" {
		out = append(out, mb{"dynamodb", func(t *testing.T) (Store, *meter) {
			t.Setenv("AWS_ACCESS_KEY_ID", "local")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "local")
			m := &meter{}
			target := fmt.Sprintf("dynamodb://dtwtest%s?region=us-east-1&create=1&endpoint=%s", randomName(), endpoint)
			s, err := openDynamoOpts(target, dynamoMeter(m))
			if err != nil {
				t.Fatalf("open %s: %v", target, err)
			}
			t.Cleanup(func() {
				d := s.(*DynamoDB)
				d.c.DeleteTable(context.Background(), &dynamodb.DeleteTableInput{TableName: &d.table})
			})
			return s, m
		}})
	}
	if addr := os.Getenv("FIRESTORE_EMULATOR_HOST"); addr != "" && os.Getenv("DTW_TEST_FIRESTORE_PROJECT") != "" {
		out = append(out, mb{"firestore", func(t *testing.T) (Store, *meter) {
			m := &meter{}
			opt, err := firestoreMeter(m, addr)
			if err != nil {
				t.Fatal(err)
			}
			// With the variable set the client would dial the emulator itself and
			// ignore our connection.
			t.Setenv("FIRESTORE_EMULATOR_HOST", "")
			target := fmt.Sprintf("firestore://%s/%s?prefix=t%s", os.Getenv("DTW_TEST_FIRESTORE_PROJECT"), firestoreDB(), randomName())
			s, err := openFirestoreOpts(target, opt)
			if err != nil {
				t.Fatalf("open %s: %v", target, err)
			}
			t.Cleanup(func() { cleanupFirestore(t, s.(*Firestore)) })
			return s, m
		}})
	}
	return out
}
