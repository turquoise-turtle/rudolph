package expirystream_test

// The rule expiry stream function (owner approved, 2026-12-09): the fleet Lambda's zip run with
// RUDOLPH_FLEET_MODE=expiry-stream, on the store table's DynamoDB stream (OLD_IMAGE), records a machine rule's expiry
// in the audit trail when DynamoDB's TTL deletes its row. The fleet job remains as the backup for a stream outage.
//
//	h := expirystream.New(client, table, now)  // client: PutItem of *dynamodb.Client (expirystream.Client)
//	resp, err := h.Handle(ctx, event)          // event events.DynamoDBEvent, resp events.DynamoDBEventResponse
//
// For each record it writes ruleexpiry.PutItemInput(table, <machine id>, <old image>) when, and only when:
//   - eventName is REMOVE;
//   - userIdentity is the TTL service: type "Service", principalId "dynamodb.amazonaws.com" (an admin's delete is not
//     an expiry, and whether the event source mapping can filter on userIdentity is unclear, so the handler checks);
//   - the old image's PK is `MachineRules#<machine id>` with a machine ID, and the image decodes as a
//     machinerules.MachineRuleRow;
//   - ruleexpiry.Expired(row, at), where at is the record's ApproximateCreationDateTime, or now() when the record has
//     none.
//
// Every other record is skipped, without a write and without a failure. A put refused because the entry exists
// (ConditionalCheckFailedException: the fleet job or an earlier delivery wrote it) is success. Any other failed put
// fails that record: its SequenceNumber goes in BatchItemFailures, the batch's other records are still processed, and
// Handle returns a non-nil error once the batch is done (owner decision on cost, 2026-12-09: no alarm of its own). The
// error is what makes Lambda count the invocation in Errors, so the existing lambda_errors alarm, which includes this
// function, pages. With an error the Go runtime sends Lambda the error, not the response, so Lambda treats the batch as
// failed and retries it whole (bisected, as the mapping sets bisect_batch_on_function_error) up to its retry limit;
// records already recorded are put again and refused by the conditional put, so the retry is harmless. A batch
// without a failed record returns a nil error.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/airbnb/rudolph/internal/expirystream"
	"github.com/airbnb/rudolph/internal/ruleexpiry"
	rudolphdynamodb "github.com/airbnb/rudolph/pkg/dynamodb"
	"github.com/airbnb/rudolph/pkg/model/machinerules"
	"github.com/airbnb/rudolph/pkg/model/rules"
	rudolphtypes "github.com/airbnb/rudolph/pkg/types"
)

const (
	table     = "test_rudolph_store"
	machineID = "0A11CE00-1111-4111-8111-00000000BEEF"
	otherMac  = "0A11CE00-1111-4111-8111-00000000CAFE"
	signingID = "ABCDE12345:com.example.tool"
	binary    = "f1ee7000f1ee7000f1ee7000f1ee7000f1ee7000f1ee7000f1ee7000f1ee7001"
)

var (
	ctx    = context.Background()
	expiry = time.Date(2026, 11, 21, 4, 11, 11, 0, time.UTC)
	// TTL deleted the row in production less than two hours after the expiry.
	deleted = expiry.Add(97 * time.Minute)
	// The function's clock, later than any record: the decision must rest on the record's own time.
	now = expiry.Add(3 * time.Hour)
)

func ruleRow(id string, mutate ...func(*machinerules.MachineRuleRow)) machinerules.MachineRuleRow {
	r := machinerules.MachineRuleRow{
		PrimaryKey: rudolphdynamodb.PrimaryKey{
			PartitionKey: machinerules.MachineRulesPK(id),
			SortKey:      rules.RuleSortKeyFromTypeIdentifier(signingID, rudolphtypes.RuleTypeSigningID),
		},
		SantaRule:    rules.SantaRule{RuleType: rudolphtypes.RuleTypeSigningID, Policy: rudolphtypes.RulePolicyAllowlist, Identifier: signingID},
		Description:  "temporary allow",
		ExpiresAfter: expiry.Unix(),
	}
	for _, m := range mutate {
		m(&r)
	}
	return r
}

// streamImage converts an item as the SDK stores it to the stream's representation, as Lambda delivers it.
func streamImage(t *testing.T, item map[string]types.AttributeValue) map[string]events.DynamoDBAttributeValue {
	t.Helper()
	out := map[string]events.DynamoDBAttributeValue{}
	for k, v := range item {
		out[k] = streamValue(t, v)
	}
	return out
}

