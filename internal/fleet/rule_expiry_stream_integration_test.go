//go:build integration

package fleet_test

// The fleet job and the rule expiry stream function write one entry between them (owner approved, 2026-12-09). The
// stream function (internal/expirystream) records an expiry when DynamoDB's TTL deletes the row; the job records the
// expiries of rows TTL has not deleted yet, which after a stream outage includes those the stream missed. Both put the
// same item under the same key, so whichever puts second is refused by the conditional put and counts the expiry as
// already recorded: the job's log says `recorded=0 already_recorded=1`, the stream reports no failure.

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/airbnb/rudolph/internal/expirystream"
	"github.com/airbnb/rudolph/internal/fleet"
	"github.com/airbnb/rudolph/internal/ruleexpiry"
	"github.com/airbnb/rudolph/internal/testutil/ddblocal"
	"github.com/airbnb/rudolph/pkg/model/machinerules"
	rudolphtypes "github.com/airbnb/rudolph/pkg/types"
)

// auditOutcomes is a client for both writers over DynamoDB Local that records each audit put and whether DynamoDB
// accepted it or refused it because the entry exists.
type auditOutcomes struct {
	*recorder
	mu       sync.Mutex
	puts     []*dynamodb.PutItemInput
	refused  int
	accepted int
}

func (a *auditOutcomes) PutItem(ctx context.Context, in *dynamodb.PutItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	out, err := a.recorder.PutItem(ctx, in, optFns...)
	if strings.HasPrefix(s(in.Item, "PK"), "Audit#") {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.puts = append(a.puts, in)
		var exists *types.ConditionalCheckFailedException
		switch {
		case err == nil:
			a.accepted++
		case errors.As(err, &exists):
			a.refused++
		}
	}
	return out, err
}

var (
	_ fleet.Client        = (*auditOutcomes)(nil)
	_ expirystream.Client = (*auditOutcomes)(nil)
)

func toStream(t *testing.T, v types.AttributeValue) events.DynamoDBAttributeValue {
	t.Helper()
	switch v := v.(type) {
	case *types.AttributeValueMemberS:
		return events.NewStringAttribute(v.Value)
	case *types.AttributeValueMemberN:
		return events.NewNumberAttribute(v.Value)
	case *types.AttributeValueMemberBOOL:
		return events.NewBooleanAttribute(v.Value)
	}
	t.Fatalf("no stream form for %T in a machine rule row", v)
	return events.DynamoDBAttributeValue{}
}

// ttlDelete is the stream record DynamoDB writes when TTL deletes the rule's row, at.
func ttlDelete(t *testing.T, r machineRule, at time.Time) events.DynamoDBEvent {
	t.Helper()
	image := map[string]events.DynamoDBAttributeValue{}
	for k, v := range r.item(t) {
		image[k] = toStream(t, v)
	}
	return events.DynamoDBEvent{Records: []events.DynamoDBEventRecord{{
		EventID:        "1",
		EventName:      "REMOVE",
		EventSource:    "aws:dynamodb",
		EventVersion:   "1.1",
		AWSRegion:      "us-east-1",
		EventSourceArn: "arn:aws:dynamodb:us-east-1:123456789012:table/" + ddblocal.TableName + "/stream/2026-12-09T00:00:00.000",
		UserIdentity:   &events.DynamoDBUserIdentity{Type: "Service", PrincipalID: "dynamodb.amazonaws.com"},
		Change: events.DynamoDBStreamRecord{
			ApproximateCreationDateTime: events.SecondsEpochTime{Time: at},
			Keys:                        map[string]events.DynamoDBAttributeValue{"PK": image["PK"], "SK": image["SK"]},
			OldImage:                    image,
			SequenceNumber:              "1000",
			StreamViewType:              "OLD_IMAGE",
		},
	}}}
}

// captureLog collects what the standard logger writes while f runs.
func captureLog(t *testing.T, f func()) string {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	f()
	return buf.String()
}

