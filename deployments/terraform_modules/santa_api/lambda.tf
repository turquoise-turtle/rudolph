# The source zips' keys start with rudolph-lambda-, not rudolph-source- as they did while the bucket had its own KMS
# key. A zip uploaded then is still encrypted with that key, and the provider cannot re-encrypt it in place: an update
# sends the old key's ID from the state along with AES256, which S3 refuses. A key under a new name is a new object,
# created without that state, so the release that dropped the key replaces every zip even when its bytes are unchanged.
# Do not go back to the old prefix.
locals {
  lambda_source_hash           = filebase64sha256(var.lambda_api_zip)
  lambda_source_key            = "rudolph-lambda-api-${filemd5(var.lambda_api_zip)}.zip"
  lambda_authorizer_hash       = filebase64sha256(var.lambda_authorizer_zip)
  lambda_authorizer_source_key = "rudolph-lambda-authorizer-${filemd5(var.lambda_authorizer_zip)}.zip"
  lambda_source_bucket         = length(module.lambda_source) > 0 ? module.lambda_source[0].bucket_name : var.lambda_source_s3_bucket_name
  dynamodb_table_name          = format("%s_rudolph_store", var.prefix)
  firehose_name                = var.eventupload_firehose_name == "" ? format("%s_rudolph_eventsupload_firehose", var.prefix) : var.eventupload_firehose_name
}

#
# Source bucket for Lambda code
#
module "lambda_source" {
  count = var.lambda_source_s3_bucket_name != "" ? 0 : 1

  source                       = "./modules/lambda/lambda-source"
  prefix                       = var.prefix
  org                          = var.org
  existing_logging_bucket_name = var.existing_logging_bucket_name
  enable_logging               = var.enable_s3_logging
  access_log_retention_days    = var.access_log_retention_days
}

resource "aws_s3_object" "santa_api_source" {
  bucket = local.lambda_source_bucket
  key    = local.lambda_source_key
  source = var.lambda_api_zip
  # Not etag: S3's ETag is not the MD5 of a zip the provider uploads in parts (over 5 MB), so it would never match and
  # every plan would upload the zip again.
  source_hash = filemd5(var.lambda_api_zip)

  # Set on the object, not left to the bucket default: an operator's own bucket (lambda_source_s3_bucket_name) may
  # default to a KMS key that can later be deleted, and the zip is public code that needs no key.
  server_side_encryption = "AES256"
}

resource "aws_s3_object" "santa_api_authorizer_source" {
  bucket = local.lambda_source_bucket
  key    = local.lambda_authorizer_source_key
  source = var.lambda_authorizer_zip
  # Not etag: S3's ETag is not the MD5 of a zip the provider uploads in parts (over 5 MB), so it would never match and
  # every plan would upload the zip again.
  source_hash = filemd5(var.lambda_authorizer_zip)

  # Set on the object, not left to the bucket default: an operator's own bucket (lambda_source_s3_bucket_name) may
  # default to a KMS key that can later be deleted, and the zip is public code that needs no key.
  server_side_encryption = "AES256"
}

# The source zips were aws_s3_bucket_object resources (deprecated). The AWS provider cannot move state from that type
# to aws_s3_object, and import blocks only work in a root module, so the old resources are dropped from the state
# without deleting the objects, and aws_s3_object uploads each zip again under its content-addressed key: the same
# bytes at the same key, so no Lambda function changes. See docs/deploy.md, "Upgrading an existing deployment".
removed {
  from = aws_s3_bucket_object.santa_api_source

  lifecycle {
    destroy = false
  }
}

removed {
  from = aws_s3_bucket_object.santa_api_authorizer_source

  lifecycle {
    destroy = false
  }
}

removed {
  from = aws_s3_bucket_object.ranker_source

  lifecycle {
    destroy = false
  }
}


module "health_function" {
  source = "./modules/lambda/api-handler"

  prefix                    = var.prefix
  region                    = var.region
  alias_name                = var.stage_name
  lambda_source_bucket      = aws_s3_object.santa_api_source.bucket
  lambda_source_key         = aws_s3_object.santa_api_source.key
  lambda_source_hash        = local.lambda_source_hash
  endpoint                  = "health"
  api_gateway_execution_arn = aws_api_gateway_rest_api.api_gateway.execution_arn
  log_retention_in_days     = var.log_retention_in_days

