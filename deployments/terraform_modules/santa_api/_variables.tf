variable "prefix" {
  type        = string
  description = "Prefix to all resource names"
}

variable "region" {
  type        = string
  description = "AWS Region"
}

variable "aws_account_id" {
  type        = string
  description = "AWS Account Id"
}

variable "org" {
  type        = string
  description = "Organization name"
}

variable "stage_name" {
  type        = string
  description = "Name of stage to use for this deployment"
}

variable "lambda_api_zip" {
  type        = string
  description = "Full path to zip with go binary for Lambda to be uploaded to S3"
}

variable "lambda_authorizer_zip" {
  type        = string
  description = "Full path to zip with go binary for Lambda to be uploaded to S3"
}

variable "lambda_ranker_zip" {
  type        = string
  description = "Full path to zip with the ranker's go binary (build/package/ranker_deployment.zip) to be uploaded to S3"
}

variable "lambda_fleet_zip" {
  type        = string
  description = "Full path to zip with the fleet job's go binary (build/package/fleet_deployment.zip) to be uploaded to S3"
}

variable "use_existing_route53_zone" {
  type        = bool
  description = "Whether or not to import an existing Route 53 Hosted Zone"
  default     = false
}

variable "route53_zone_name" {
  type        = string
  description = "The name of a Route 53 Hosted Zone to use. Omit this to create a Route 53 Hosted Zone"
  default     = ""
}

variable "lambda_source_s3_bucket_name" {
  type        = string
  description = "Name of S3 bucket to use for storing Lambda source code. If no name is supplied, a bucket will be created. The source zips are uploaded with SSE-S3 (AES256), so a bucket of your own whose policy requires SSE-KMS refuses them."
  default     = ""
}

variable "enable_s3_logging" {
  type        = bool
  description = "Whether or not S3 access logging should be enabled for the source bucket"
  default     = true
}

variable "existing_logging_bucket_name" {
  type        = string
  description = "Name of S3 bucket to use for S3 access logs"
  default     = ""
}

variable "allowed_inbound_ips" {
  type        = list(string)
  description = "Restricts all inbound access to given ip addresses. By default, allows all inbound access."
  default     = []
}

variable "eventupload_handler" {
  type        = string
  description = "One of: [KINESIS, FIREHOSE]. Specifies where to send uploaded events. By default sends to /dev/null"
  default     = "NONE"

  validation {
    condition     = contains(["NONE", "KINESIS", "FIREHOSE"], var.eventupload_handler)
    error_message = "Valid values for eventupload_handler: (KINESIS, FIREHOSE, NONE)."
  }
}

variable "eventupload_firehose_name" {
  type        = string
  description = "When eventupload_handler is FIREHOSE, specify the Firehose's name"
  default     = ""
}

variable "eventupload_kinesis_name" {
  type        = string
  description = "When eventupload_handler is KINESIS, specify the Kinesis Data Stream's name"
  default     = ""
}

variable "eventupload_autocreate_policies" {
  type        = bool
  description = "When specifying an eventupload handler, will automatically create IAM policies to call the desired resources"
  default     = false
}

variable "eventupload_output_lambda_name" {
  type        = string
  description = "A lambda function name. When provided, the eventupload endpoint will also send events to this lambda, in addition to Kinesis or Firehose."
  default     = ""
}

variable "eventupload_lambda_timeout_seconds" {
  type        = number
  description = "Timeout of the eventupload Lambda function, in whole seconds (3 to 900). Event sinks stop 1.5 seconds before it so the handler can still answer; raise it for large uploads or busy Kinesis shards. API Gateway waits at most 29 seconds by default."
  default     = 10
}

variable "kms_key_administrators_arns" {
  type        = list(string)
  description = "List of KMS Key Administrator ARNs to allow access to Rudolph KMS key operations"
  default     = []
}

