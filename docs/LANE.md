# membership-service: what a new worker needs to know

Written 2027-01-02, when the standing session for this repo closed. For someone with no history here. [CLAUDE.md](../CLAUDE.md) has the code layout and the exact API contract, and isn't repeated.

Checked against these commits of `main`:

| Repo | Commit |
|---|---|
| membership-service | `0d14cffa771baa46cf75731d6fca161f85ac5205` |
| 521-architect | `e26954824fc75d4e768271cf181651a2a023d545` |
| encounter-builder-api | `6661200290c3e859da241caca4b19f2c23e20f95` |
| party-treasure-api | `01396af660909ee3555905d128091205fc3edc34` |
| lets-roll (private) | `667386957e44a2990f2f0d89d0a69211376d0779` |
| play-service (private) | `c6d2d372e143d6c5b2c01e6fde7122befc527016` |
| auth-service (private) | `df28232a4536e7cabeab443992958a232e05e525` |

Ids such as `6gju` are tickets in our private tracker (`bd_521Studios-6gju`). Anything about one that matters here is also said here.

## What it is

It answers one question for every 521 app: **who is in a Let's Roll game?** It holds each game's name, GM, archived state, game system and characters with their owners, plus each person's username.

- **Ours:** this repo, its Lambda, its DynamoDB table, its alarms.
- **Not ours:**
  - Dice, sheets, initiative and combat: Let's Roll now, play-service later.
  - Accounts, tokens and which apps a person may open: auth-service.
  - The CloudFront route `/api/membership/*`: infra-frontend. The deploy roles and the limit on what the Lambda's role may do: infra.
  - Party Treasure's own parties. They stay there ("Not planned" in the design).
- **Today it's a copy.** Let's Roll's Postgres is the authority until stage 3. If the table were lost, Let's Roll's resend would rebuild it (the task gives every game a new, higher version).

