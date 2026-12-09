// Package expirystream is the rule expiry stream function: the fleet Lambda's binary run with
// RUDOLPH_FLEET_MODE=expiry-stream on the store table's DynamoDB stream. DynamoDB's TTL deletes an expired machine
// rule's row soon after its expiry (less than two hours in production), long before the daily fleet job could find it,
// so the delete itself is the only reliable sign of the expiry. The function records the expiry in the audit trail
// when that delete arrives, with the entry internal/ruleexpiry builds, the same one the fleet job puts for a row it
// still finds. The job stays as the backup for a stream outage.
package expirystream

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/airbnb/rudolph/internal/ruleexpiry"
	"github.com/airbnb/rudolph/pkg/model/machinerules"
)

// NotRecordedPhrase is in the one line logged for each record whose expiry could not be recorded, with the Mac, the
// rule and the error. Nothing counts it: the failure pages through the lambda_errors alarm, because Handle returns
// an error. The phrase is what the docs tell the operator to search the function's log group for, so changing it
// here means changing docs/fleet-health.md and docs/deploy.md too. A record that fails every retry is lost for good,
// because TTL has already deleted the row and the fleet job will never see it.
const NotRecordedPhrase = "rule expiry not recorded from the stream"

const (
	// TTL's deletes are told from an admin's by the record's userIdentity, which DynamoDB sets to this service
	// principal for them and leaves out otherwise.
	ttlIdentityType = "Service"
	ttlPrincipalID  = "dynamodb.amazonaws.com"
)

