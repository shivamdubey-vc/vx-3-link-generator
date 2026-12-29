# vx-3-link-generator

Creates `LINK_COUNT` links (default 288) for **every eligible (affiliate, ASIN) pair** (the weekly rule under
"Eligibility") through vx-3-backend's own API. It runs as a service, and cron starts the weekly run with a URL (see "Service").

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
   The token is minted just before the affiliate's first link and dropped once its last source is done with it,
   so only the affiliates in progress hold a token.
3. **Create.** `POST /generate-link?geo_id=<GEO>` runs as that affiliate with `link_type: "system"`.
   The backend makes the vendor call, computes the payout chain and writes `link` + `campaign_payout_summary`.
4. **Pacing.** Each source runs in its own goroutine. It is paced `RATE_MULTIPLIER` (default 5) times slower
   than the backend's own limiter (backend 1000 ms → here 5000 ms between two calls). In the IST night window
   `NIGHT_START`..`NIGHT_END` (default 23:00–07:00) it is `NIGHT_RATE_MULTIPLIER` (default 2) times slower instead.
   The pause is chosen on every call, so a long run switches pace on its own (one `interval_switch` log line per switch):

   | source | backend | day (×5) | IST night (×2) |
   |---|---|---|---|
   | levanta | 12/s | 417 ms | 167 ms |
   | archer, partnerboost | 5/s | 1 s | 400 ms |
   | wayward, maverickx | 3/s | 1.67 s | 667 ms |
   | artemis | 0.3/s | 16.7 s | 6.67 s |
   | impact | 0.25/s | 20 s | 8 s |
   | direct | not limited | `DIRECT_INTERVAL_MS` (1 s) | same |

   Override any source with `<SOURCE>_INTERVAL_MS` (day and night). Retries wait on the same pacer.

   **Run order.** Every source works through the same affiliate order, fewest remaining links first (ties by
   affiliate ID), and finishes one pair (all its links) before the next. So affiliates complete one by one, while
   each source keeps its own pace and never waits for another: a fast source (Levanta) runs ahead, a slow one
   (ArtemisAds) follows, and an affiliate is complete when its slowest source has reached and finished it. The log
   shows `affiliate=X start sources=N` when the first source reaches it and
   `affiliate=X done pairs= created= dup= failed= not_run= dur=` when the last one is done. The order is the same
   on a resume.

Outcomes per call:

| Response | What the tool does |
|---|---|
| 200 | created |
| 409 | duplicate (counted, not an error) |
| 401 | re-mints the proxy token once |
| 429/5xx/network | backoff 2/8/18s, retried up to `MAX_RETRIES` times (default 3 retries = 4 attempts) |
| 429/5xx whose error says `authentication failed` / `too many authentication attempts` (the backend could not log in to the vendor, e.g. Archer) | **no retry**: that source stops at once, its remaining links are `not_run` and resume on the next run; other sources continue. A retry would be one more vendor login and can extend a lockout. |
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
  (`date >= monday - 90 days AND date < monday`), and its catalog status (`{prefix}frontend_asin` pointer) is
  `active` or `out_of_stock`. A hidden ASIN is still skipped at link time.
- **Eligible affiliate for that ASIN:** their own `units_sold` on the ASIN, **in the same window**, is **at least**
  `ELIG_MIN_AFFILIATE_UNITS` (default 50). The stored column is still named `units_all_time`; it holds the window's units.

**Pairs are never dropped by the Monday refresh.** A new week stores its computed pairs **plus** every pair of
the previous stored week, from week `2026-12-28` on (`carryFromWeek` in `eligibility.go`; the weeks before it used
the old all-time rule and are not carried). A carried pair keeps its old units, starts as `pending`, and gets
links only by the usual rule: a pair with all `LINK_COUNT` slots gets nothing, a partial one is topped up. The log
line is `INFO eligibility carry-forward from_week=… computed=N carried=M total=T`. Excluded affiliates are never
carried. `{prefix}eligible_asin` still lists only the ASINs that pass the rule that week.

The house affiliate `AFF109246` is never made eligible in prod. `ELIG_EXCLUDE_AFFILIATES` (comma list) adds more
affiliates to exclude; `AFF109246` stays excluded whatever it says. Its units still count toward an ASIN's 90-day total, because that total covers all affiliates.

The report's `affiliate_id` is trimmed before grouping, so `AFF1` and `AFF1 ` count as one affiliate.

Conversion status is ignored. Units come from the active report half (`{prefix}frontend_attribution_report` pointer) for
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

`link_type`: links are sent as `"system"`, which the backend stores only from vx-3-backend commit `01bc8e63` on
(plus its `sql/add-link-type-check.sql`). An older backend stores `manual`, and the run logs
`WARN backend stored link_type="manual"`. Links made then are repaired by
[`sql/fix_link_type_system.sql`](sql/fix_link_type_system.sql) (read-only STEP 0 first; re-runnable).

### Resume
The weekly run is long, so a run that dies midway (crash, Ctrl-C, server restart, lost DB connection) is simply
started again with the same command, and it carries on:

- **The week is computed once.** A re-run in the same week reuses the stored ASINs and pairs
  (`SKIP … week already computed, resuming`), so it works on the same pair set even if the report changed in
  between. `--recompute` recomputes the week: pairs that are neither eligible nor carried from the previous week
  are deleted, and the rest keep their progress.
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
./vx-link-gen --dry-run                   # one dry run: see the pairs and the links, change nothing
./vx-link-gen --create-links=false        # one run that refreshes both eligibility tables only
LINK_COUNT=2 ./vx-link-gen --once         # one small link run
./vx-link-gen                             # the service (see "Service")
```

`--eligibility` is still accepted (old cron lines keep working) but does nothing: eligibility is the only mode.

The weekly run is started by cron through the service (next section), not by running the binary from cron.

## Service (the default)
Like vx-3-report, `./vx-link-gen` with no run flag is a service: a Gin HTTP server on `LINKGEN_ADDR` (default
`127.0.0.1:8095`, localhost only). It does one run at a time, in the background, with the same code as a one-off
run. A one-off run is `--once`, or any run flag (`--dry-run`, `--create-links`, `--refresh-*`, `--recompute`,
`--as-of`), which implies it: `./vx-link-gen --dry-run` still just does one dry run and exits.

| endpoint | key | what it does |
|---|---|---|
| `GET /api/v1/health` | no | `200 {"status":"healthy"}` |
| `POST /api/v1/links/run` | yes | starts a run: `202 {"status":"started","run_id":"linkgen-<unix>"}`; `409 {"status":"running"}` while one runs |
| `GET /api/v1/links/status` | yes | the running or last run: `run_id`, `state` (`running`/`done`/`failed`/`stopped`), `opts`, times, `result` (`exit_code`, `error`, `totals`) |
| `POST /api/v1/links/stop` | yes | cancels the running run (`202`), `409` when idle; progress is written, so the next run resumes |

- **Key:** send `X-Link-Cron-Key: <LINKGEN_CRON_KEY>`. A missing or wrong key gets `401`. The service refuses
  to start without `LINKGEN_CRON_KEY`. The key is never logged.
- **Options:** `POST /api/v1/links/run` takes the CLI switches as query params or a JSON body (the query wins), with the CLI
  defaults: `dry_run`, `refresh_asins`, `refresh_affiliates`, `create_links`, `recompute` (true/false) and
  `as_of` (`YYYY-MM-DD`). An unknown field or a bad value gets `400`.
- `exit_code` means the same as the CLI's. `state` is `done` for 0 and 1 (check `totals.failed`/`not_run`),
  `failed` for 2 (config, DB, admin token, proxy-login route), and `stopped` after `/stop` or a service stop.
- Config is read at the start of each run, so a config error fails that run without stopping the service.
  `.env` itself is loaded once at start: restart the service after editing it.
- A service stop (SIGTERM) cancels the running run, waits for it to write its progress, then exits. Nothing
  restarts it automatically; the next run request resumes it.

Cron goes through [`deploy/vx-3-link-generator-run`](deploy/vx-3-link-generator-run), installed as
`/usr/local/bin/vx-3-link-generator-run` (like `vx-3-report-sync` for vx-report). It reads `LINKGEN_CRON_KEY` and
`LINKGEN_ADDR` from the service's `.env`, so there is no second copy of the key, and the key never appears in
`ps`, the crontab or the log.

```bash
vx-3-link-generator-run            # start the weekly run
vx-3-link-generator-run dry        # dry run: plan only, creates nothing
vx-3-link-generator-run status     # the current or last run
vx-3-link-generator-run stop       # stop the running run (the next run resumes it)
```
Each call prints one line: `<UTC time> <action> http=<code> <response>`. Exit `0` on 2xx and on 409 (a run is
already in flight, or nothing to stop), `1` on any other HTTP status, `2` when the service or `.env` is unreachable.

Cron (`ubuntu` crontab, `crontab -e`), every Monday 03:00. The host clock decides the zone: check with
`timedatectl`, and if it is not UTC, shift the hour.
```
0 3 * * 1 /usr/local/bin/vx-3-link-generator-run >> /home/ubuntu/vx-dev/vx-3-link-generator/cron.log 2>&1
```

### Dev host deploy (`134.195.138.82`)
Layout as for the other apps there: `/home/ubuntu/vx-dev/vx-3-link-generator`, user `ubuntu`, config only in its
`.env` (mode `600`), unit [`deploy/vx-3-link-generator.service`](deploy/vx-3-link-generator.service). The binary
is gitignored and built on the host, so an update is pull, build, `mv`, restart.

```bash
cd /home/ubuntu/vx-dev/vx-3-link-generator
git pull
/usr/local/go/bin/go build -o vx-link-gen.new .
cp -p vx-link-gen vx-link-gen.bak.$(date -u +%Y%m%d-%H%M)    # rollback copy
mv -f vx-link-gen.new vx-link-gen                             # mv, never cp (text file busy)
sudo systemctl restart vx-3-link-generator
journalctl -u vx-3-link-generator -n 20
```
Rollback: `mv -f vx-link-gen.bak.<stamp> vx-link-gen && sudo systemctl restart vx-3-link-generator`.

The log never prints tokens or passwords. Only the admin token's expiry date is logged, and it WARNs under 15 days left.