Design: 521-architect [`membership-service.md`](https://github.com/521-studios/521-architect/blob/main/docs/architecture/membership-service.md). The plan it's part of: lets-roll `docs/postgres-retirement.md`.

## Who writes: Let's Roll only

Let's Roll's server is the only holder of `mem:write`. The code is `lib/membership_service.rb` there.

**It sends the whole game** (`PUT games/{id}`) each time one of these changes: a character is made, claimed, renamed, deleted or reordered; the GM changes; the game is renamed, archived, or given another game system; a person's account is deleted. Initiative, hit points and portraits don't send.

- **The send comes just before Let's Roll commits.** If it fails, the change is undone and the person reads "that change wasn't saved. Please try again in a few minutes". So while this service or auth-service is down, rosters can't change, but rolling and combat go on.
- **A new game is the exception:** committed first, then sent. If that send fails, a retry, the next change or the nightly resend repairs it.
- **Each send has a higher version**, from a Postgres sequence. We refuse a lower one with 409, and treat an equal one as a repeat (200, nothing written).
- **It waits at most 2 seconds to connect and 4 to read.** Keep `PUT` well under that.
- **Let's Roll can be taken off this service** in an emergency, so that rosters change without us. The steps are on `6gju`; in production they need Devon's yes. The readers then see old rosters until the next resend.

**The nightly resend** sends every game again, archived ones too, at **07:00 UTC** in both environments (`rake membership:resend`, lets-roll `terraform/membership_resend.tf`). It repairs anything that drifted. It carries on past a game that fails, then exits non-zero, which raises an alarm. It ends with `sent N, failed N, skipped with no GM N`; on 2027-01-01 production sent 25 and failed 0. On staging it must finish before Let's Roll's staging stops at 08:00 UTC.

Two more tasks there: `membership:verify` compares both sides and changes nothing. `membership:prune` removes games Let's Roll no longer has after a database restore (lets-roll `docs/membership-snapshot-restore.md`).

## Who reads

All are servers. Each sends a service token from auth-service in `X-Service-Token`, for audience `membership-<env>-svc`, valid at most 5 minutes, and names the person it asks for in `on_behalf_of`. A browser never calls us.

| Caller | Scope | Asks |
|---|---|---|
| Encounter Builder | `mem:read` | A person's games, for the Let's Roll game picker; one game, to check its GM |
| Party Treasure | `mem:read` | A person's games, on its home page; one game, when a linked party opens, and to find the GM of a player it lets in |
| Let's Roll | `mem:write`, and `mem:read` for `membership:verify` only | |
| play-service | `mem:read`, staging only | Nothing on `main` yet. A draft asks on every load of a game (`lwkro.10`). Production needs a registration in auth-service and Devon's yes |

- **Neither scope includes the other.** `mem:write` also covers listing every game's version, so that a reader can't list all games.
- **Only the 404 `game_not_found` means "not in this game".** Encounter Builder and Party Treasure answer 502 for anything else. Keep that difference: a fault of ours must never look like "you're not in this game".
- **Each reader has a switch back.** `MEMBERSHIP: "false"` in its `.github/workflows/deploy.yml` makes it ask Let's Roll again. It stops working once `6gju.16` closes that route, and Party Treasure can't let a GM's players in while it's off.

## `gm_sub`, and what depends on it

`GET games/{id}` also answers `gm_sub`, `archived_at`, `version` and `people` (live in production since 2027-01-02). The list doesn't, by decision (521-Architect and the PM, 2027-01-01): Party Treasure reads the few games it needs one at a time.

- **Party Treasure** names the GM as the inviter when it lets a player in (next section). Without `gm_sub` those players stay out.
- **play-service** will copy the roster from `people`, `gm_sub` and `version`.
- **They're for servers.** None of the four may reach a page.

### Invites into an app that isn't open to everyone

Devon, 2027-01-01. The full rules are 521-architect [`admin-app.md`](https://github.com/521-studios/521-architect/blob/main/docs/architecture/admin-app.md) §3.1 to §3.3.

- **An invite opens that app only.**
- **One exception:** a player in a Let's Roll game also gets Party Treasure, if Party Treasure already holds something for that game. Archived games, and games the person runs, don't count.
- **Nobody is ever shut out of a Let's Roll game they're in,** whatever apps they have.
- Each person can let 20 others into an app, each app has a switch for invites, and someone an admin removed stays out.

**This service decides none of that.** It only says who the GM is. The app makes the call, and auth-service keeps the lists. Don't put app access in here.

## The limit of 20

At most 20 copies of the Lambda run at once (`reserved_concurrent_executions`, `terraform/main.tf`), so a flood here can't use up what the other services share. The most seen before it was set was 9 on staging and 3 in production.

- **Above it, AWS answers 429 itself.** It isn't our JSON, and nothing ran. Let's Roll then refuses the roster change, and the readers answer 502. So too low a limit stops people joining games.
- **Alarm `-throttled`** fires on the first request turned away. Raise the number if it's real use. **play-service asking on every load will raise use,** so look again then.
- **The account's shared pool** shrinks by whatever we reserve. Its size and the request to raise it are in `nils2`. Read that before changing the number.

## Build, test, release

Production changes only by hand, and only with Devon's yes. Work goes by pull request, merged by the PM once CI is green and the review has settled. Nobody pushes to `main`.

**Before a merge** (from the repo's root; CI runs gofmt, vet and the tests, the rest is by hand):

```bash
cd service
test -z "$(gofmt -l .)" && go vet ./... && echo ok
go test -race ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...   # want: No vulnerabilities found.
cd ../terraform && tofu fmt -check && tofu init -backend=false -input=false && : > ../function.zip && tofu validate; rm -f ../function.zip
```

`tofu init` leaves about 800 MB in `terraform/.terraform` (ignored by git); delete it afterwards.

On our shared dev box, limit the Go commands: `GOFLAGS=-p=4 GOMAXPROCS=4 systemd-run --user --scope -q -p MemoryMax=2G -p MemorySwapMax=0 nice -n 19 <command>`.

If the API changes, also check both readers (`service/internal/membership/client.go` in each) and `lib/membership_service.rb`. New fields are safe, because the readers decode only the ones they name. Anything renamed or removed isn't.

**Staging** deploys itself on each merge to `main`. **Production** deploys what's on `main`:

```bash
gh workflow run deploy.yml -R 521-studios/membership-service -f environment=production
```

**Before asking for a release, and after every deploy,** run this. It changes nothing. It needs AWS sign-in, `go`, `jq` and `unzip`.

```bash
ENV=staging                     # or production
WANT=$(git rev-parse origin/main)
case $ENV in staging) P=521-Staging-Admin; HOSTS="lets-roll.staging.521studios.com";;
  production) P=521-Production-Admin; HOSTS="lets-roll.org www.lets-roll.org lets-roll.521studios.com";; esac
export AWS_PROFILE=$P AWS_REGION=us-east-2; FN=membership-service-$ENV; D=$(mktemp -d)
aws lambda get-function --function-name $FN --query '[Configuration.LastUpdateStatus,Concurrency.ReservedConcurrentExecutions]' --output text   # Successful 20
curl -s -o "$D/f.zip" "$(aws lambda get-function --function-name $FN --query Code.Location --output text)" && unzip -qo "$D/f.zip" bootstrap -d "$D"
go version -m "$D/bootstrap" | grep -F "vcs.revision=$WANT" || echo "FAIL: another commit is deployed"
for H in $HOSTS; do
  curl -s -o /dev/null -w "$H healthz %{http_code} (want 200)\n" https://$H/api/membership/healthz
  curl -s -w " $H no token %{http_code} (want 401 invalid_token)\n" "https://$H/api/membership/games?on_behalf_of=release-check"
done
curl -s -o /dev/null -w "straight to the Lambda %{http_code} (want 403)\n" "$(aws lambda get-function-url-config --function-name $FN --query FunctionUrl --output text)api/membership/healthz"
aws cloudwatch describe-alarms --alarm-name-prefix $FN --query 'MetricAlarms[].[AlarmName,StateValue]' --output text   # three, all OK
aws logs filter-log-events --log-group-name /aws/lambda/$FN --start-time $(date -d '-24 hours' +%s000) --filter-pattern '"client="' --query 'events[].message' --output text | grep -oE '(read games?|put game): client=[^ ]+' | sort | uniq -c   # who really used it
```

**These probes don't test a real token.** Real use does: on staging, rename a made-up game in Let's Roll and see the new name in Party Treasure, and open Encounter Builder's game picker. In production, wait for a real read and a real write in the log. Logs are kept 14 days.

**The way back:** revert the pull request, merge it, deploy. That also puts staging back.

- **Faster, for production:** re-run the last good production run, which builds its own commit again: `gh run list -R 521-studios/membership-service --workflow deploy.yml`, then `gh run rerun <id>` (GitHub allows it for 30 days). We've never had to. Revert on `main` too, or the next release brings the fault back.
- **A deploy that would delete something is refused** unless it's started with `-f confirm_destroy=true`. Going back to before `e6483e94` deletes the `-throttled` alarm, so it needs that, and a re-run can't add it. To undo the limit, change the number instead.
- **Before taking `gm_sub` out,** take back whatever reads it in Party Treasure and play-service.
- No release so far changed stored data in a way that needs undoing.

Rotating the secret CloudFront sends us: [README](../README.md#rotating-the-origin-verify-secret).

## Deleting a person's data

`service/cmd/forget` lists what we hold about one person, and deletes it with `-delete`. Its header has the commands; the order across all apps is in 521-architect `docs/architecture/delete-my-data.md`.

- **Delete them in Let's Roll first.** Otherwise the nightly resend puts their games back. The command refuses while a game someone else runs still names them.
- **Games they run are deleted for everyone,** unless they ask us first to hand them over (Devon, 2026-12-30).
- **Each production `-delete` needs Devon's yes.** Test only with made-up people, on staging.

## What comes next: retiring Postgres

The goal is Devon's (2026-12-27): "to retire postgres entirely". The epics are `6gju` (this service) and `lwkro` (the whole plan).

| Step | Ticket | State |
|---|---|---|
| 1. Other apps read from here | `6gju` | Live in both environments since December 2026 |
| Let's Roll's `/api/v1/games` stops accepting Encounter Builder and Party Treasure | `6gju.16` | Let's Roll's work. Only after one real game night in production with both reading from here. It ends the readers' switch back |
| 2. Portraits move here, into a private S3 bucket | `lwkro.2` | Not started. Needs a bucket, and a grant from infra |
| 3. This service takes the writes, with the Pixels coordinator role and the spare portraits | `lwkro.15` | Not started. Needed before any game can move to play-service (`lwkro.16`) |

When stage 3 starts, these facts on this page stop being true: Let's Roll is the only writer, the table is only a copy, and the nightly resend may send every game. Membership must refuse Let's Roll's roster for a game that has moved, and the resend must skip it, or its alarm goes off every day (521-architect `live-play-service.md`, "Moving a game").

## Decisions that stand

| Date | Decision | By |
|---|---|---|
| 2026-12-22 | Portraits: "right now we have no shared place for the character icon, so leave it as let's roll owned, and we'll eventually have to pull a campaign service out of this for everyone to share" | Devon |
| 2026-12-27 | Separate services, this one first: "we need the membership service for other apps like encounters and party treasure, so that's why we are breaking this out" | Devon |
| 2026-12-27 | While this service is down, a roster change is refused with a message, not saved for later. Making a new game still works | Devon |
| 2026-12-29 | The one `DELETE` is for games lost in a restore, and only at the exact version listed | 521-Architect |
| 2026-12-30 | "we'll add game system as an option to membership. might as well add that today." | Devon |
| 2026-12-30 | A deleted person's games go for everyone, unless handed over first | Devon |
| 2027-01-01 | The Pixels coordinator role and spare portraits are kept, and move here | Devon |
| 2027-01-01 | Tokens: move from `jwx` v2 to `golang-jwt` v5, copying play-service's key cache unchanged (`wydec`) | 521-Auth |

## Traps

- **Never answer 502, 503 or 504.** Let's Roll's CloudFront replaces them with its own HTML page. Use 500.
- **A `PUT` or `DELETE` through CloudFront needs the header `x-amz-content-sha256`** with the body's SHA-256 (of the empty string, for no body). Without it AWS refuses the request before we see it.
- **`game_system` null means nobody said.** An unknown value isn't an error, and must never be read as Pathfinder 2.
- **A `PUT` without `game_system` clears the stored one.** The same will go for any optional field added later, so Let's Roll must send it before anyone relies on it.
- **A character held for a player is sent with the GM as its owner,** so the game isn't in that player's list until they claim it.
- **Ids are text here and numbers in Let's Roll.** `"10"` sorts after `"9"` (`store.NumLess`). play-service turns them into numbers, because the page needs that.
- **`gm_sub` and `owner_sub` are auth-service's `sub`,** never Let's Roll's integer user id. They look the same for older accounts, so a mix-up passes a careless test.
- **More than 100 rows in one change is refused** (422, nothing written): DynamoDB's limit for a transaction.
- **Usernames are written just before the game,** not in the same transaction. Two sends at the same moment can leave the older username until the next send.
- **After a restore of Let's Roll's database,** move its version sequence past the highest version held here, or every send is refused as stale.
- **The origin secret is read only at a cold start.** Changing its value without the README's steps locks everyone out.
- **A new alarm reads `INSUFFICIENT_DATA`** for about a minute after it's made.
- **Don't base a pull request on a branch that gets deleted at merge.** GitHub closes it (#2 was lost that way and became #3).
- **lets-roll's terraform:** don't copy a container definition from another task definition. That broke every staging deploy once. It's fixed there; see the comment in `membership_resend.tf` first.

## Documents that are out of date

Found while writing this, in other repos, and not changed from here:

- 521-architect `membership-service.md` says `gm_sub` is "not built yet", and leaves out `archived_at`, `version`, `people` and play-service.
- 521-architect `admin-app.md` §3.3 says this service "doesn't return it today". It does.
- lets-roll `docs/postgres-retirement.md` says in its introduction that only step 1's sends are built. The reads are live too.