variable "store_kms_key_user_arns" {
  type        = list(string)
  description = "OPTIONAL: IAM principal ARNs (ArnLike patterns; a role's ARN includes its path) that may use the store tables' KMS key through DynamoDB besides Rudolph's own Lambdas, such as rudolph-web's role and the CLI operators' roles. Empty (the default) lets every principal of the account use it through DynamoDB, so table permissions alone decide who reads the tables."
  default     = []
  nullable    = false

  # aws:PrincipalArn is always an IAM role or user ARN (a session's role, never its sts ARN), so anything else never
  # matches. A wildcard straight after role/ or user/, or in the account, would let every principal in again, and one
  # that is a whole path segment anywhere in the path (role/aws-reserved/*, .../sso.amazonaws.com/*) every role under
  # it: every Identity Center permission set, read-only ones included. Only those are refused: a prefix pattern such as
  # .../AWSReservedSSO_* or role/a* passes, yet is still as broad, because ArnLike's * also matches /.
  validation {
    condition = alltrue([
      for arn in var.store_kms_key_user_arns :
      can(regex("^arn:aws(-[a-z]+)*:iam::[0-9]{12}:(role|user)/[^*?]", arn)) && !can(regex("/[*?]+(/|$)", arn))
    ])
    error_message = "store_kms_key_user_arns must hold IAM role or user ARNs, such as arn:aws:iam::123456789012:role/rudolph-web (with the role's path; not sts assumed-role ARNs), may not start the name with a wildcard (role/*, user/*) and may not use a wildcard as a whole path segment (role/aws-reserved/*); use a prefix such as role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_RudolphOperators_*."
  }
}

variable "firehose_events_retention_in_days" {
  type        = number
  description = "Days the Firehose events bucket keeps each event in total (at least 2): the object expires a day before this, and S3 deletes its noncurrent version 1 day later. Only used when Terraform creates the Firehose sink."
  default     = 180
}

#
# Santa client authentication
#
variable "sync_token_sha256" {
  type        = list(string)
  description = "SHA-256 hex digests of the bearer tokens Santa sends via SyncExtraHeaders (Authorization: Bearer <token>). List two digests while rotating. Never put plain tokens here."
  sensitive   = true

  validation {
    condition     = length(var.sync_token_sha256) > 0 && alltrue([for d in var.sync_token_sha256 : can(regex("^[0-9a-fA-F]{64}$", d))])
    error_message = "sync_token_sha256 must contain at least one SHA-256 hex digest (64 hex characters), e.g. the output of: printf '%s' \"$TOKEN\" | shasum -a 256 (sha256sum on Linux)."
  }
}

variable "authorizer_result_ttl_in_seconds" {
  type        = number
  description = "How long API Gateway caches the authorizer result for a token, in seconds. 0 disables caching and invokes the authorizer on every request."
  default     = 300

  validation {
    condition     = var.authorizer_result_ttl_in_seconds >= 0 && var.authorizer_result_ttl_in_seconds <= 3600
    error_message = "authorizer_result_ttl_in_seconds must be between 0 and 3600."
  }
}

variable "mtls_truststore_uri" {
  type        = string
  description = "OPTIONAL: S3 URI (s3://bucket/key.pem) of a PEM truststore. When set, the custom domain requires client certificates (mTLS)."
  default     = ""

  validation {
    condition     = var.mtls_truststore_uri == "" || startswith(var.mtls_truststore_uri, "s3://")
    error_message = "mtls_truststore_uri must be an s3:// URI."
  }
}

variable "mtls_truststore_version" {
  type        = string
  description = "OPTIONAL: S3 object version of the mTLS truststore. Set it to roll out truststore updates."
  default     = ""
}

variable "disable_execute_api_endpoint" {
  type        = bool
  description = "Disable the default execute-api endpoint so clients must use the custom domain. Always disabled when mTLS is enabled, as the default endpoint would bypass it."
  default     = false
}

