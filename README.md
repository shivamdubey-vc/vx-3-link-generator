# vx-3-link-generator

Creates `LINK_COUNT` links (default 288) for **every eligible (affiliate, ASIN) pair** (the weekly rule under
"Eligibility") through vx-3-backend's own API. It is meant to run from cron, once a week.

## How it works
1. **Plan (DB, read-only).** The tool reads the following, with the same rules the backend applies:
   - affiliates: `user` table (missing or disabled affiliates are skipped)
   - ASIN pre-checks: catalog presence, status `active`/`out_of_stock`, not hidden, private access
   - each ASIN's active campaign in `GEO_ID`
   - each campaign's source (network)
   - links already created

   Only the missing names are created, so re-runs fill the gap and never duplicate.

## Link names
Each link is named `<affiliate>_<asin>_L<nnn>_<YYYYMMDD>`, e.g. `AFF125984_B0006VP84Q_L001_20261222`:

- `L001` … `L<LINK_COUNT>` is the link's slot for that (affiliate, ASIN): L001 … L288 by default, padded to 3
  digits (4 once `LINK_COUNT` passes 999).
- The date is the day the run started, in UTC. One run uses one date, even if it crosses midnight.
- A slot that already exists for the pair, under **any** date, is not created again. A later run creates only the
  missing slots, stamped with its own date. So the weekly run never adds a second set of 288 links per pair.
- The backend stores a name as `<AFF>_API_<name>`; both that form and the bare name are matched.
  Old-format names (`<prefix>_001`, from before this convention) do not count as slots.
2. **Auth.** One long-lived admin token (`ADMIN_API_TOKEN`) mints an 8-hour token for each affiliate with
   `POST /proxy-login` ("login as affiliate"). This does not log the affiliate out of their own session.
3. **Create.** `POST /generate-link?geo_id=<GEO>` runs as that affiliate with `link_type: "system"`.
   The backend makes the vendor call, computes the payout chain and writes `link` + `campaign_payout_summary`.
4. **Pacing.** Each source runs in its own goroutine. It is paced `RATE_MULTIPLIER` (default 5) times slower
   than the backend's own limiter (backend 1000 ms → here 5000 ms between two calls):

   | source | backend | here (×5) |
   |---|---|---|
   | levanta | 12/s | 417 ms |
   | archer, partnerboost | 5/s | 1 s |
   | wayward, maverickx | 3/s | 1.67 s |
   | artemis | 0.3/s | 16.7 s |
   | impact | 0.25/s | 20 s |
   | direct | not limited | `DIRECT_INTERVAL_MS` (1 s) |

   Override any source with `<SOURCE>_INTERVAL_MS`. Retries wait on the same pacer.

Outcomes per call:

| Response | What the tool does |
|---|---|
| 200 | created |
| 409 | duplicate (counted, not an error) |
| 401 | re-mints the proxy token once |
| 429/5xx/network | backoff 2/8/18s, retried up to `MAX_RETRIES` times (default 3 retries = 4 attempts) |
| 400/403/404 | the (affiliate, ASIN) pair is dropped with the backend's error |
| admin token rejected (`/proxy-login` 401) | the whole run stops |
| `/proxy-login` 404/405 (route missing) | the whole run stops |
| `/proxy-login` other error, no token in a 200, or still failing after retries | that affiliate is skipped for the rest of the run (one login attempt per affiliate per run) |

A 200 from `/proxy-login` without a `token` field is reported with its status, `Content-Type`, the JSON key
names and the `Set-Cookie` cookie names. Values are never logged.

Exit codes: `0` ok · `1` some links failed or did not run · `2` config, DB, admin-token or proxy-login-route error.

## Failure isolation
A failure stays inside the smallest unit it belongs to:

| what fails | what stops | what carries on |
|---|---|---|
| one affiliate (proxy-login refused or unreachable) | that affiliate's pairs | every other affiliate |
| one ASIN (`/generate-link` 400/403/404) | that (affiliate, ASIN) pair | every other pair |
| one link (429/5xx/network) | nothing: retried `MAX_RETRIES` times, then counted as failed | the pair moves on to its next name |
| one source (`SOURCE_MAX_CONSECUTIVE_FAILURES` links in a row still failing after retries, default 10; or a panic) | that source; its remaining links are `not_run` | every other source |

Only a link that gave up after its retries counts toward the source limit; a created or duplicate link resets
it, and affiliate or ASIN refusals do not count. `SOURCE_MAX_CONSECUTIVE_FAILURES=0` turns the limit off.
Links that were not run are created by the next run, since only missing names are created.

**DB retries.** The connect, the planning reads, the blue-green pointer lookups and every eligibility step
(table check, compute, store, load) are retried after a transient database error (dropped connection, server
restart, connection slots full): 3 attempts, 2s then 8s apart, logged as `WARN db <step> attempt=…`. Any other
error (missing table, bad query, statement timeout) fails at once, because a retry cannot fix it. A pointer row
that is missing or blank falls back to the default table, but a pointer that cannot be READ is an error: the
tool never silently picks the wrong blue-green half.

## Failures report
At the end of every run (including `--dry-run`) the tool writes `failed_<YYYYMMDD-HHMMSS>.csv` into
`FAILURES_DIR` (default: the current directory). There is one row for every (affiliate, ASIN) pair that did
not fully succeed. If nothing failed, no file is written and the log says `failures none`. Otherwise it logs
`failures file=<path> rows=<n>`.

Columns: `affiliate, asin, campaign_id, source, status, wanted, existing, created, dup, failed, not_run, reason`

| status | meaning | reason |
|---|---|---|
| `skipped` | blocked at plan time, no call made | the pre-check that failed, e.g. `ASIN is hidden`, `no active campaign for this ASIN in geo US` |
| `failed` | every attempted link failed | the backend error, e.g. `HTTP 400: …`, or `gave up after N attempts: …` |
| `partial` | some links created, some failed | the last error |
| `not_run` | these links never ran | `run stopped: …` (admin token rejected or proxy-login route missing), `run cancelled`, `source stopped after N consecutive failures: …` or `source panicked: …` |

The same reasons also appear in the log as `SKIP` / `ERROR` lines. A failure to write the CSV is logged as
`WARN` and does not change the exit code.

**Requires the vx-3-backend change that accepts `link_type: "system"`.** Until that is deployed the backend ignores
the field and stores `manual`. The tool logs a WARN once per run when that happens.

## Eligibility (which pairs get links)
The pairs come only from a weekly business rule. There is no fixed affiliate or ASIN list:

- **Eligible ASIN:** total `units_sold` (all affiliates, all sources) is **more than** `ELIG_MIN_ASIN_UNITS`
  (default 50) in the `ELIG_WINDOW_DAYS` (default 90) days before the week's Monday
  (`date >= monday - 90 days AND date < monday`).
- **Eligible affiliate for that ASIN:** their own `units_sold` on the ASIN, over **all time**, is **at least**
  `ELIG_MIN_AFFILIATE_UNITS` (default 10).

The house affiliate `AFF109246` is never made eligible in prod. `ELIG_EXCLUDE_AFFILIATES` (comma list) adds more
affiliates to exclude; `AFF109246` stays excluded whatever it says. Its units still count toward an ASIN's 90-day total, because that total covers all affiliates.

The report's `affiliate_id` is trimmed before grouping, so `AFF1` and `AFF1 ` count as one affiliate.