func streamValue(t *testing.T, v types.AttributeValue) events.DynamoDBAttributeValue {
	t.Helper()
	switch v := v.(type) {
	case *types.AttributeValueMemberS:
		return events.NewStringAttribute(v.Value)
	case *types.AttributeValueMemberN:
		return events.NewNumberAttribute(v.Value)
	case *types.AttributeValueMemberBOOL:
		return events.NewBooleanAttribute(v.Value)
	case *types.AttributeValueMemberB:
		return events.NewBinaryAttribute(v.Value)
	case *types.AttributeValueMemberNULL:
		return events.NewNullAttribute()
	case *types.AttributeValueMemberSS:
		return events.NewStringSetAttribute(v.Value)
	case *types.AttributeValueMemberNS:
		return events.NewNumberSetAttribute(v.Value)
	case *types.AttributeValueMemberL:
		var l []events.DynamoDBAttributeValue
		for _, e := range v.Value {
			l = append(l, streamValue(t, e))
		}
		return events.NewListAttribute(l)
	case *types.AttributeValueMemberM:
		m := map[string]events.DynamoDBAttributeValue{}
		for k, e := range v.Value {
			m[k] = streamValue(t, e)
		}
		return events.NewMapAttribute(m)
	}
	t.Fatalf("no stream form for %T", v)
	return events.DynamoDBAttributeValue{}
}

func rowImage(t *testing.T, r machinerules.MachineRuleRow) map[string]events.DynamoDBAttributeValue {
	t.Helper()
	item, err := attributevalue.MarshalMap(r)
	if err != nil {
		t.Fatal(err)
	}
	return streamImage(t, item)
}

var ttl = &events.DynamoDBUserIdentity{Type: "Service", PrincipalID: "dynamodb.amazonaws.com"}

// record is a stream record of a REMOVE by TTL of the item image, created at at.
func record(seq string, image map[string]events.DynamoDBAttributeValue, at time.Time) events.DynamoDBEventRecord {
	keys := map[string]events.DynamoDBAttributeValue{}
	for _, k := range []string{"PK", "SK"} {
		if v, ok := image[k]; ok {
			keys[k] = v
		}
	}
	return events.DynamoDBEventRecord{
		AWSRegion:      "us-east-1",
		EventID:        "event-" + seq,
		EventName:      string(events.DynamoDBOperationTypeRemove),
		EventSource:    "aws:dynamodb",
		EventVersion:   "1.1",
		EventSourceArn: "arn:aws:dynamodb:us-east-1:123456789012:table/test_rudolph_store/stream/2026-12-09T00:00:00.000",
		UserIdentity:   ttl,
		Change: events.DynamoDBStreamRecord{
			ApproximateCreationDateTime: events.SecondsEpochTime{Time: at},
			Keys:                        keys,
			OldImage:                    image,
			SequenceNumber:              seq,
			SizeBytes:                   200,
			StreamViewType:              string(events.DynamoDBStreamViewTypeOldImage),
		},
	}
}

func ttlRemove(t *testing.T, seq string, r machinerules.MachineRuleRow) events.DynamoDBEventRecord {
	t.Helper()
	return record(seq, rowImage(t, r), deleted)
}

func batch(records ...events.DynamoDBEventRecord) events.DynamoDBEvent {
	return events.DynamoDBEvent{Records: records}
}

// fakeClient records every PutItem; fail decides the answer to each.
type fakeClient struct {
	mu   sync.Mutex
	puts []*dynamodb.PutItemInput
	fail func(in *dynamodb.PutItemInput) error
}

func (c *fakeClient) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	c.mu.Lock()
	c.puts = append(c.puts, in)
	c.mu.Unlock()
	if c.fail != nil {
		if err := c.fail(in); err != nil {
			return nil, err
		}
	}
	return &dynamodb.PutItemOutput{}, nil
}

var _ expirystream.Client = (*fakeClient)(nil)

// handle runs a batch in which no put fails: no error.
func handle(t *testing.T, c *fakeClient, event events.DynamoDBEvent) events.DynamoDBEventResponse {
	t.Helper()
	resp, err := expirystream.New(c, table, func() time.Time { return now }).Handle(ctx, event)
	if err != nil {
		t.Fatalf("Handle returned an error (%v) for a batch in which nothing failed: lambda_errors would page for nothing", err)
	}
	return resp
}

