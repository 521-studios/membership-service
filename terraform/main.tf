terraform {
  required_version = ">= 1.6"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.6"
    }
  }
  backend "s3" {
    # bucket + key are passed via -backend-config at init (see deploy.yml)
    region = "us-east-2"
  }
}

provider "aws" {
  region = var.aws_region
}

data "aws_caller_identity" "current" {}

locals {
  name = "membership-service-${var.env}"
  tags = {
    Project     = "membership-service"
    Environment = var.env
    Service     = local.name
    ManagedBy   = "terraform"
  }
  # The account's one alarm topic, 521-infra's. Who hears it is set there.
  alarm_topic_arn = "arn:aws:sns:${var.aws_region}:${data.aws_caller_identity.current.account_id}:521studios-${var.env}-alarms"
}

# ─── DynamoDB: one table ─────────────────────────────────────────────────────
# GAME#<id>/META, USER#<sub>/GAME#<id>, USER#<sub>/PROFILE (internal/store).
resource "aws_dynamodb_table" "members" {
  name                        = local.name
  billing_mode                = "PAY_PER_REQUEST"
  hash_key                    = "pk"
  range_key                   = "sk"
  deletion_protection_enabled = var.env == "production"

  attribute {
    name = "pk"
    type = "S"
  }
  attribute {
    name = "sk"
    type = "S"
  }

  point_in_time_recovery {
    enabled = true
  }

  tags = local.tags
}

# ─── Secrets Manager: CloudFront origin-verify header value ──────────────────
# The lets-roll distribution sends it as X-Origin-Verify on /api/membership/*;
# the Lambda 403s requests without it. Staging's value is generated here;
# production's is Devon's to set out of band.
resource "random_password" "origin_verify" {
  count   = var.env == "production" ? 0 : 1
  length  = 48
  special = false
}

resource "aws_secretsmanager_secret" "origin_verify" {
  name = "membership-service/${var.env}/origin-verify"
  tags = local.tags
}

resource "aws_secretsmanager_secret_version" "origin_verify" {
  count         = var.env == "production" ? 0 : 1
  secret_id     = aws_secretsmanager_secret.origin_verify.id
  secret_string = random_password.origin_verify[0].result
}

# ─── IAM ─────────────────────────────────────────────────────────────────────
data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

# The deploy role may only create this role under 521-infra's runtime boundary.
resource "aws_iam_role" "lambda" {
  name                 = local.name
  assume_role_policy   = data.aws_iam_policy_document.lambda_assume.json
  permissions_boundary = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:policy/${local.name}-runtime-boundary"
  tags                 = local.tags
}

resource "aws_iam_role_policy_attachment" "basic" {
  role       = aws_iam_role.lambda.name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
}

# TransactWriteItems has no IAM action of its own: each Put or Delete in it
# is checked as PutItem or DeleteItem.
data "aws_iam_policy_document" "lambda" {
  statement {
    actions   = ["dynamodb:GetItem", "dynamodb:PutItem", "dynamodb:DeleteItem", "dynamodb:Query", "dynamodb:BatchGetItem", "dynamodb:Scan"]
    resources = [aws_dynamodb_table.members.arn]
  }
  statement {
    actions   = ["secretsmanager:GetSecretValue"]
    resources = [aws_secretsmanager_secret.origin_verify.arn]
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = local.name
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda.json
}

# ─── Lambda ──────────────────────────────────────────────────────────────────
resource "aws_cloudwatch_log_group" "api" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = 14
  tags              = local.tags
}

resource "aws_lambda_function" "api" {
  function_name    = local.name
  role             = aws_iam_role.lambda.arn
  filename         = var.lambda_zip_path
  source_code_hash = filebase64sha256(var.lambda_zip_path)
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  architectures    = ["arm64"]
  memory_size      = 256
  timeout          = 15 # key fetch (up to 5 s) + DynamoDB retries

  reserved_concurrent_executions = 20

  environment {
    variables = {
      ENV                     = var.env
      OIDC_ISSUER             = var.oidc_issuer
      TABLE                   = aws_dynamodb_table.members.name
      ORIGIN_VERIFY_SECRET_ID = aws_secretsmanager_secret.origin_verify.arn
    }
  }

  depends_on = [aws_cloudwatch_log_group.api, aws_iam_role_policy.lambda]
  tags       = local.tags
}