  env_vars = {
    REGION        = var.region
    DYNAMODB_NAME = local.dynamodb_table_name
  }
}


module "xsrf_function" {
  source = "./modules/lambda/api-handler"

  prefix                    = var.prefix
  region                    = var.region
  alias_name                = var.stage_name
  lambda_source_bucket      = aws_s3_object.santa_api_source.bucket
  lambda_source_key         = aws_s3_object.santa_api_source.key
  lambda_source_hash        = local.lambda_source_hash
  endpoint                  = "xsrf"
  api_gateway_execution_arn = aws_api_gateway_rest_api.api_gateway.execution_arn
  log_retention_in_days     = var.log_retention_in_days

  env_vars = {}
}


module "preflight_function" {
  source = "./modules/lambda/api-handler"

  prefix                    = var.prefix
  region                    = var.region
  alias_name                = var.stage_name
  lambda_source_bucket      = aws_s3_object.santa_api_source.bucket
  lambda_source_key         = aws_s3_object.santa_api_source.key
  lambda_source_hash        = local.lambda_source_hash
  endpoint                  = "preflight"
  lambda_memory_size        = 256
  api_gateway_execution_arn = aws_api_gateway_rest_api.api_gateway.execution_arn
  log_retention_in_days     = var.log_retention_in_days

  env_vars = {
    REGION        = var.region
    DYNAMODB_NAME = local.dynamodb_table_name
  }
}


module "eventupload_function" {
  source = "./modules/lambda/api-handler"

  prefix                    = var.prefix
  region                    = var.region
  alias_name                = var.stage_name
  lambda_source_bucket      = aws_s3_object.santa_api_source.bucket
  lambda_source_key         = aws_s3_object.santa_api_source.key
  lambda_source_hash        = local.lambda_source_hash
  endpoint                  = "eventupload"
  lambda_memory_size        = 256
  lambda_timeout_seconds    = var.eventupload_lambda_timeout_seconds
  api_gateway_execution_arn = aws_api_gateway_rest_api.api_gateway.execution_arn
  log_retention_in_days     = var.log_retention_in_days

  env_vars = {
    REGION        = var.region
    HANDLER       = var.eventupload_handler
    FIREHOSE_NAME = local.firehose_name
    KINESIS_NAME  = var.eventupload_kinesis_name
    LAMBDA_NAME   = var.eventupload_output_lambda_name

    EVENTS_DYNAMODB_NAME = module.rule_store.events_dynamodb_table_name
    # Only the item listing the rules whose allowed executions are stored is read from it
    DYNAMODB_NAME = local.dynamodb_table_name
  }
}


module "ruledownload_function" {
  source = "./modules/lambda/api-handler"

  prefix                    = var.prefix
  region                    = var.region
  alias_name                = var.stage_name
  lambda_source_bucket      = aws_s3_object.santa_api_source.bucket
  lambda_source_key         = aws_s3_object.santa_api_source.key
  lambda_source_hash        = local.lambda_source_hash
  endpoint                  = "ruledownload"
  lambda_memory_size        = 512
  api_gateway_execution_arn = aws_api_gateway_rest_api.api_gateway.execution_arn
  log_retention_in_days     = var.log_retention_in_days

  env_vars = {
    REGION        = var.region
    DYNAMODB_NAME = local.dynamodb_table_name
  }
}


module "postflight_function" {
  source = "./modules/lambda/api-handler"

  prefix                    = var.prefix
  region                    = var.region
  alias_name                = var.stage_name
  lambda_source_bucket      = aws_s3_object.santa_api_source.bucket
  lambda_source_key         = aws_s3_object.santa_api_source.key
  lambda_source_hash        = local.lambda_source_hash
  endpoint                  = "postflight"
  lambda_memory_size        = 512
  api_gateway_execution_arn = aws_api_gateway_rest_api.api_gateway.execution_arn
  log_retention_in_days     = var.log_retention_in_days

  env_vars = {
    REGION        = var.region
    DYNAMODB_NAME = local.dynamodb_table_name
  }
}