// handleFailing runs a batch in which a put fails: the error that makes Lambda count the invocation in Errors.
func handleFailing(t *testing.T, c *fakeClient, event events.DynamoDBEvent) events.DynamoDBEventResponse {
	t.Helper()
	resp, err := expirystream.New(c, table, func() time.Time { return now }).Handle(ctx, event)
	if err == nil {
		t.Error("Handle returned no error although a record was not recorded: Lambda would not count it in Errors, and lambda_errors would not page")
	}
	return resp
}

func want(t *testing.T, id string, r machinerules.MachineRuleRow) *dynamodb.PutItemInput {
	t.Helper()
	in, err := ruleexpiry.PutItemInput(table, id, r)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func s(item map[string]types.AttributeValue, name string) string {
	if v, ok := item[name].(*types.AttributeValueMemberS); ok {
		return v.Value
	}
	return ""
}

// A TTL delete of an expired machine rule puts exactly the entry the fleet job would put for that row.
func TestHandle_TTLDeleteOfAnExpiredRuleRecordsTheFleetJobsEntry(t *testing.T) {
	c := &fakeClient{}
	r := ruleRow(machineID)
	resp := handle(t, c, batch(ttlRemove(t, "1000", r)))
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("BatchItemFailures %v, want none", resp.BatchItemFailures)
	}
	if len(c.puts) != 1 {
		t.Fatalf("%d PutItem calls, want 1", len(c.puts))
	}
	if got, w := c.puts[0], want(t, machineID, r); !reflect.DeepEqual(got, w) {
		t.Errorf("the stream put\n %#v\nnot the fleet job's entry\n %#v", got.Item, w.Item)
	}
	if got := s(c.puts[0].Item, "Target"); got != "machine:"+machineID {
		t.Errorf("target %q, want machine:%s", got, machineID)
	}
}

// A record of a delivery that came back is put again, identically; the conditional put keeps one entry.
func TestHandle_ReplayPutsTheSameRequest(t *testing.T) {
	c := &fakeClient{}
	r := ruleRow(machineID)
	event := batch(ttlRemove(t, "1000", r))
	handle(t, c, event)
	handle(t, c, event)
	if len(c.puts) != 2 {
		t.Fatalf("%d PutItem calls for two deliveries, want 2", len(c.puts))
	}
	if !reflect.DeepEqual(c.puts[0], c.puts[1]) {
		t.Errorf("a replayed record put a different request:\n %#v\n %#v", c.puts[0].Item, c.puts[1].Item)
	}
}

func TestHandle_EntryThatExistsIsSuccess(t *testing.T) {
	c := &fakeClient{fail: func(*dynamodb.PutItemInput) error {
		return &types.ConditionalCheckFailedException{Message: aws.String("The conditional request failed")}
	}}
	resp := handle(t, c, batch(ttlRemove(t, "1000", ruleRow(machineID))))
	if len(c.puts) != 1 {
		t.Fatalf("%d PutItem calls, want 1", len(c.puts))
	}
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("BatchItemFailures %v: an entry the fleet job or an earlier delivery wrote is not a failure", resp.BatchItemFailures)
	}
}

// One failed put fails its record, and the invocation; the records before and after it are still recorded.
func TestHandle_FailedPutFailsThatRecordOnly(t *testing.T) {
	first := ruleRow(machineID)
	failing := ruleRow(otherMac)
	third := ruleRow(machineID, func(r *machinerules.MachineRuleRow) {
		r.RuleType = rudolphtypes.RuleTypeBinary
		r.Identifier = binary
		r.SortKey = rules.RuleSortKeyFromTypeIdentifier(binary, rudolphtypes.RuleTypeBinary)
	})
	c := &fakeClient{fail: func(in *dynamodb.PutItemInput) error {
		if s(in.Item, "Target") == "machine:"+otherMac {
			return errors.New("injected PutItem failure")
		}
		return nil
	}}
	resp := handleFailing(t, c, batch(
		ttlRemove(t, "49600000000000000000000000001", first),
		ttlRemove(t, "49600000000000000000000000002", failing),
		ttlRemove(t, "49600000000000000000000000003", third),
	))
	wantFailures := []events.DynamoDBBatchItemFailure{{ItemIdentifier: "49600000000000000000000000002"}}
	if !reflect.DeepEqual(resp.BatchItemFailures, wantFailures) {
		t.Errorf("BatchItemFailures %v, want exactly the failed record's sequence number %v", resp.BatchItemFailures, wantFailures)
	}
	put := map[string]bool{}
	for _, in := range c.puts {
		put[s(in.Item, "Summary")+" "+s(in.Item, "Target")] = true
	}
	for name, r := range map[string]machinerules.MachineRuleRow{"first": first, "third": third} {
		w := want(t, machineID, r)
		if !put[s(w.Item, "Summary")+" "+s(w.Item, "Target")] {
			t.Errorf("the %s record, after or before the failed one, was not recorded", name)
		}
	}
	if len(c.puts) != 3 {
		t.Errorf("%d PutItem calls, want 3 (one a record)", len(c.puts))
	}
}

