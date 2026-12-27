// Command lambda is the membership service's Lambda entrypoint (Function URL
// payload v2).
//
// Environment: ENV (staging, production: the token audience is
// membership-<ENV>-svc), OIDC_ISSUER (auth-service), TABLE, and
// ORIGIN_VERIFY_SECRET_ID.
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"time"

	"github.com/521studios/membership-service/internal/api"
	"github.com/521studios/membership-service/internal/auth"
	"github.com/521studios/membership-service/internal/store"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	smtypes "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
	"github.com/awslabs/aws-lambda-go-api-proxy/httpadapter"
)

func main() {
	// Under Lambda's 10 s init limit, so a hung call logs its own error.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	env, issuer, table := os.Getenv("ENV"), os.Getenv("OIDC_ISSUER"), os.Getenv("TABLE")
	if env == "" || issuer == "" || table == "" {
		log.Fatal("startup: ENV, OIDC_ISSUER and TABLE are required")
	}
	awsCfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("startup: aws config: %v", err)
	}
	verifier, err := auth.NewVerifier(ctx, auth.Config{Issuer: issuer})
	if err != nil {
		log.Fatalf("startup: verifier: %v", err)
	}
	h, err := api.New(
		originVerify(ctx, secretsmanager.NewFromConfig(awsCfg)),
		auth.Services{Verifier: verifier, Audience: "membership-" + env + "-svc"},
		&store.Store{DB: dynamodb.NewFromConfig(awsCfg), Table: table},
	)
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	lambda.Start(httpadapter.NewV2(h).ProxyWithContext)
}

// originVerify reads the CloudFront origin secret's current value and,
// during a rotation, its previous one, so CloudFront can switch without 403s.
func originVerify(ctx context.Context, sm *secretsmanager.Client) []string {
	id := os.Getenv("ORIGIN_VERIFY_SECRET_ID")
	if id == "" {
		log.Fatal("startup: ORIGIN_VERIFY_SECRET_ID is required")
	}
	var values []string
	for _, stage := range []string{"AWSCURRENT", "AWSPREVIOUS"} {
		sec, err := sm.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: &id, VersionStage: &stage})
		var notFound *smtypes.ResourceNotFoundException
		switch {
		case stage == "AWSPREVIOUS" && errors.As(err, &notFound): // never rotated
		case err != nil:
			log.Fatalf("startup: origin-verify secret %s: %v", stage, err)
		case sec.SecretString != nil && strings.TrimSpace(*sec.SecretString) != "":
			values = append(values, *sec.SecretString)
		}
	}
	return values // api.New refuses an empty list
}