Status is ignored. Units come from the active report half (`{prefix}frontend_attribution_report` pointer) for
`GEO_ID`. The ASIN is the sold ASIN (the report's `asin` column).

Each run does three steps, each with its own flag (all default `true`):

| flag | step |
|---|---|
| `--refresh-asins` | compute the eligible ASINs and store them in `{prefix}eligible_asin`, if this week is not stored yet |
| `--refresh-affiliates` | compute the eligible affiliates for those ASINs and store them in `{prefix}eligible_affiliate_asin`, if this week is not stored yet |
| `--create-links` | create `LINK_COUNT` links per eligible pair through the normal flow above (existing names are skipped) |

`--recompute` (default `false`) recomputes a week that is already stored (see "Resume").

- A step that is turned off uses the latest stored week on or before the run's week. The run fails if
  nothing is stored yet.
- `--as-of=YYYY-MM-DD` picks the week (it is snapped to that week's Monday). The default is the
  current week's Monday, in UTC.
- `--dry-run` computes and logs everything (counts, samples, links that would be created) and writes
  nothing.
- The two tables are written through a separate writable connection, used only by the refresh steps and the
  progress writes. Everything else stays read-only.
- A run with `--create-links=false` makes no API call, so it does not check `ADMIN_API_TOKEN`.

One-time setup: run [`sql/eligibility_tables.sql`](sql/eligibility_tables.sql) on the backend DB (replace
`dev_az_` with your prefix). It is re-runnable. Without the tables (or the progress columns) the run stops and
names the file.

### Resume
The weekly run is long, so a run that dies midway (crash, Ctrl-C, server restart, lost DB connection) is simply
started again with the same command, and it carries on:

- **The week is computed once.** A re-run in the same week reuses the stored ASINs and pairs
  (`SKIP … week already computed, resuming`), so it works on the same pair set even if the report changed in
  between. `--recompute` recomputes the week: pairs that are no longer eligible are deleted, and pairs that still
  are keep their progress.
- **The link table is the truth.** Planning reads the links that exist and creates only the missing slots, so a
  restart never makes duplicates, even for a link whose response was lost.
- **Each pair's progress is stored** on its `{prefix}eligible_affiliate_asin` row when the pair finishes:
  `status` (`done`, `partial`, `failed`, `skipped`, `not_run`; `pending` until then), the link counts,
  `last_error`, `attempts` and `updated_at`. Pairs left by a stopped source or a cancelled run are written at the
  end of the run as `not_run`.
- **A restart skips `done` pairs** (`INFO resume week=… pairs=N done=D to_run=R`) and re-plans every other
  status. A pair counts as done only for at least the current `LINK_COUNT`: after a `LINK_COUNT=2` run, a 288 run
  fills the remaining slots.
- A kill that leaves no time to write (`kill -9`, power loss) loses only those status rows. The pairs are
  re-planned next run and the link table skips what already exists.
- A failed status write is a `WARN`. It never stops link creation.

The SQL file ends with two read-only progress queries (per status, per ASIN).


**Size warning:** links = pairs × `LINK_COUNT`. 100 pairs at the default 288 means 28,800 calls. Check the
`eligibility links pairs=… max_links=…` line of a dry run first.

## Setup
```bash
cp .env.example .env        # fill in values
# Mint the admin token once (valid 365 days):
curl -s -X POST "$API_BASE_URL/login" -H 'Content-Type: application/json' \
  -d '{"email":"<admin email>","password":"<password>","platform":"velocityx-launch"}'
# put "token" into .env as ADMIN_API_TOKEN

go test ./...
GOOS=linux GOARCH=amd64 go build -o vx-link-gen .   # for the server
```

## Run
```bash
./vx-link-gen --dry-run                   # see the pairs and the links, change nothing
./vx-link-gen --create-links=false        # refresh both eligibility tables only
LINK_COUNT=2 ./vx-link-gen                # small first link run
./vx-link-gen --env=/opt/vx-link-gen/.env
```

`--eligibility` is still accepted (old cron lines keep working) but does nothing: eligibility is the only mode.

Cron, every Monday 03:00 UTC (`flock` keeps two runs from overlapping):
```
0 3 * * 1 cd /opt/vx-link-gen && flock -n /tmp/vxlinks.lock ./vx-link-gen >> links.log 2>&1
```

The log never prints tokens or passwords. Only the admin token's expiry date is logged, and it WARNs under 15 days left.