// Everything that is not a TTL delete of an expired machine rule is skipped: no put, no failure.
func TestHandle_SkipsWhatIsNotAnExpiry(t *testing.T) {
	expired := ruleRow(machineID)
	image := func(r machinerules.MachineRuleRow) map[string]events.DynamoDBAttributeValue { return rowImage(t, r) }
	with := func(mutate func(*events.DynamoDBEventRecord)) events.DynamoDBEventRecord {
		rec := ttlRemove(t, "1000", expired)
		mutate(&rec)
		return rec
	}
	sensorData := map[string]events.DynamoDBAttributeValue{
		"PK":           events.NewStringAttribute("Machine#" + machineID),
		"SK":           events.NewStringAttribute("SensorData"),
		"DataType":     events.NewStringAttribute("SensorData"),
		"ExpiresAfter": events.NewNumberAttribute("1795234271"),
	}
	globalRule := image(expired)
	globalRule["PK"] = events.NewStringAttribute("GlobalRules")
	lookalike := image(expired)
	lookalike["PK"] = events.NewStringAttribute("MachineRulesX#" + machineID)
	noMachine := image(expired)
	noMachine["PK"] = events.NewStringAttribute("MachineRules#")
	badExpiry := image(expired)
	badExpiry["ExpiresAfter"] = events.NewStringAttribute("soon")

	for name, rec := range map[string]events.DynamoDBEventRecord{
		"an INSERT": with(func(r *events.DynamoDBEventRecord) {
			r.EventName = string(events.DynamoDBOperationTypeInsert)
			r.UserIdentity = nil
			r.Change.NewImage, r.Change.OldImage = r.Change.OldImage, nil
		}),
		"a MODIFY": with(func(r *events.DynamoDBEventRecord) {
			r.EventName = string(events.DynamoDBOperationTypeModify)
			r.UserIdentity = nil
			r.Change.NewImage = r.Change.OldImage
		}),
		"a MODIFY claiming the TTL service":    with(func(r *events.DynamoDBEventRecord) { r.EventName = string(events.DynamoDBOperationTypeModify) }),
		"a REMOVE by a user (no userIdentity)": with(func(r *events.DynamoDBEventRecord) { r.UserIdentity = nil }),
		"a REMOVE by another service": with(func(r *events.DynamoDBEventRecord) {
			r.UserIdentity = &events.DynamoDBUserIdentity{Type: "Service", PrincipalID: "example.amazonaws.com"}
		}),
		"a REMOVE with the TTL principal but not type Service": with(func(r *events.DynamoDBEventRecord) {
			r.UserIdentity = &events.DynamoDBUserIdentity{Type: "User", PrincipalID: "dynamodb.amazonaws.com"}
		}),
		"a TTL REMOVE of a sensor data row":                record("1000", sensorData, deleted),
		"a TTL REMOVE of a global rule row":                record("1000", globalRule, deleted),
		"a TTL REMOVE in a MachineRulesX# partition":       record("1000", lookalike, deleted),
		"a TTL REMOVE in a partition without a machine ID": record("1000", noMachine, deleted),
		"a TTL REMOVE of a permanent rule":                 ttlRemove(t, "1000", ruleRow(machineID, func(r *machinerules.MachineRuleRow) { r.ExpiresAfter = 0 })),
		"a TTL REMOVE of a rule marked DeleteOnNextSync":   ttlRemove(t, "1000", ruleRow(machineID, func(r *machinerules.MachineRuleRow) { r.DeleteOnNextSync = true })),
		"a TTL REMOVE of a rule with Policy REMOVE":        ttlRemove(t, "1000", ruleRow(machineID, func(r *machinerules.MachineRuleRow) { r.Policy = rudolphtypes.RulePolicyRemove })),
		"a TTL REMOVE before the rule's expiry":            record("1000", image(expired), expiry.Add(-time.Minute)),
		"a TTL REMOVE whose image does not decode":         record("1000", badExpiry, deleted),
		"a REMOVE without an old image":                    with(func(r *events.DynamoDBEventRecord) { r.Change.OldImage = nil }),
	} {
		c := &fakeClient{}
		resp := handle(t, c, batch(rec))
		if len(c.puts) != 0 {
			t.Errorf("%s: %d PutItem calls, want none: %v", name, len(c.puts), c.puts[0].Item)
		}
		if len(resp.BatchItemFailures) != 0 {
			t.Errorf("%s: BatchItemFailures %v, want none: a record that is not an expiry is skipped, not retried", name, resp.BatchItemFailures)
		}
	}
}

