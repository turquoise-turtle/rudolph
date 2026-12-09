package main

// One zip, two functions (owner decision, 2026-12-09): the rule expiry stream function is deployed from the fleet
// job's zip, and the binary picks its mode from RUDOLPH_FLEET_MODE, so no new build, zip or Terraform variable is
// needed.
//
// startupMode(getenv) returns the mode main runs, or an error main must log.Fatal on before lambda.Start:
//   - RUDOLPH_FLEET_MODE unset or empty: "scheduled", the daily job, which needs EVENTS_DYNAMODB_NAME and DYNAMODB_NAME;
//   - RUDOLPH_FLEET_MODE=expiry-stream: "expiry-stream", the stream handler (internal/expirystream), which needs
//     DYNAMODB_NAME only: it writes audit entries to the store table and never touches the events table, so its
//     function is not given EVENTS_DYNAMODB_NAME (deployments/expiry_stream_test.go);
//   - any other value: an error naming the variable and the value. A typo must stop the function loudly, not run the
//     scheduled job from a stream trigger, where every batch would walk the whole fleet.

import (
	"os"
	"strings"
	"testing"
)

func TestStartupMode_Scheduled(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"mode unset": {"EVENTS_DYNAMODB_NAME": "events", "DYNAMODB_NAME": "store"},
		"mode empty": {"EVENTS_DYNAMODB_NAME": "events", "DYNAMODB_NAME": "store", "RUDOLPH_FLEET_MODE": ""},
	} {
		got, err := startupMode(env(vars))
		if err != nil || got != "scheduled" {
			t.Errorf("%s: startupMode = %q, %v; want scheduled, nil", name, got, err)
		}
	}
}

func TestStartupMode_ExpiryStream(t *testing.T) {
	got, err := startupMode(env(map[string]string{"RUDOLPH_FLEET_MODE": "expiry-stream", "DYNAMODB_NAME": "store"}))
	if err != nil || got != "expiry-stream" {
		t.Errorf("startupMode = %q, %v; want expiry-stream, nil (the stream function has no EVENTS_DYNAMODB_NAME)", got, err)
	}
}

func TestStartupMode_MissingTables(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"scheduled without EVENTS_DYNAMODB_NAME":       {"DYNAMODB_NAME": "store"},
		"scheduled without DYNAMODB_NAME":              {"EVENTS_DYNAMODB_NAME": "events"},
		"expiry-stream without DYNAMODB_NAME":          {"RUDOLPH_FLEET_MODE": "expiry-stream", "EVENTS_DYNAMODB_NAME": "events"},
		"expiry-stream with an empty DYNAMODB_NAME":    {"RUDOLPH_FLEET_MODE": "expiry-stream", "DYNAMODB_NAME": ""},
		"scheduled with an empty EVENTS_DYNAMODB_NAME": {"EVENTS_DYNAMODB_NAME": "", "DYNAMODB_NAME": "store"},
	} {
		if got, err := startupMode(env(vars)); err == nil {
			t.Errorf("%s: startupMode = %q, nil; want an error", name, got)
		}
	}
}

func TestStartupMode_UnknownModeFailsLoudly(t *testing.T) {
	for _, value := range []string{"expiry_stream", "EXPIRY-STREAM", "stream", "expiry-stream ", "garbage"} {
		got, err := startupMode(env(map[string]string{"RUDOLPH_FLEET_MODE": value, "EVENTS_DYNAMODB_NAME": "events", "DYNAMODB_NAME": "store"}))
		if err == nil {
			t.Errorf("RUDOLPH_FLEET_MODE=%q: startupMode = %q, nil; an unknown mode must stop the function, not run the scheduled job", value, got)
			continue
		}
		for _, want := range []string{"RUDOLPH_FLEET_MODE", value} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("RUDOLPH_FLEET_MODE=%q: error %q does not mention %q", value, err, want)
			}
		}
	}
}

// main decides its mode with startupMode before anything else, stops on its error, and starts the stream handler in
// the stream mode.
func TestMain_ChoosesItsModeWithStartupMode(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	main := string(src)
	for _, want := range []string{"startupMode(os.Getenv)", "expirystream.New(", "github.com/airbnb/rudolph/internal/expirystream", "fleet.Run("} {
		if !strings.Contains(main, want) {
			t.Errorf("main.go does not contain %s", want)
		}
	}
	if strings.Index(main, "startupMode(os.Getenv)") > strings.Index(main, "lambda.Start(") {
		t.Error("main.go starts Lambda before it checks its mode")
	}
}
