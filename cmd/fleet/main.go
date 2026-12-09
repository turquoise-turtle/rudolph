// The fleet Lambda's binary. One zip serves two functions, and RUDOLPH_FLEET_MODE picks which this one is:
//
//   - unset: the scheduled job, run by an EventBridge Scheduler schedule (once a day by default). It rebuilds the web
//     view's fleet health lists and Lockdown readiness figures in the events table named by EVENTS_DYNAMODB_NAME, from
//     the Macs, configuration, groups and global rules in the store table named by DYNAMODB_NAME. On the same walk it
//     records the machine rules that expired in the store table's audit trail. See internal/fleet and
//     docs/fleet-health.md. A run that fails returns its error, so Lambda counts it in Errors: the job's only alarm is
//     "no successful run for N days", built from Lambda's own metrics.
//   - expiry-stream: the rule expiry stream function, invoked with the store table's stream records. It records a
//     machine rule's expiry in the audit trail when DynamoDB's TTL deletes the row. See internal/expirystream.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/airbnb/rudolph/internal/expirystream"
	"github.com/airbnb/rudolph/internal/fleet"
)

const (
	modeEnv = "RUDOLPH_FLEET_MODE"

	modeScheduled    = "scheduled"
	modeExpiryStream = "expiry-stream"
)

// startupMode returns the mode the binary runs in, or the error main stops on. A mode it does not know is an error,
// not the default: a typo on the stream function would otherwise run the scheduled job from the stream trigger, and
// every batch would walk the whole fleet.
func startupMode(getenv func(string) string) (string, error) {
	var mode string
	switch v := getenv(modeEnv); v {
	case "":
		mode = modeScheduled
		if getenv("EVENTS_DYNAMODB_NAME") == "" {
			return "", fmt.Errorf("EVENTS_DYNAMODB_NAME is not set")
		}
	case modeExpiryStream:
		// The stream function never touches the events table, so it is not given its name.
		mode = modeExpiryStream
	default:
		return "", fmt.Errorf("%s %q is not a mode: leave it unset for the scheduled job, or set it to %s", modeEnv, v, modeExpiryStream)
	}
	if getenv("DYNAMODB_NAME") == "" {
		return "", fmt.Errorf("DYNAMODB_NAME is not set")
	}
	return mode, nil
}

func main() {
	mode, err := startupMode(os.Getenv)
	if err != nil {
		log.Fatalf("fleet: %v", err)
	}
	storeTable := os.Getenv("DYNAMODB_NAME")

	cfg, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(os.Getenv("REGION")))
	if err != nil {
		log.Fatalf("fleet: AWS configuration: %v", err)
	}
	client := dynamodb.NewFromConfig(cfg)

	if mode == modeExpiryStream {
		lambda.Start(expirystream.New(client, storeTable, time.Now).Handle)
		return
	}

	table := os.Getenv("EVENTS_DYNAMODB_NAME")
	// Optional; the default is internal/fleet's.
	maxMacs := 0
	if v := os.Getenv("FLEET_MAX_MACS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			log.Fatalf("fleet: FLEET_MAX_MACS %q is not a positive number", v)
		}
		maxMacs = n
	}
	// An environment deployed before a setting moved may still set it on the function; the job says so and carries on.
	for _, line := range ignoredEnvironment(os.Getenv) {
		log.Print(line)
	}
	lambda.Start(func(ctx context.Context) error {
		return fleet.Run(ctx, fleet.Options{Client: client, Table: table, StoreTable: storeTable, MaxMacs: maxMacs})
	})
}