// Without ApproximateCreationDateTime the function's clock decides whether the rule had expired.
func TestHandle_RecordWithoutCreationTimeUsesTheClock(t *testing.T) {
	r := ruleRow(machineID)
	rec := record("1000", rowImage(t, r), time.Time{})
	c := &fakeClient{}
	handle(t, c, batch(rec))
	if len(c.puts) != 1 {
		t.Errorf("%d PutItem calls for an expired rule's record without a creation time, want 1", len(c.puts))
	}

	later := ruleRow(machineID, func(r *machinerules.MachineRuleRow) { r.ExpiresAfter = now.Add(time.Hour).Unix() })
	c = &fakeClient{}
	handle(t, c, batch(record("1000", rowImage(t, later), time.Time{})))
	if len(c.puts) != 0 {
		t.Errorf("%d PutItem calls for a rule that expires after the clock's time, want none", len(c.puts))
	}
}

// A skipped record between two expiries changes nothing for them.
func TestHandle_MixedBatch(t *testing.T) {
	a := ruleRow(machineID)
	b := ruleRow(otherMac)
	insert := ttlRemove(t, "2", a)
	insert.EventName = string(events.DynamoDBOperationTypeInsert)
	insert.UserIdentity = nil
	insert.Change.NewImage, insert.Change.OldImage = insert.Change.OldImage, nil
	c := &fakeClient{}
	resp := handle(t, c, batch(ttlRemove(t, "1", a), insert, ttlRemove(t, "3", b)))
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("BatchItemFailures %v, want none", resp.BatchItemFailures)
	}
	if len(c.puts) != 2 {
		t.Fatalf("%d PutItem calls, want 2", len(c.puts))
	}
	if !reflect.DeepEqual(c.puts[0], want(t, machineID, a)) || !reflect.DeepEqual(c.puts[1], want(t, otherMac, b)) {
		t.Error("the batch's two expiries were not put as the fleet job's entries, in order")
	}
}

// An event as Lambda delivers it, decoded from JSON: numbers as strings, the creation time in epoch seconds.
func TestHandle_EventDecodedFromJSON(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "ttl_remove.json"))
	if err != nil {
		t.Fatal(err)
	}
	var event events.DynamoDBEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		t.Fatal(err)
	}
	if len(event.Records) != 2 {
		t.Fatalf("fixture has %d records, want 2", len(event.Records))
	}
	c := &fakeClient{}
	resp := handle(t, c, event)
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("BatchItemFailures %v, want none", resp.BatchItemFailures)
	}
	if len(c.puts) != 1 {
		t.Fatalf("%d PutItem calls, want 1 (the TTL delete; the admin's delete is skipped)", len(c.puts))
	}
	r := ruleRow(machineID, func(r *machinerules.MachineRuleRow) { r.CollectAllowedEvents = true })
	if got, w := c.puts[0], want(t, machineID, r); !reflect.DeepEqual(got, w) {
		t.Errorf("the stream put\n %#v\nnot the fleet job's entry\n %#v", got.Item, w.Item)
	}
	if got := s(c.puts[0].Item, "Summary"); !strings.HasSuffix(got, "expired 2026-11-21T04:11:11Z") {
		t.Errorf("summary %q, want it to end with the expiry", got)
	}
}
