package fleet

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/airbnb/rudolph/internal/ruleexpiry"
	"github.com/airbnb/rudolph/pkg/model/machinerules"
)

// Rule expiries in the audit trail. A machine rule's expiry is no write: ruledownload stops serving the rule
// (machinerules.MachineRuleRow.AppliesAt) and DynamoDB's TTL deletes the row, in production less than two hours after
// the expiry. The rule expiry stream function (internal/expirystream) records the expiry when that delete reaches the
// store table's stream. The job is the backup for a stream outage: it walks every Mac anyway, so it reads each Mac's
// machine rules too and records the expiries of the rows it still finds. Both put the entry internal/ruleexpiry
// builds, so whichever comes second is refused and the trail holds one entry.

const (
	// ExpiryActor is the actor of the job's audit entries, shared with the stream function.
	ExpiryActor = ruleexpiry.Actor
	// ExpiryAction is the action of an entry recording that a machine rule expired.
	ExpiryAction = ruleexpiry.Action

	// expiryLookback is how long after its expiry a rule is still recorded. Runs are a day apart and one can fail, and
	// TTL has no deadline for deleting a row, so a week covers the rows a run can still see without recording an
	// expiry long past on every run for as long as a row lingers.
	expiryLookback = 7 * 24 * time.Hour
)

// expiryCounts are a run's rule expiries, for its log line and its error.
type expiryCounts struct {
	recorded, known, failed int
	firstErr                error
}

// expiries records an audit entry for each of a Mac's machine rules that expired in the look-back. Nothing it does can
// fail the Mac: the snapshot is what the web view's pages read, and an audit trail that cannot be written must not
// take them down with it. Failures are counted, and Run returns an error once the pointer is written.
func (r *run) expiries(ctx context.Context, id string) {
	now := r.settings.now
	from := now.Add(-expiryLookback)
	var expired []machinerules.MachineRuleRow
	// Read to the end of the partition: a page cut short would lose the expiries after it for good, since the next
	// run would stop at the same row. Only admins write machine rules, so the partition is small. The filter keeps
	// the rows that are not expiries off the wire; it does not change what is read.
	err := r.query(ctx, &dynamodb.QueryInput{
		TableName:              aws.String(r.opts.StoreTable),
		KeyConditionExpression: aws.String("PK = :pk"),
		FilterExpression:       aws.String("#expires BETWEEN :from AND :now"),
		ProjectionExpression:   aws.String("SK, #type, #policy, #identifier, #expires, #delete"),
		ExpressionAttributeNames: map[string]string{
			"#type": "RuleType", "#policy": "Policy", "#identifier": "Identifier", "#expires": "ExpiresAfter", "#delete": "DeleteOnNextSync",
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk":   str(machinerules.MachineRulesPK(id)),
			":from": &types.AttributeValueMemberN{Value: strconv.FormatInt(from.Unix(), 10)},
			":now":  &types.AttributeValueMemberN{Value: strconv.FormatInt(now.Unix(), 10)},
		},
	}, func(item map[string]types.AttributeValue) error {
		var row machinerules.MachineRuleRow
		if err := attributevalue.UnmarshalMap(item, &row); err != nil {
			// One row edited by hand must not hide the Mac's other expiries.
			log.Printf("fleet: machine %s: machine rule %s cannot be decoded, so its expiry is not recorded: %v", id, attrString(item, "SK"), err)
			return nil
		}
		if expiredWithin(row, from, now) {
			expired = append(expired, row)
		}
		return nil
	})
	if err != nil {
		r.expiryFailed(fmt.Errorf("machine %s: reading its machine rules: %w", id, err))
		return
	}
	for _, row := range expired {
		recorded, err := r.recordExpiry(ctx, id, row)
		if err != nil {
			r.expiryFailed(fmt.Errorf("machine %s: rule %s: %w", id, row.SortKey, err))
			continue
		}
		r.mu.Lock()
		if recorded {
			r.expired.recorded++
		} else {
			r.expired.known++
		}
		r.mu.Unlock()
	}
}

// expiredWithin reports whether the rule ran out between from and now. What counts as expired is the shared
// predicate's decision, so the job and the stream function never disagree; only the look-back is the job's own.
func expiredWithin(row machinerules.MachineRuleRow, from, now time.Time) bool {
	return ruleexpiry.Expired(row, now) && row.ExpiresAfter >= from.Unix()
}

// recordExpiry puts the shared entry for one expired rule and reports whether it was new.
func (r *run) recordExpiry(ctx context.Context, id string, row machinerules.MachineRuleRow) (bool, error) {
	in, err := ruleexpiry.PutItemInput(r.opts.StoreTable, id, row)
	if err != nil {
		return false, err
	}
	if _, err := r.opts.Client.PutItem(ctx, in); err != nil {
		var exists *types.ConditionalCheckFailedException
		if errors.As(err, &exists) {
			// The stream function or an earlier run recorded it. The job may not read the trail, so putting again is
			// how it finds out.
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (r *run) expiryFailed(err error) {
	log.Printf("fleet: rule expiry not recorded in the audit trail: %v", err)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expired.failed++
	if r.expired.firstErr == nil {
		r.expired.firstErr = err
	}
}

// err is the run's error when the snapshot was written but expiries were not recorded: the job's only alarm
// counts Lambda Errors, so a run that lost audit entries must not end as a success. The next run records them, while
// their rows are still there and within the look-back.
func (c expiryCounts) err() error {
	if c.failed == 0 {
		return nil
	}
	return fmt.Errorf("fleet: the snapshot was written, but the audit trail is missing rule expiries: %d failed, the first: %w", c.failed, c.firstErr)
}
