# membership-service

Shared games and members for 521 Studios apps. See CLAUDE.md and 521-architect `docs/architecture/membership-service.md`.

## Rotating the origin-verify secret

CloudFront sends the secret `membership-service/<env>/origin-verify` as `X-Origin-Verify`, and the Lambda answers 403 to any request without it. The Lambda reads the secret's AWSCURRENT and AWSPREVIOUS values only at a cold start. So warm instances must be recycled before CloudFront switches to a new value. Never print the value.

1. Put a new value in the secret. The old value becomes AWSPREVIOUS.
   `aws secretsmanager put-secret-value --secret-id membership-service/<env>/origin-verify --secret-string "$(openssl rand -hex 24)"`
2. Recycle the Lambda so every instance loads both values. Any configuration change does it:
   `aws lambda update-function-configuration --function-name membership-service-<env> --description "origin-verify rotated $(date -u +%F)"`
   The next Terraform apply clears the description again, which is harmless.
3. Apply infra-frontend for `<env>`. The distribution reads the secret's AWSCURRENT, so it switches to the new value.
4. Check that healthz answers 200 through the distribution. Lambda logs `origin gate: X-Origin-Verify did not match` for a wrong value.

Rotate again only after step 3 has been applied, because a second rotation drops the value CloudFront may still be sending.
