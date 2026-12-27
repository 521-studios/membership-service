# membership-service

Shared games and members for 521 Studios apps. See CLAUDE.md and 521-architect `docs/architecture/membership-service.md`.

## Rotating the origin-verify secret

The lets-roll CloudFront distribution sends the secret `membership-service/<env>/origin-verify` as `X-Origin-Verify` on `/api/membership/*`, and the Lambda answers 403 to any request without it. The Lambda reads the secret's AWSCURRENT and AWSPREVIOUS values only at a cold start. So warm instances must be recycled before CloudFront switches to a new value. Never print the value. As of 2026-12-27 the route is still pending, staging first, in infra-frontend #46.

Set `P=521-Staging-Admin` or `P=521-Production-Admin`, and `ENV=staging` or `ENV=production`. The region is us-east-2.

1. Put a new value in the secret. The old value becomes AWSPREVIOUS.
   `aws --profile $P --region us-east-2 secretsmanager put-secret-value --secret-id membership-service/$ENV/origin-verify --secret-string "$(openssl rand -hex 24)"`
2. Recycle the Lambda so every instance loads both values. Any configuration change does it; wait for it to finish:
   `aws --profile $P --region us-east-2 lambda update-function-configuration --function-name membership-service-$ENV --description "origin-verify rotated $(date -u +%F)"`
   `aws --profile $P --region us-east-2 lambda wait function-updated --function-name membership-service-$ENV`
   The next Terraform apply clears the description again, which is harmless.
3. Apply infra-frontend, which reads the secret's AWSCURRENT into the distribution. A secret change pushes nothing, so dispatch it:
   `gh workflow run terraform-apply.yml -R 521-studios/infra-frontend -f environment=$ENV`
4. Check healthz through the distribution (`lets-roll.staging.521studios.com` or `lets-roll.521studios.com`):
   `curl -s -o /dev/null -w '%{http_code}\n' https://<host>/api/membership/healthz` should print 200. The Lambda logs `origin gate: X-Origin-Verify did not match` for a wrong value.

Rotate again only after step 3 has been applied, because a second rotation drops the value CloudFront may still be sending.