func streamHandle(t *testing.T, client expirystream.Client, event events.DynamoDBEvent) events.DynamoDBEventResponse {
	t.Helper()
	resp, err := expirystream.New(client, ddblocal.TableName, func() time.Time { return now }).Handle(ctx, event)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func expiredRule() machineRule {
	return machineRule{machine: machineID(1), ruleType: rudolphtypes.RuleTypeSigningID, identifier: signingID,
		policy: rudolphtypes.RulePolicyAllowlist, expires: now.Add(-3 * time.Hour).Truncate(time.Second), description: "temporary allow"}
}

// The stream records the expiry first (TTL deleted the row, and in this test the row is put back to stand for a row
// the job reads before TTL's delete is visible to it); the job's run then puts the very same request, DynamoDB
// refuses it, and the job counts the expiry as already recorded.
func TestRuleExpire_StreamFirstThenTheJobFindsItRecorded(t *testing.T) {
	reset(t)
	seed(t, mac{id: machineID(1), hostname: "a"})
	rule := expiredRule()
	machineRules(t, rule)

	stream := &auditOutcomes{recorder: newRecorder(t)}
	resp := streamHandle(t, stream, ttlDelete(t, rule, rule.expires.Add(97*time.Minute)))
	if len(resp.BatchItemFailures) != 0 || stream.accepted != 1 {
		t.Fatalf("the stream: BatchItemFailures %v, %d puts accepted; want none and 1", resp.BatchItemFailures, stream.accepted)
	}

	job := &auditOutcomes{recorder: newRecorder(t)}
	var runErr error
	logged := captureLog(t, func() {
		runErr = fleet.Run(ctx, fleet.Options{Client: job, Table: ddblocal.EventsTableName, StoreTable: ddblocal.TableName, Now: func() time.Time { return now }})
	})
	if runErr != nil {
		t.Fatalf("the job's run: %v", runErr)
	}
	if job.accepted != 0 || job.refused != 1 {
		t.Errorf("the job's audit puts: %d accepted, %d refused; want 0 and 1 (the stream's entry is the job's own)", job.accepted, job.refused)
	}
	if !strings.Contains(logged, "recorded=0 already_recorded=1 failed=0") {
		t.Errorf("the job's log does not count the expiry as already recorded:\n%s", logged)
	}
	if len(stream.puts) == 1 && len(job.puts) == 1 && !reflect.DeepEqual(stream.puts[0], job.puts[0]) {
		t.Errorf("the stream and the job put different requests for the same expiry:\nstream %#v\njob    %#v", stream.puts[0].Item, job.puts[0].Item)
	}
	if entries := expireEntries(t, now.AddDate(0, 0, -7)); len(entries) != 1 {
		t.Errorf("%d rule.expire entries, want 1:%s", len(entries), describeEntries(entries))
	}
}

// The job records the expiry first (the stream was down, or TTL had not deleted the row yet); the stream's record,
// when it comes, is refused and is no failure.
func TestRuleExpire_JobFirstThenTheStreamFindsItRecorded(t *testing.T) {
	reset(t)
	seed(t, mac{id: machineID(1), hostname: "a"})
	rule := expiredRule()
	machineRules(t, rule)

	job := &auditOutcomes{recorder: newRecorder(t)}
	if err := fleet.Run(ctx, fleet.Options{Client: job, Table: ddblocal.EventsTableName, StoreTable: ddblocal.TableName, Now: func() time.Time { return now }}); err != nil {
		t.Fatal(err)
	}
	if job.accepted != 1 {
		t.Fatalf("the job's run accepted %d audit puts, want 1", job.accepted)
	}

	stream := &auditOutcomes{recorder: newRecorder(t)}
	resp := streamHandle(t, stream, ttlDelete(t, rule, now.Add(time.Hour)))
	if len(resp.BatchItemFailures) != 0 {
		t.Errorf("BatchItemFailures %v, want none: the entry the job wrote is the stream's own", resp.BatchItemFailures)
	}
	if stream.accepted != 0 || stream.refused != 1 {
		t.Errorf("the stream's puts: %d accepted, %d refused; want 0 and 1", stream.accepted, stream.refused)
	}
	if len(stream.puts) == 1 && !reflect.DeepEqual(stream.puts[0], job.puts[0]) {
		t.Errorf("the stream and the job put different requests:\nstream %#v\njob    %#v", stream.puts[0].Item, job.puts[0].Item)
	}
	if entries := expireEntries(t, now.AddDate(0, 0, -7)); len(entries) != 1 {
		t.Errorf("%d rule.expire entries, want 1:%s", len(entries), describeEntries(entries))
	}
}

// What the job puts for a row is ruleexpiry.PutItemInput of that row, request for request.
func TestRuleExpire_TheJobPutsTheSharedEntry(t *testing.T) {
	reset(t)
	seed(t, mac{id: machineID(1), hostname: "a"})
	rule := expiredRule()
	machineRules(t, rule)
	job := &auditOutcomes{recorder: newRecorder(t)}
	if err := fleet.Run(ctx, fleet.Options{Client: job, Table: ddblocal.EventsTableName, StoreTable: ddblocal.TableName, Now: func() time.Time { return now }}); err != nil {
		t.Fatal(err)
	}
	if len(job.puts) != 1 {
		t.Fatalf("%d audit puts, want 1", len(job.puts))
	}
	row := machinerules.MachineRuleRow{ExpiresAfter: rule.expires.Unix(), Description: rule.description}
	row.PartitionKey = machinerules.MachineRulesPK(rule.machine)
	row.SortKey = rule.sk()
	row.RuleType, row.Policy, row.Identifier = rule.ruleType, rule.policy, rule.identifier
	w, err := ruleexpiry.PutItemInput(ddblocal.TableName, rule.machine, row)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(job.puts[0], w) {
		t.Errorf("the job put\n %#v\nnot ruleexpiry.PutItemInput's\n %#v", job.puts[0].Item, w.Item)
	}
	if aws.ToString(job.puts[0].TableName) != ddblocal.TableName {
		t.Errorf("table %q", aws.ToString(job.puts[0].TableName))
	}
}
