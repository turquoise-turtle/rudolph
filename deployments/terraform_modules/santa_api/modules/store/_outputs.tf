output "dynamodb_table_arn" {
  value = aws_dynamodb_table.store.arn
}

output "dynamodb_table_name" {
  value = aws_dynamodb_table.store.name
}

# The store table's stream of old images, read by the rule expiry stream function. The ARN ends in the stream's label
# (its creation time), so it changes if the stream is ever disabled and enabled again.
output "dynamodb_table_stream_arn" {
  value = aws_dynamodb_table.store.stream_arn
}

output "events_dynamodb_table_name" {
  value = aws_dynamodb_table.events.name
}

output "events_dynamodb_table_arn" {
  value = aws_dynamodb_table.events.arn
}

# KMS key of both tables. While store_kms_key_user_arns is empty, its key policy lets principals of the account use it
# through DynamoDB, so a reader of the events table (the web view) needs no extra KMS permission; once the list is
# set, or the policy otherwise tightened, the reader must be listed or granted the key through IAM.
output "kms_key_arn" {
  value = aws_kms_key.store_sse_key.arn
}
