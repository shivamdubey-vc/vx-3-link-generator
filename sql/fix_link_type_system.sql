-- One-time repair: links vx-link-gen created while the backend still stored every
-- link as link_type='manual' (before vx-3-backend commit 01bc8e63, "system" link type).
-- Run on the vx-3-backend database of the region (the DB in DB_HOST/DB_NAME).
-- Replace dev_az_ with your DB_TABLE_PREFIX if it differs. Re-runnable: a second run
-- matches 0 rows.
--
-- Order:
--   1. deploy the backend with 01bc8e63 and run its sql/add-link-type-check.sql
--      (so 'system' is allowed and new links are already stored as system);
--   2. STEP 0 (read-only), check the numbers;
--   3. STEP 1 (the UPDATE);
--   4. STEP 2 (read-only), confirm.
--
-- Which rows: only names the generator writes, tied to the row's OWN affiliate and
-- ASIN, i.e. after stripping the backend's "<X>_API_" prefix the name is
--   <affiliate_id>_<asin>_L<n>_<YYYYMMDD>
-- (the same rule as storedSlots in main.go). A name a user typed by hand cannot match
-- unless it repeats its own affiliate id and ASIN in exactly this shape.

-- ---------------------------------------------------------------------------
-- STEP 0 (read-only)
-- ---------------------------------------------------------------------------

-- (a) The CHECK constraint on link_type, if any. It must list 'system' before STEP 1,
--     otherwise the UPDATE fails (and changes nothing).
SELECT conname, pg_get_constraintdef(oid) AS definition
FROM pg_constraint
WHERE conrelid = to_regclass('dev_az_link') AND contype = 'c'
  AND pg_get_constraintdef(oid) ILIKE '%link_type%';

-- (b) Candidate rows per affiliate and link date.
SELECT affiliate_id,
       substring(regexp_replace(link_name, '^.*_API_', '') FROM '_([0-9]{8})$') AS link_date,
       count(*) AS links
FROM dev_az_link
WHERE COALESCE(NULLIF(link_type, ''), 'manual') = 'manual'
  AND affiliate_id ~ '^[A-Za-z0-9]+$' AND asin ~ '^[A-Za-z0-9]+$'
  AND regexp_replace(link_name, '^.*_API_', '') ~* ('^' || affiliate_id || '_' || asin || '_L[0-9]+_[0-9]{8}$')
GROUP BY 1, 2
ORDER BY 2, 1;

-- (c) A sample.
SELECT link_id, affiliate_id, asin, link_name, link_type, created_at
FROM dev_az_link
WHERE COALESCE(NULLIF(link_type, ''), 'manual') = 'manual'
  AND affiliate_id ~ '^[A-Za-z0-9]+$' AND asin ~ '^[A-Za-z0-9]+$'
  AND regexp_replace(link_name, '^.*_API_', '') ~* ('^' || affiliate_id || '_' || asin || '_L[0-9]+_[0-9]{8}$')
ORDER BY created_at DESC NULLS LAST
LIMIT 20;

-- ---------------------------------------------------------------------------
-- STEP 1 (writes)
-- ---------------------------------------------------------------------------

BEGIN;

UPDATE dev_az_link
SET link_type = 'system'
WHERE COALESCE(NULLIF(link_type, ''), 'manual') = 'manual'
  AND affiliate_id ~ '^[A-Za-z0-9]+$' AND asin ~ '^[A-Za-z0-9]+$'
  AND regexp_replace(link_name, '^.*_API_', '') ~* ('^' || affiliate_id || '_' || asin || '_L[0-9]+_[0-9]{8}$');

COMMIT;

-- ---------------------------------------------------------------------------
-- STEP 2 (read-only)
-- ---------------------------------------------------------------------------

-- Must be 0.
SELECT count(*) AS still_manual
FROM dev_az_link
WHERE COALESCE(NULLIF(link_type, ''), 'manual') = 'manual'
  AND affiliate_id ~ '^[A-Za-z0-9]+$' AND asin ~ '^[A-Za-z0-9]+$'
  AND regexp_replace(link_name, '^.*_API_', '') ~* ('^' || affiliate_id || '_' || asin || '_L[0-9]+_[0-9]{8}$');

SELECT COALESCE(NULLIF(link_type, ''), 'manual') AS link_type, count(*)
FROM dev_az_link
GROUP BY 1
ORDER BY 2 DESC;
