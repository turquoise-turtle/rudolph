package groups

import (
	"errors"
	"fmt"

	"github.com/airbnb/rudolph/pkg/dynamodb"
	"github.com/airbnb/rudolph/pkg/model/eventcollection"
	"github.com/airbnb/rudolph/pkg/model/rules"
	"github.com/aws/aws-sdk-go-v2/aws"
	awstypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// ErrRuleGone is returned by ReplaceRule when the group has no rule at the sort key, or had it removed before the
// write: nothing was written.
var ErrRuleGone = errors.New("the group no longer has this rule")

// ErrRuleIdentityChanged is returned by ReplaceRule for a rule whose type and identifier do not give the sort key
// being replaced: that would be another rule.
var ErrRuleIdentityChanged = errors.New("the type and identifier of a group rule cannot change")

// errRuleRowChanged is changeRules' answer when ReplaceRule's condition on the rule row failed. It never leaves the
// package: the row is read again to tell a removed rule from a collection flag that was switched meanwhile.
var errRuleRowChanged = errors.New("the group rule changed since it was read")

// ReplaceResult is what ReplaceRule did besides writing the rule
type ReplaceResult struct {
	// CollectionEnded is true when the rule was collecting its allowed executions and the new policy cannot (IsAllow
	// is false): the flag and the index entry were removed in the same transaction.
	CollectionEnded bool
}

// replaceAttempts bounds how often ReplaceRule starts again because the rule's collection flag was switched between
// its read and its write. Each attempt needs another writer to win a race, so more than a few means something else.
const replaceAttempts = 5

// ReplaceRule writes the existing rule at sortKey of a registered group again with rule's fields and description, in
// one transaction with the group's RulesVersion bump. It never creates a rule: the put is conditional on the row
// existing, and a rule that is missing, or removed before the write, gives ErrRuleGone with nothing written.
//
// Unlike PutRule it keeps CollectAllowedEvents, and the rule's entry in the collection index, while the new policy
// allows. When the new policy cannot collect (a block, CEL), the flag and the entry go in the same transaction and
// the result says so.
//
// The rule is validated as PutRule validates it, and must give sortKey (ErrRuleIdentityChanged otherwise).
func ReplaceRule(client RegistryWriter, group, sortKey string, rule rules.SantaRule, description string) (ReplaceResult, error) {
	if err := ValidateRule(rule); err != nil {
		return ReplaceResult{}, err
	}
	if rules.RuleSortKeyFromTypeIdentifier(rule.Identifier, rule.RuleType) != sortKey {
		return ReplaceResult{}, ErrRuleIdentityChanged
	}
	for attempt := 0; attempt < replaceAttempts; attempt++ {
		existing, err := GetRule(client, group, sortKey)
		if err != nil {
			return ReplaceResult{}, err
		}
		if existing == nil {
			return ReplaceResult{}, ErrRuleGone
		}
		keep := existing.CollectAllowedEvents && IsAllow(rule.Policy)
		result := ReplaceResult{CollectionEnded: existing.CollectAllowedEvents && !keep}

		put, err := client.CreateTransactPutItem(RuleRow{
			PrimaryKey:           dynamodb.PrimaryKey{PartitionKey: rulesPartition(group), SortKey: sortKey},
			SantaRule:            rule,
			Description:          description,
			Group:                group,
			DataType:             groupRuleDataType,
			CollectAllowedEvents: keep,
		})
		if err != nil {
			return ReplaceResult{}, err
		}
		// The flag is part of the condition because SetCollectAllowedEvents changes it without a RulesVersion bump:
		// without it, a flag switched since the read would be written back, out of step with the index.
		put.Put.ExpressionAttributeNames = names("#flag", eventcollection.RuleAttribute)
		if existing.CollectAllowedEvents {
			put.Put.ConditionExpression = aws.String("attribute_exists(PK) AND #flag = :true")
			put.Put.ExpressionAttributeValues = map[string]awstypes.AttributeValue{":true": &awstypes.AttributeValueMemberBOOL{Value: true}}
		} else {
			put.Put.ConditionExpression = aws.String("attribute_exists(PK) AND attribute_not_exists(#flag)")
		}

		items := []awstypes.TransactWriteItem{*put}
		if !keep {
			if items, err = withIndexRemoval(client, group, sortKey, *put); err != nil {
				return ReplaceResult{}, err
			}
		}
		err = changeRules(client, group, items, errRuleRowChanged)
		if err == nil {
			return result, nil
		}
		if errors.Is(err, errRuleRowChanged) {
			continue
		}
		if errors.Is(err, ErrGroupNotFound) || errors.Is(err, ErrRegistryChanged) {
			return ReplaceResult{}, err
		}
		return ReplaceResult{}, fmt.Errorf("failed to replace the group rule: %w", err)
	}
	return ReplaceResult{}, ErrRegistryChanged
}