# Public Function URL behind CloudFront: auth NONE, gated by X-Origin-Verify in
# the app, then by service tokens. The raw URL is never handed to clients.
resource "aws_lambda_function_url" "api" {
  function_name      = aws_lambda_function.api.function_name
  authorization_type = "NONE"
}

# An auth-NONE Function URL still needs both public grants in the resource policy.
resource "aws_lambda_permission" "url" {
  statement_id           = "AllowPublicFunctionUrl"
  action                 = "lambda:InvokeFunctionUrl"
  function_name          = aws_lambda_function.api.function_name
  principal              = "*"
  function_url_auth_type = "NONE"
}

resource "aws_lambda_permission" "invoke_via_url" {
  statement_id             = "AllowPublicInvokeViaUrl"
  action                   = "lambda:InvokeFunction"
  function_name            = aws_lambda_function.api.function_name
  principal                = "*"
  invoked_via_function_url = true
}

# ─── Alarms ──────────────────────────────────────────────────────────────────
# Errors: the function crashed or failed to start (a store error is a 500
# answer, not a Lambda error, and shows in the 5xx alarm instead).
resource "aws_cloudwatch_metric_alarm" "errors" {
  alarm_name          = "${local.name}-errors"
  alarm_description   = "membership-service crashed or failed to start. Its log, /aws/lambda/${local.name}, has the error."
  namespace           = "AWS/Lambda"
  metric_name         = "Errors"
  dimensions          = { FunctionName = aws_lambda_function.api.function_name }
  statistic           = "Sum"
  period              = 300
  evaluation_periods  = 1
  threshold           = 1
  comparison_operator = "GreaterThanOrEqualToThreshold"
  treat_missing_data  = "notBreaching"
  alarm_actions       = [local.alarm_topic_arn]
  ok_actions          = [local.alarm_topic_arn]
  tags                = local.tags
}

resource "aws_cloudwatch_metric_alarm" "throttled" {
  alarm_name          = "${local.name}-throttled"
  alarm_description   = "Lambda turned requests to membership-service away with a 429: more ran at once than its concurrency limit allows, or more came per second than 10 times that (reserved_concurrent_executions)."
  namespace           = "AWS/Lambda"
  metric_name         = "Throttles"
  dimensions          = { FunctionName = aws_lambda_function.api.function_name }
  statistic           = "Sum"
  period              = 300
  evaluation_periods  = 1
  threshold           = 1
  comparison_operator = "GreaterThanOrEqualToThreshold"
  treat_missing_data  = "notBreaching"
  alarm_actions       = [local.alarm_topic_arn]
  ok_actions          = [local.alarm_topic_arn]
  tags                = local.tags
}

# 500s: a store error or an unreachable issuer. A few in five minutes means
# Let's Roll's roster changes or the readers' lookups are failing.
resource "aws_cloudwatch_metric_alarm" "url_5xx" {
  alarm_name          = "${local.name}-5xx"
  alarm_description   = "membership-service answered 5xx at least 5 times in 5 minutes (store or issuer trouble). Search /aws/lambda/${local.name}."
  namespace           = "AWS/Lambda"
  metric_name         = "Url5xxCount"
  dimensions          = { FunctionName = aws_lambda_function.api.function_name }
  statistic           = "Sum"
  period              = 300
  evaluation_periods  = 1
  threshold           = 5
  comparison_operator = "GreaterThanOrEqualToThreshold"
  treat_missing_data  = "notBreaching"
  alarm_actions       = [local.alarm_topic_arn]
  ok_actions          = [local.alarm_topic_arn]
  tags                = local.tags
}
