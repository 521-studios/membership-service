# membership-service

Who the GM and players are in each Let's Roll game, for every 521 app. Go Lambda behind `/api/membership/*`. Design: `../521-architect/docs/architecture/membership-service.md`; plan: lets-roll `docs/postgres-retirement.md` (step 1). Epic: `bd_521Studios-6gju`. **New here? Read [docs/LANE.md](docs/LANE.md):** who depends on this, releasing and going back, decisions, traps, what comes next.

Stage 1: Let's Roll is the only writer (`PUT`, `DELETE`, `mem:write`); Encounter Builder and Party Treasure read (`mem:read`). Every caller is a backend with a service token.

## Layout
```
service/cmd/lambda       Lambda entrypoint (Function URL payload v2). Env: ENV, OIDC_ISSUER, TABLE, ORIGIN_VERIFY_SECRET_ID (AWSCURRENT and AWSPREVIOUS accepted)
service/cmd/forget       one person's data (oh8o9.3.3): lists it as JSON, deletes it with -delete, their games included. Run by hand after lets-roll has deleted them; it refuses while a game someone else runs still names them. Production -delete needs Devon's yes
service/internal/api     routes under /api/membership: GET games?on_behalf_of=, GET games/{id}?on_behalf_of=, PUT games/{id}, DELETE games/{id}?version=, GET game-versions, GET healthz. Origin gate first; Cache-Control: no-store on every answer
service/internal/auth    JWKS verifier (copied from dice-service) + Services.Client: X-Service-Token, aud membership-<env>-svc, the route's exact scope (mem:read, mem:write; neither implies the other), exp ≤ 5 min
service/internal/store   one DynamoDB table: GAME#<id>/META (characters as JSON), USER#<sub>/GAME#<id> ("my games", no attributes), USER#<sub>/PROFILE. All reads consistent. Put is conditional on the version it read and retries; equal version = no write, lower = StaleError; >100 transaction items = ErrTooManyItems, nothing written. Delete needs the exact stored version (else StaleError) and retries a lost race; Versions is a full consistent Scan of META rows
.reviewers/              review-loop roster (Go set from dice-service)
.githooks/pre-commit     gofmt gate (`git config core.hooksPath .githooks`)
.github/workflows/ci.yml gofmt, vet, test -race
.github/workflows/deploy.yml staging applies on merge to main; production by manual dispatch (Devon). No `environment:`: the deploy roles trust main only
terraform/               Lambda (arm64) + Function URL, table membership-service-<env> (PITR), origin-verify secret, runtime role under 521-infra's boundary, alarms to 521studios-<env>-alarms
```

## API contract (stage 1)
- Reads need exactly one non-empty `on_behalf_of` (the user's sub), else 400 `on_behalf_of_required`. Not the GM and owning no character = 404 `{"error":"game_not_found"}`, the same as no game; an unknown path is a plain 404. Archived games still answer by id and drop out of the list.
- Both reads always carry `game_system`: the string as sent, or null when not set.
- `GET games/{id}` also answers `gm_sub`, `archived_at`, `version`, and `people: [{sub,username,user_id}]` (the GM first, then each owner once; `user_id` null if they have none), for play-service's copy of the roster. Callers are backends: don't pass these on to a player's page.
- PUT body: `{name, gm_sub, archived_at, game_system, version, characters:[{id,name,owner_sub,position}], profiles:[{sub,username,user_id}]}`. Profiles cover exactly the GM and every owner. 400 for a bad id, version ≤ 0, empty gm_sub or owner_sub, a blank or repeated character id; names may be blank or long, position may be null. `game_system` is optional (absent = null, which clears a stored value) and any string is accepted. 413 over 256 KB, 409 `{stale_version, stored_version}`, 422 `too_many_member_changes`, 200 `{version, written}`.
- After a restore (6gju.17, mem:write, lets-roll's rake membership:prune): `GET game-versions` = 200 `{games:[{id,version}]}`, every game or a 500, never part. `DELETE games/{id}?version=V` deletes only if the stored version is exactly V (the listed one): 200 `{deleted}` (false if already gone), 409 `{stale_version, stored_version}`, 422 `too_many_member_changes`, 400 `invalid_request` for a bad id or anything but one positive version. Profiles stay.
- 401 `invalid_token`, 403 `insufficient_scope`, 500 for an unreachable issuer or a store error. 429 is Lambda's own, when there are too many requests: not our JSON, nothing ran, try again shortly. Never 502/503/504: lets-roll's CloudFront swaps them for its HTML page.

## Rules
- Go on ares: `GOFLAGS=-p=4 GOMAXPROCS=4 systemd-run --user --scope -q -p MemoryMax=2G -p MemorySwapMax=0 nice -n 19 ionice -c3 go test ./internal/<pkg>`; check `uptime` and /proc/pressure/memory first (TEAM.md).
- Channel-owned state over locks; a new mutex needs a comment justifying it.
- Tests use the in-memory fake in `store_test.go`, which honours only the exact condition expressions the store writes. Races are staged with its hooks, not goroutines.
