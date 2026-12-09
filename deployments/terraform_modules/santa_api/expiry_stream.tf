#
# Rule expiry stream function: records a machine rule's expiry in the audit trail when DynamoDB's TTL deletes its row.
# TTL deletes a row soon after its expiry (less than two hours in production), long before the daily fleet job could
# find it, so the delete, read from the store table's stream, is the only reliable sign of the expiry. The fleet job
# stays as the backup for a stream outage: it records the expiries of the rows it still finds, and both put the same
# entry under the same key (internal/ruleexpiry), so the trail holds one.
#
# It is the fleet job's zip, run with RUDOLPH_FLEET_MODE = "expiry-stream" (cmd/fleet), so there is no second build,
# zip or variable. Code: internal/expirystream. Docs: docs/fleet-health.md, "Rule expiries in the audit trail".
#

locals {
  expiry_stream_function_name = "${var.prefix}_rudolph_expiry_stream"
}

resource "aws_iam_role" "expiry_stream" {
  name               = "${var.prefix}_rudolph_expiry_stream_role"
  path               = "/rudolph/"
  assume_role_policy = data.aws_iam_policy_document.expiry_stream_assume_role.json
}

data "aws_iam_policy_document" "expiry_stream_assume_role" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

# Logs go to the function's own group only (not AWSLambdaBasicExecutionRole, which allows every group of the account).
# Terraform creates the group before the function, so Lambda never needs logs:CreateLogGroup.
data "aws_iam_policy_document" "expiry_stream_logs" {
  statement {
    actions = [
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]

    resources = [
      "${aws_cloudwatch_log_group.expiry_stream.arn}:*",
    ]
  }
}

resource "aws_iam_role_policy" "expiry_stream_logs" {
  name   = "${var.prefix}_rudolph_expiry_stream_logs"
  role   = aws_iam_role.expiry_stream.id
  policy = data.aws_iam_policy_document.expiry_stream_logs.json
}

# Read one stream, put audit entries: nothing else. The function never reads the table itself; the deleted row comes
# with the stream record. No KMS statement: the store key's policy lets the account's principals use it through
# DynamoDB, and names this role among the Lambdas when store_kms_key_user_arns narrows it.
data "aws_iam_policy_document" "expiry_stream" {
  # What Lambda's poller needs to read the stream, on this stream only. The role's policies are not the managed
  # AWSLambdaDynamoDBExecutionRole, which allows these on every stream of the account. That policy also lists
  # dynamodb:ListStreams, left out here: it has no resource type, so it can only be granted on "*", and Lambda is given
  # the stream's ARN, so it has nothing to list. AWS's own instructions for a stream policy that lets a Lambda of
  # another account read the stream name these three actions and no other.
  statement {
    actions = [
      "dynamodb:DescribeStream",
      "dynamodb:GetRecords",
      "dynamodb:GetShardIterator",
    ]

    resources = [
      module.rule_store.dynamodb_table_stream_arn,
    ]
  }

  # Rule expiries in the audit trail: put only, under the fleet role's conditions, since the entries are the same.
  # The puts are conditional, so the function cannot replace an entry either, but IAM cannot require that.
  statement {
    actions = [
      "dynamodb:PutItem",
    ]

    resources = [
      module.rule_store.dynamodb_table_arn,
    ]

    condition {
      test     = "ForAllValues:StringLike"
      variable = "dynamodb:LeadingKeys"
      values   = ["Audit#*"]
    }

    # ForAllValues is also true when a request names no partition at all.
    condition {
      test     = "Null"
      variable = "dynamodb:LeadingKeys"
      values   = ["false"]
    }

    # Audit entries never carry ExpiresAfter, the store table's TTL attribute: an entry put with one would be deleted.
    # See the same condition on the fleet role (fleet.tf) for what it rests on.
    condition {
      test     = "ForAllValues:StringNotEquals"
      variable = "dynamodb:Attributes"
      values   = ["ExpiresAfter"]
    }
  }
}

resource "aws_iam_role_policy" "expiry_stream" {
  name   = "${var.prefix}_rudolph_expiry_stream_policy"
  role   = aws_iam_role.expiry_stream.id
  policy = data.aws_iam_policy_document.expiry_stream.json
}

# Managed explicitly so logs expire. Lambda would otherwise create this group itself, without retention.
resource "aws_cloudwatch_log_group" "expiry_stream" {
  name              = "/aws/lambda/${local.expiry_stream_function_name}"
  retention_in_days = var.log_retention_in_days
}

resource "aws_lambda_function" "expiry_stream" {
  function_name = local.expiry_stream_function_name
  role          = aws_iam_role.expiry_stream.arn
  handler       = "bootstrap"
  runtime       = "provided.al2023"
  architectures = ["arm64"]

  # The fleet job's zip: the binary picks its mode from RUDOLPH_FLEET_MODE.
  s3_bucket        = aws_s3_object.fleet_source.bucket
  s3_key           = aws_s3_object.fleet_source.key
  source_code_hash = local.lambda_fleet_hash

  # A batch is at most 100 small records and one conditional put for each that is an expiry.
  memory_size = 128
  timeout     = 60

  environment {
    variables = {
      REGION             = var.region
      RUDOLPH_FLEET_MODE = "expiry-stream"
      DYNAMODB_NAME      = local.dynamodb_table_name
    }
  }

  depends_on = [aws_cloudwatch_log_group.expiry_stream]
}

resource "aws_lambda_event_source_mapping" "expiry_stream" {
  event_source_arn = module.rule_store.dynamodb_table_stream_arn
  function_name    = aws_lambda_function.expiry_stream.arn

  # Only what happens from now on. The fleet job covers the rows that expired before the mapping existed and are
  # still in the table.
  starting_position = "LATEST"

  # The handler returns an error when a record could not be recorded, so that lambda_errors pages, and Lambda then
  # retries the whole batch. Halving it on each retry narrows the retries down to the record that fails; the others
  # are put again and refused, as their entries exist. The response type stays for the handler's list of failed
  # records, which Lambda reads only from an invocation that returns no error.
  function_response_types        = ["ReportBatchItemFailures"]
  bisect_batch_on_function_error = true

  # Bounded: Lambda's default (-1) retries a failing record until it leaves the stream, a day later, and holds up
  # every later record of the shard until then. Ten tries outlast a passing fault; a record that fails them all is
  # dropped, and each failed try has counted in Errors and logged the record's details.
  maximum_retry_attempts = 10

  # The function is invoked only for deletes in a Mac's machine rules partition, not for every sync's writes. The
  # filter does not tell TTL's deletes from an admin's (the record's userIdentity); the handler does.
  filter_criteria {
    filter {
      pattern = jsonencode({
        eventName = ["REMOVE"]
        dynamodb = {
          OldImage = {
            PK = {
              S = [{ prefix = "MachineRules#" }]
            }
          }
        }
      })
    }
  }

  # Lambda checks that the role can read the stream when the mapping is created.
  depends_on = [aws_iam_role_policy.expiry_stream]
}