variable "log_retention_in_days" {
  type        = number
  description = "Retention of Rudolph's CloudWatch log groups, in days"
  default     = 30
}

#
# Operations: throttling and alarms
#
variable "api_throttling_rate_limit" {
  type        = number
  description = "Steady-state requests per second API Gateway accepts on each route before answering 429: each of the 6 methods has its own limit, not one shared by all routes. A Santa sync is 4-6 requests about every 10 minutes, one or two per route, so 100,000 Macs send each route about 170-330 requests per second on average; the default leaves room for clean syncs and for a fleet coming back online at once. The routes together can take 6 times this, which with the default is more than the account's regional API Gateway limit (10,000 requests per second by default), so this throttle does not stop a flood from throttling other APIs in the same account and region."
  default     = 2000
}

variable "api_throttling_burst_limit" {
  type        = number
  description = "Requests API Gateway accepts at once on each route (each method's token bucket size) before answering 429. Keep it at least api_throttling_rate_limit; the account's regional burst limit (5,000 by default) caps all routes together."
  default     = 2000
}

variable "api_4xx_alarm_min_requests" {
  type        = number
  description = "The api_4xx alarm only counts 5-minute periods with at least this many requests, so that a few scanner requests in a quiet period do not fire it. A Mac sends about 2-3 requests every 5 minutes, so the default leaves the alarm off for fleets below about 40 Macs; lower it to cover them, at the cost of false alarms."
  default     = 100
}

variable "alarm_sns_topic_arn" {
  type        = string
  description = "OPTIONAL: ARN of an SNS topic notified when one of Rudolph's CloudWatch alarms changes state. When empty the alarms are still created, and visible in CloudWatch, but notify no one."
  default     = ""
}

#
# Cost and data protection
#
variable "monthly_budget_usd" {
  type        = number
  description = "Monthly AWS Budgets limit, in US dollars, for the costs tagged Name = Rudolph. Emails budget_alert_emails at 80% and 100% of actual spend and when the forecast passes 100%. 0 means no budget. Budgets alert but never stop spending."
  default     = 0

  validation {
    condition     = var.monthly_budget_usd >= 0
    error_message = "monthly_budget_usd must be 0 (no budget) or more."
  }
}

variable "budget_alert_emails" {
  type        = list(string)
  description = "Email addresses AWS Budgets notifies about the monthly budget. Required when monthly_budget_usd is above 0."
  default     = []
}

variable "table_deletion_protection" {
  type        = bool
  description = "Turn on DynamoDB deletion protection for the rule store and events tables. While on, nothing (including terraform destroy) can delete them: set it to false and apply before destroying."
  default     = true
}

#
# Ranker
#
variable "ranker_schedule_expression" {
  type        = string
  description = "When the ranker rebuilds the web view's top-blocked, top-allowed and top-unknown lists: an EventBridge Scheduler rate(), cron() or at() expression, in ranker_schedule_timezone. For example cron(0 8-18 ? * MON-FRI *) runs it hourly from 8am to 6pm on weekdays."
  default     = "rate(1 hour)"

  validation {
    condition     = can(regex("^(rate|cron|at)\\(.+\\)$", var.ranker_schedule_expression))
    error_message = "ranker_schedule_expression must be a rate(...), cron(...) or at(...) expression."
  }
}

variable "ranker_schedule_timezone" {
  type        = string
  description = "IANA time zone for ranker_schedule_expression, for example America/New_York. EventBridge Scheduler follows its daylight saving."
  default     = "UTC"
}

#
# Fleet job
#
variable "fleet_schedule_expression" {
  type        = string
  description = "When the fleet job rebuilds the web view's fleet health lists and Lockdown readiness figures: an EventBridge Scheduler rate(), cron() or at() expression, in fleet_schedule_timezone. For example cron(0 6 * * ? *) runs it at 6am every day. The lists are as old as the last run; more than once a day multiplies the job's cost (docs/costs.md)."
  default     = "rate(1 day)"

  validation {
    condition     = can(regex("^(rate|cron|at)\\(.+\\)$", var.fleet_schedule_expression))
    error_message = "fleet_schedule_expression must be a rate(...), cron(...) or at(...) expression."
  }
}

