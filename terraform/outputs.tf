# The lets-roll distribution's /api/membership/* origin reads these.
output "lambda_function_name" {
  value = aws_lambda_function.api.function_name
}

output "lambda_function_url" {
  value = aws_lambda_function_url.api.function_url
}

output "origin_verify_secret_arn" {
  value = aws_secretsmanager_secret.origin_verify.arn
}