// Client is what the function needs of DynamoDB: its role may put audit entries and nothing else.
type Client interface {
	PutItem(ctx context.Context, in *dynamodb.PutItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
}

// Handler records the expiries in the batches of stream records Lambda hands it.
type Handler struct {
	client Client
	table  string
	now    func() time.Time
}

// New returns a handler that writes audit entries to the store table named table. now is the clock for a record that
// carries no creation time.
func New(client Client, table string, now func() time.Time) *Handler {
	return &Handler{client: client, table: table, now: now}
}

// Handle records the expiry of each record that is TTL's delete of an expired machine rule and skips every other
// record. A record that could not be recorded does not stop the batch: the records after it are still processed,
// and only then does Handle return an error. The error is deliberate. It is what Lambda counts in Errors, so the
// lambda_errors alarm pages without the function needing an alarm and a custom metric of its own. With an error
// Lambda gets no response, so it ignores BatchItemFailures and retries the whole batch, halved each time by the
// mapping's bisect setting. That is harmless: the put is conditional on the entry not existing, so the records
// already recorded are refused the second time.
func (h *Handler) Handle(ctx context.Context, event events.DynamoDBEvent) (events.DynamoDBEventResponse, error) {
	var resp events.DynamoDBEventResponse
	var firstErr error
	for _, record := range event.Records {
		machineID, row, ok := h.expiry(record)
		if !ok {
			continue
		}
		if err := h.record(ctx, machineID, row); err != nil {
			log.Printf("expirystream: %s: machine %s: rule %s: expired %s: %v", NotRecordedPhrase, machineID, row.SortKey,
				time.Unix(row.ExpiresAfter, 0).UTC().Format(time.RFC3339), err)
			resp.BatchItemFailures = append(resp.BatchItemFailures, events.DynamoDBBatchItemFailure{ItemIdentifier: record.Change.SequenceNumber})
			if firstErr == nil {
				firstErr = fmt.Errorf("machine %s: rule %s: %w", machineID, row.SortKey, err)
			}
		}
	}
	if firstErr != nil {
		return resp, fmt.Errorf("expirystream: %d of the batch's %d records not recorded in the audit trail, the first: %w", len(resp.BatchItemFailures), len(event.Records), firstErr)
	}
	return resp, nil
}

// expiry returns the Mac and the rule of a record that is TTL's delete of an expired machine rule. The event source
// mapping's filter already keeps most other records away, but a filter is configuration that can drift, and whether
// it can match on userIdentity is unclear, so nothing here relies on it.
func (h *Handler) expiry(record events.DynamoDBEventRecord) (string, machinerules.MachineRuleRow, bool) {
	var row machinerules.MachineRuleRow
	if record.EventName != string(events.DynamoDBOperationTypeRemove) {
		return "", row, false
	}
	// An admin's delete is not an expiry, and was recorded when it was made.
	if id := record.UserIdentity; id == nil || id.Type != ttlIdentityType || id.PrincipalID != ttlPrincipalID {
		return "", row, false
	}
	image := record.Change.OldImage
	pk, ok := image["PK"]
	if !ok || pk.DataType() != events.DataTypeString {
		return "", row, false
	}
	// TTL deletes other rows of the table too (sensor data, for one); only a Mac's machine rules partition counts.
	prefix := machinerules.MachineRulesPK("")
	machineID, found := strings.CutPrefix(pk.String(), prefix)
	if !found || machineID == "" {
		return "", row, false
	}
	item, err := attributeValues(image)
	if err == nil {
		err = attributevalue.UnmarshalMap(item, &row)
	}
	if err != nil {
		// Retrying cannot make the image decode, so the record is not failed. One row edited by hand must not hold
		// up the shard either.
		log.Printf("expirystream: machine %s: deleted machine rule cannot be decoded, so no expiry is recorded for it: %v", machineID, err)
		return "", row, false
	}
	// The record's own time decides, not the function's clock: a record delivered late (after an outage, say) must be
	// judged as of the delete it describes.
	at := record.Change.ApproximateCreationDateTime.Time
	if at.IsZero() {
		at = h.now()
	}
	if !ruleexpiry.Expired(row, at) {
		return "", row, false
	}
	return machineID, row, true
}

// record puts the entry. An entry that exists is success: the fleet job or an earlier delivery of the record wrote it.
func (h *Handler) record(ctx context.Context, machineID string, row machinerules.MachineRuleRow) error {
	in, err := ruleexpiry.PutItemInput(h.table, machineID, row)
	if err != nil {
		return err
	}
	if _, err := h.client.PutItem(ctx, in); err != nil {
		var exists *types.ConditionalCheckFailedException
		if errors.As(err, &exists) {
			return nil
		}
		return err
	}
	return nil
}

// attributeValues converts an image as Lambda delivers it to the SDK's attribute values, which the row's decoder reads.
func attributeValues(image map[string]events.DynamoDBAttributeValue) (map[string]types.AttributeValue, error) {
	out := make(map[string]types.AttributeValue, len(image))
	for name, v := range image {
		av, err := attributeValue(v)
		if err != nil {
			return nil, fmt.Errorf("attribute %s: %w", name, err)
		}
		out[name] = av
	}
	return out, nil
}

func attributeValue(v events.DynamoDBAttributeValue) (types.AttributeValue, error) {
	switch v.DataType() {
	case events.DataTypeString:
		return &types.AttributeValueMemberS{Value: v.String()}, nil
	case events.DataTypeNumber:
		return &types.AttributeValueMemberN{Value: v.Number()}, nil
	case events.DataTypeBoolean:
		return &types.AttributeValueMemberBOOL{Value: v.Boolean()}, nil
	case events.DataTypeBinary:
		return &types.AttributeValueMemberB{Value: v.Binary()}, nil
	case events.DataTypeNull:
		return &types.AttributeValueMemberNULL{Value: true}, nil
	case events.DataTypeStringSet:
		return &types.AttributeValueMemberSS{Value: v.StringSet()}, nil
	case events.DataTypeNumberSet:
		return &types.AttributeValueMemberNS{Value: v.NumberSet()}, nil
	case events.DataTypeBinarySet:
		return &types.AttributeValueMemberBS{Value: v.BinarySet()}, nil
	case events.DataTypeList:
		list := make([]types.AttributeValue, 0, len(v.List()))
		for _, e := range v.List() {
			av, err := attributeValue(e)
			if err != nil {
				return nil, err
			}
			list = append(list, av)
		}
		return &types.AttributeValueMemberL{Value: list}, nil
	case events.DataTypeMap:
		m, err := attributeValues(v.Map())
		if err != nil {
			return nil, err
		}
		return &types.AttributeValueMemberM{Value: m}, nil
	}
	return nil, fmt.Errorf("unknown attribute type %d", v.DataType())
}
