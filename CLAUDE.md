# membership-service

Who the GM and players are in each Let's Roll game, for every 521 app. Go Lambda behind `/api/membership/*`. Design: `../521-architect/docs/architecture/membership-service.md`; plan: lets-roll `docs/postgres-retirement.md` (step 1). Epic: `bd_521Studios-6gju`. Lane: 521-membership.

Stage 1: Let's Roll is the only writer (`PUT`, `mem:write`); Encounter Builder and Party Treasure read (`mem:read`). Every caller is a backend with a service token.

## Layout
```
service/internal/store   one DynamoDB table: GAME#<id>/META (characters as JSON), USER#<sub>/GAME#<id> ("my games", no attributes), USER#<sub>/PROFILE. All reads consistent. Put is conditional on the version it read and retries; equal version = no write, lower = StaleError; >100 transaction items = ErrTooManyItems, nothing written
.reviewers/              review-loop roster (Go set from dice-service)
.githooks/pre-commit     gofmt gate (`git config core.hooksPath .githooks`)
.github/workflows/ci.yml gofmt, vet, test -race
```

## Rules
- Go on ares: `GOFLAGS=-p=4 GOMAXPROCS=4 nice -n 19 ionice -c3 go test ./internal/<pkg>`; check `uptime` and /proc/pressure/memory first (TEAM.md).
- Channel-owned state over locks; a new mutex needs a comment justifying it.
- Tests use the in-memory fake in `store_test.go`, which honours only the exact condition expressions the store writes. Races are staged with its hooks, not goroutines.
