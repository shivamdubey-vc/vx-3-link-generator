-- Weekly eligibility tables for `vx-link-gen` (eligibility.go, progress.go).
-- Run once on the vx-3-backend database of the region (the DB in DB_HOST/DB_NAME).
-- Re-runnable. Replace dev_az_ with your DB_TABLE_PREFIX if it differs.
--
-- One row per (week_start, geo_id, asin[, affiliate_id]); week_start is the Monday the
-- rule was computed for. A week is computed once: a re-run of the same week reuses its
-- rows and resumes (only --recompute recomputes it, keeping each pair's progress).
-- A new week's pairs also include every pair of the previous stored week (from week
-- 2026-12-28 on), so the Monday refresh never drops a pair. No column marks them.

CREATE TABLE IF NOT EXISTS dev_az_eligible_asin (
    week_start   date        NOT NULL,
    geo_id       text        NOT NULL,
    asin         text        NOT NULL,
    units_90d    numeric     NOT NULL,   -- units_sold in [week_start - 90 days, week_start)
    computed_at  timestamptz NOT NULL DEFAULT NOW(),
    PRIMARY KEY (week_start, geo_id, asin)
);

CREATE TABLE IF NOT EXISTS dev_az_eligible_affiliate_asin (
    week_start      date        NOT NULL,
    geo_id          text        NOT NULL,
    asin            text        NOT NULL,
    affiliate_id    text        NOT NULL,  -- user.visible_id (AFF...)
    units_all_time  numeric     NOT NULL,  -- the affiliate's units_sold on the ASIN in the 90-day window (old name kept)
    computed_at     timestamptz NOT NULL DEFAULT NOW(),

    -- Progress, written by the tool when the pair finishes. The link table is the truth
    -- for which slots exist; these record which pairs are finished so a restart skips them.
    status          text        NOT NULL DEFAULT 'pending', -- pending|done|partial|failed|skipped|not_run
    links_wanted    int,                   -- LINK_COUNT of the run that set status
    links_existing  int,                   -- slots that already existed (incl. 409s)
    links_created   int,
    links_failed    int,
    links_not_run   int,
    last_error      text,
    attempts        int         NOT NULL DEFAULT 0,  -- runs that worked this pair
    updated_at      timestamptz,

    PRIMARY KEY (week_start, geo_id, asin, affiliate_id)
);

CREATE INDEX IF NOT EXISTS dev_az_eligible_affiliate_asin_aff_idx
    ON dev_az_eligible_affiliate_asin (geo_id, affiliate_id, week_start);

CREATE INDEX IF NOT EXISTS dev_az_eligible_affiliate_asin_status_idx
    ON dev_az_eligible_affiliate_asin (week_start, geo_id, status);

-- Check
SELECT to_regclass('dev_az_eligible_asin') AS eligible_asin,
       to_regclass('dev_az_eligible_affiliate_asin') AS eligible_affiliate_asin;

-- Progress of the latest week (read-only).
-- SELECT week_start, status, count(*) AS pairs, sum(links_created) AS created,
--        sum(links_failed) AS failed, sum(links_not_run) AS not_run
-- FROM dev_az_eligible_affiliate_asin
-- WHERE week_start = (SELECT MAX(week_start) FROM dev_az_eligible_affiliate_asin)
-- GROUP BY 1, 2 ORDER BY 2;

-- Per ASIN (read-only): how many of its affiliates are done.
-- SELECT asin, count(*) AS affiliates, count(*) FILTER (WHERE status = 'done') AS done,
--        count(*) FILTER (WHERE status IN ('failed','partial','not_run')) AS to_retry
-- FROM dev_az_eligible_affiliate_asin
-- WHERE week_start = (SELECT MAX(week_start) FROM dev_az_eligible_affiliate_asin)
-- GROUP BY asin ORDER BY to_retry DESC, asin;