variable "fleet_schedule_timezone" {
  type        = string
  description = "IANA time zone for fleet_schedule_expression, for example America/New_York. EventBridge Scheduler follows its daylight saving."
  default     = "UTC"
}

variable "fleet_alarm_days" {
  type        = number
  description = "The fleet job's alarm fires when it has not completed a run for this many days in a row (1 to 7: CloudWatch evaluates at most 7 days of daily periods). It counts UTC days and assumes the job runs at least once a day. The alarm only exists when alarm_sns_topic_arn is set."
  default     = 3

  validation {
    condition     = var.fleet_alarm_days >= 1 && var.fleet_alarm_days <= 7 && floor(var.fleet_alarm_days) == var.fleet_alarm_days
    error_message = "fleet_alarm_days must be a whole number from 1 to 7."
  }
}

#
# Access logs and edge protection
#
variable "enable_api_access_logs" {
  type        = bool
  description = "Write an API Gateway access log line for every request, including those the authorizer, throttling or the WAF refuse before any Lambda runs, to the log group /aws/apigateway/PREFIX_rudolph_access (kept for log_retention_in_days). Needs the account's API Gateway CloudWatch role (an account-wide setting per region, see manage_api_gateway_account_role); check with aws apigateway get-account. Billed as CloudWatch Logs ingestion."
  default     = false
}

variable "manage_api_gateway_account_role" {
  type        = bool
  description = "Create an IAM role with AmazonAPIGatewayPushToCloudWatchLogs and set it as the account's API Gateway CloudWatch role (aws_api_gateway_account). The setting is shared by every REST API in the account and region and replaces any role already set, so only turn it on when aws apigateway get-account shows no cloudwatchRoleArn and no other stack manages it."
  default     = false
}

variable "enable_waf" {
  type        = bool
  description = "Associate an AWS WAF web ACL with the stage: the AWS managed IP reputation list and a per-IP rate limit (waf_rate_limit_per_5_minutes), with CloudWatch metrics. No rules that read the request body, which Santa sends deflated. Billed per web ACL, rule and request."
  default     = false
}

variable "waf_rate_limit_per_5_minutes" {
  type        = number
  description = "Requests from one source IP in any 5 minutes above which the WAF blocks that IP (answered 403) until its rate falls. A fleet behind one NAT or VPN egress shares an address, and each Mac sends about 2-3 requests every 5 minutes, more during clean syncs and morning peaks: the default leaves room for about 30,000 Macs behind one address at the usual rate, or several thousand at peak. Only used with enable_waf."
  default     = 100000

  validation {
    condition     = var.waf_rate_limit_per_5_minutes >= 10 && var.waf_rate_limit_per_5_minutes <= 2000000000 && floor(var.waf_rate_limit_per_5_minutes) == var.waf_rate_limit_per_5_minutes
    error_message = "waf_rate_limit_per_5_minutes must be a whole number from 10 (the AWS WAF minimum) to 2,000,000,000."
  }
}

variable "access_log_retention_days" {
  type        = number
  description = "Whole days after which each S3 server access log of the Lambda source bucket and, with the Firehose sink, of the events bucket expires. The log buckets are versioned, so expiry only adds a delete marker: the log itself is deleted 3 days later (as a noncurrent version), and the delete marker after that, so a log is gone about access_log_retention_days + 3 days after it was written. Only applies to the log buckets this module creates, not to existing_logging_bucket_name."
  default     = 180

  validation {
    condition     = var.access_log_retention_days >= 1 && floor(var.access_log_retention_days) == var.access_log_retention_days
    error_message = "access_log_retention_days must be a whole number of days, at least 1."
  }
}
