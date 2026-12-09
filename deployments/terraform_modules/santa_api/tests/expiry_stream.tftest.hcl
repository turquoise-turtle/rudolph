# The rule expiry stream function (deployments/expiry_stream_test.go reads the configuration; this plans it). The event
# source mapping's filter is JSON, so it is decoded here rather than matched as text: the function must be invoked for
# REMOVE records of MachineRules# partitions, and the handler checks userIdentity itself (internal/expirystream).
# Run by TestTFA7_OptionalFeaturesFollowTheirSwitches with a mocked AWS provider: nothing is created and no
# credentials are needed.

mock_provider "aws" {
  # Some policy documents are format() templates with two %s verbs for a bucket name; a random string has none.
  mock_data "aws_iam_policy_document" {
    defaults = {
      json = "{\"Version\":\"2012-10-17\",\"Statement\":[{\"Resource\":[\"arn:aws:s3:::%s\",\"arn:aws:s3:::%s/*\"]}]}"
    }
  }
}

variables {
  prefix         = "tftest"
  org            = "tftest"
  region         = "us-east-1"
  aws_account_id = "123456789012"
  stage_name     = "test"

  # Any readable file: the module only hashes the zips, and the mocked provider uploads nothing.
  lambda_api_zip        = "tests/expiry_stream.tftest.hcl"
  lambda_authorizer_zip = "tests/expiry_stream.tftest.hcl"
  lambda_ranker_zip     = "tests/expiry_stream.tftest.hcl"
  lambda_fleet_zip      = "tests/expiry_stream.tftest.hcl"

  sync_token_sha256               = ["0000000000000000000000000000000000000000000000000000000000000000"]
  eventupload_handler             = "NONE"
  eventupload_kinesis_name        = ""
  eventupload_autocreate_policies = false
  eventupload_output_lambda_name  = ""
  route53_zone_name               = "example.com"
  use_existing_route53_zone       = false
}

run "expiry_stream_mapping" {
  command = plan

  assert {
    condition     = aws_lambda_event_source_mapping.expiry_stream.starting_position == "LATEST"
    error_message = "the expiry stream mapping does not start at LATEST"
  }
  assert {
    condition     = toset(aws_lambda_event_source_mapping.expiry_stream.function_response_types) == toset(["ReportBatchItemFailures"])
    error_message = "the expiry stream mapping does not report batch item failures"
  }
  assert {
    condition     = aws_lambda_event_source_mapping.expiry_stream.bisect_batch_on_function_error == true
    error_message = "the expiry stream mapping does not bisect a failing batch"
  }
  assert {
    condition     = aws_lambda_event_source_mapping.expiry_stream.maximum_retry_attempts >= 1 && aws_lambda_event_source_mapping.expiry_stream.maximum_retry_attempts <= 10000
    error_message = "the expiry stream mapping's maximum_retry_attempts is not bounded (1 to 10000)"
  }
  assert {
    condition     = length(aws_lambda_event_source_mapping.expiry_stream.filter_criteria) == 1 && length(aws_lambda_event_source_mapping.expiry_stream.filter_criteria[0].filter) == 1
    error_message = "the expiry stream mapping does not have exactly one filter"
  }
  assert {
    condition = alltrue([
      for f in aws_lambda_event_source_mapping.expiry_stream.filter_criteria[0].filter :
      try(jsondecode(f.pattern).eventName, null) == ["REMOVE"]
    ])
    error_message = "the expiry stream filter does not limit the records to eventName REMOVE"
  }
  assert {
    condition = alltrue([
      for f in aws_lambda_event_source_mapping.expiry_stream.filter_criteria[0].filter :
      try(jsondecode(f.pattern).dynamodb.OldImage.PK.S, null) == [{ prefix = "MachineRules#" }]
    ])
    error_message = "the expiry stream filter does not limit the records to old images in MachineRules# partitions"
  }
}

run "expiry_stream_function" {
  command = plan

  assert {
    condition     = aws_lambda_function.expiry_stream.environment[0].variables["RUDOLPH_FLEET_MODE"] == "expiry-stream"
    error_message = "the expiry stream function does not run the fleet binary in the expiry-stream mode"
  }
  assert {
    condition     = !contains(keys(aws_lambda_function.expiry_stream.environment[0].variables), "EVENTS_DYNAMODB_NAME")
    error_message = "the expiry stream function is given the events table"
  }
  assert {
    condition     = aws_lambda_function.expiry_stream.source_code_hash == aws_lambda_function.fleet.source_code_hash
    error_message = "the expiry stream function does not run the fleet job's zip"
  }
  assert {
    condition     = aws_lambda_function.expiry_stream.function_name == "tftest_rudolph_expiry_stream"
    error_message = "the expiry stream function is not named <prefix>_rudolph_expiry_stream"
  }
  assert {
    condition     = !contains(keys(aws_lambda_function.fleet.environment[0].variables), "RUDOLPH_FLEET_MODE") || aws_lambda_function.fleet.environment[0].variables["RUDOLPH_FLEET_MODE"] == ""
    error_message = "the fleet function is given a mode; unset is the scheduled job"
  }
}
