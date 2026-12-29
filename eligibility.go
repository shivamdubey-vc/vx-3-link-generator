package main

// Eligibility (the tool's only mode). The business rule, recomputed every Monday:
//
//   - An ASIN is ELIGIBLE when its units_sold, summed over every affiliate and every
//     source, is MORE THAN ELIG_MIN_ASIN_UNITS (50) in the ELIG_WINDOW_DAYS (90) days
//     before the week's Monday: date >= monday - N days AND date < monday, AND its
//     catalog status ({prefix}frontend_asin pointer) is active or out_of_stock.
//   - An affiliate is ELIGIBLE for an eligible ASIN when its units_sold on that ASIN,
//     in the SAME window, is AT LEAST ELIG_MIN_AFFILIATE_UNITS (50).
//
// Conversion status is ignored. A hidden ASIN is not filtered here; link creation
// skips it (asinBlockReason). Units are read from the active report half (the
// {prefix}frontend_attribution_report pointer), restricted to GEO_ID. The results
// are stored per week in {prefix}eligible_asin and {prefix}eligible_affiliate_asin
// (sql/eligibility_tables.sql), and the eligible pairs feed the normal link creation.
//
// Pairs are never dropped by the Monday refresh: a new week stores its computed pairs
// plus every pair of the previous stored week (from carryFromWeek on), see
// carryForward. Links still follow Rule 1: a pair gets its 288 slots once, ever.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"
)

const (
	eligibleASINTable      = "eligible_asin"
	eligibleAffiliateTable = "eligible_affiliate_asin"
	eligibilityTimeout     = "10min" // per statement on the report half

	// carryFromWeek is the first week whose pairs are carried into later weeks. The
	// weeks before it used the old all-time rule and are never carried.
	carryFromWeek = "2026-12-28"
)

type eligibilityOpts struct {
	RefreshASINs      bool
	RefreshAffiliates bool
	CreateLinks       bool
	DryRun            bool
	Recompute         bool      // recompute a week that is already stored (progress is kept)
	WeekStart         time.Time // the week's Monday, 00:00 UTC
}

type asinUnits struct {
	ASIN  string
	Units float64
}

type pairKey struct {
	Affiliate string
	ASIN      string
}

type pairUnits struct {
	pairKey
	Units float64

	// Progress stored by an earlier run (empty for a freshly computed pair).
	Status      string
	LinksWanted int
}

// weekStart returns the Monday (00:00 UTC) of t's week; a Monday returns itself.
func weekStart(t time.Time) time.Time {
	d := time.Date(t.UTC().Year(), t.UTC().Month(), t.UTC().Day(), 0, 0, 0, 0, time.UTC)
	return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
}

// parseAsOf turns --as-of into the week's Monday. Empty means the current week.
func parseAsOf(v string, now time.Time) (time.Time, error) {
	if strings.TrimSpace(v) == "" {
		return weekStart(now), nil
	}
	t, err := time.Parse("2006-01-02", strings.TrimSpace(v))
	if err != nil {
		return time.Time{}, fmt.Errorf("--as-of must be YYYY-MM-DD: %q", v)
	}
	return weekStart(t), nil
}

// eligibleASINSQL: more than $4 units in [$2, $3), all affiliates and sources,
// limited to ASINs whose catalog status is active or out_of_stock.
func eligibleASINSQL(reportTable, asinTable string) string {
	return fmt.Sprintf(`
		SELECT r.asin, SUM(r.units_sold)::float8
		FROM %s r
		WHERE UPPER(r.geo_id) = $1
		  AND r.date >= $2::date AND r.date < $3::date
		  AND COALESCE(r.asin, '') <> ''
		  AND EXISTS (SELECT 1 FROM %s a
		              WHERE a.asin = r.asin
		                AND LOWER(BTRIM(a.asin_status)) IN ('active', 'out_of_stock'))
		GROUP BY r.asin
		HAVING SUM(r.units_sold) > $4
		ORDER BY r.asin`, reportTable, asinTable)
}

// eligibleAffiliateSQL: at least $3 units in [$5, $6) per (asin, affiliate) for the
// given ASINs (the same window as the ASIN rule).
//
// The affiliate is grouped on BTRIM(affiliate_id), the same value the filters test
// and the table stores. Grouping on the raw column would return "AFF1" and "AFF1 "
// as two rows, both trimmed to AFF1, and the insert into eligible_affiliate_asin
// would then fail on its primary key and stop the weekly run. It also splits that
// affiliate's units across two rows, so neither might reach the threshold.
func eligibleAffiliateSQL(reportTable string) string {
	return fmt.Sprintf(`
		SELECT asin, BTRIM(affiliate_id) AS affiliate_id, SUM(units_sold)::float8
		FROM %s
		WHERE asin = ANY($1)
		  AND UPPER(geo_id) = $2
		  AND COALESCE(BTRIM(affiliate_id), '') <> ''
		  AND NOT (BTRIM(affiliate_id) = ANY($4))
		  AND date >= $5::date AND date < $6::date
		GROUP BY asin, BTRIM(affiliate_id)
		HAVING SUM(units_sold) >= $3
		ORDER BY asin, BTRIM(affiliate_id)`, reportTable)
}

// eligibilityResult is what runEligibility hands to link creation.
type eligibilityResult struct {
	Keys []pairKey // pairs still to work on (finished pairs removed)
	Week time.Time // the stored week the pairs belong to (progress is written against it)
	Done int       // pairs skipped because an earlier run finished them
}

// runEligibility finds (or reuses) the week's eligible ASINs and affiliates and
// returns the pairs to create links for (no keys when CreateLinks is off).
//
// A week is computed ONCE: a re-run of the same week (a restart after a crash)
// reuses the stored rows, so it resumes the same pair set. --recompute forces a
// fresh computation; it keeps the progress of pairs that are still eligible.
func runEligibility(ctx context.Context, cfg *Config, db *DB, o eligibilityOpts) (eligibilityResult, error) {
	var res eligibilityResult
	week := o.WeekStart.Format("2006-01-02")
	logf("INFO", "eligibility start week=%s geo=%s window_days=%d min_asin_units=>%d min_affiliate_units=>=%d exclude_affiliates=%v refresh_asins=%v refresh_affiliates=%v recompute=%v create_links=%v dry_run=%v",
		week, cfg.GeoID, cfg.WindowDays, cfg.MinASINUnits, cfg.MinAffiliateUnits, cfg.ExcludeAffiliates, o.RefreshASINs, o.RefreshAffiliates, o.Recompute, o.CreateLinks, o.DryRun)

	var problem string
	if err := withDBRetry(ctx, "eligibility tables check", func() (e error) {
		problem, e = db.eligibilityTablesProblem(ctx)
		return e
	}); err != nil {
		return res, err
	}
	ready := problem == ""
	// A dry run that computes everything can work without the tables.
	if needTables := !o.DryRun || !o.RefreshASINs || !o.RefreshAffiliates; needTables && !ready {
		return res, errors.New(problem)
	}

	var reportTable string
	if err := withDBRetry(ctx, "resolve report table", func() (e error) {
		reportTable, e = db.activeReportTable(ctx)
		return e
	}); err != nil {
		return res, err
	}

	var asinTable string
	if err := withDBRetry(ctx, "resolve asin table", func() (e error) {
		asinTable, e = db.resolveTable(ctx, "asin")
		return e
	}); err != nil {
		return res, err
	}

	from := o.WeekStart.AddDate(0, 0, -cfg.WindowDays)

	var w *DB
	if !o.DryRun && (o.RefreshASINs || o.RefreshAffiliates) {
		var err error
		if w, err = openWriteDB(cfg); err != nil {
			return res, err
		}
		defer w.Close()
	}

	// stored reports how many rows the table already holds for exactly this week.
	stored := func(table string) (int, error) {
		if !ready || o.Recompute {
			return 0, nil
		}
		var n int
		err := withDBRetry(ctx, "count stored week "+table, func() (e error) {
			n, e = db.weekRows(ctx, db.table(table), cfg.GeoID, o.WeekStart)
			return e
		})
		return n, err
	}

	// Step 1: eligible ASINs.
	var asins []asinUnits
	n, err := stored(eligibleASINTable)
	if err != nil {
		return res, err
	}
	switch {
	case o.RefreshASINs && n == 0:
		t0 := time.Now()
		if err = withDBRetry(ctx, "compute eligible asins", func() (e error) {
			asins, e = db.computeEligibleASINs(ctx, reportTable, asinTable, cfg.GeoID, from, o.WeekStart, cfg.MinASINUnits)
			return e
		}); err != nil {
			return res, err
		}
		logf("INFO", "eligibility asins table=%s asin_table=%s statuses=active,out_of_stock window=%s..%s out=%d sample=%s dur=%s",
			reportTable, asinTable, from.Format("2006-01-02"), o.WeekStart.AddDate(0, 0, -1).Format("2006-01-02"),
			len(asins), sampleASINs(asins), time.Since(t0).Round(time.Millisecond))
		if w != nil {
			if err := withDBRetry(ctx, "store eligible asins", func() error {
				return w.replaceEligibleASINs(ctx, o.WeekStart, cfg.GeoID, asins)
			}); err != nil {
				return res, err
			}
			logf("INFO", "eligibility asins stored table=%s week=%s rows=%d", db.table(eligibleASINTable), week, len(asins))
		}
	default:
		var at time.Time
		if err = withDBRetry(ctx, "load eligible asins", func() (e error) {
			asins, at, e = db.loadEligibleASINs(ctx, cfg.GeoID, o.WeekStart)
			return e
		}); err != nil {
			return res, err
		}
		why := "refresh disabled"
		if o.RefreshASINs {
			why = "week already computed, resuming (--recompute to redo)"
		}
		logf("SKIP", "eligibility asins %s; using stored week=%s rows=%d", why, at.Format("2006-01-02"), len(asins))
	}

	// Step 2: eligible affiliates per eligible ASIN.
	var pairs []pairUnits
	if n, err = stored(eligibleAffiliateTable); err != nil {
		return res, err
	}
	res.Week = o.WeekStart
	switch {
	case o.RefreshAffiliates && n == 0:
		t0 := time.Now()
		if err = withDBRetry(ctx, "compute eligible affiliates", func() (e error) {
			pairs, e = db.computeEligibleAffiliates(ctx, reportTable, cfg.GeoID, asinList(asins), from, o.WeekStart, cfg.MinAffiliateUnits, cfg.ExcludeAffiliates)
			return e
		}); err != nil {
			return res, err
		}
		logf("INFO", "eligibility affiliates table=%s window=%s..%s asins=%d out=%d affiliates=%d sample=%s dur=%s",
			reportTable, from.Format("2006-01-02"), o.WeekStart.AddDate(0, 0, -1).Format("2006-01-02"),
			len(asins), len(pairs), countAffiliates(pairs), samplePairs(pairs), time.Since(t0).Round(time.Millisecond))
		if ready {
			if pairs, err = carryForward(ctx, db, cfg, o.WeekStart, pairs); err != nil {
				return res, err
			}
		}
		if w != nil {
			if err := withDBRetry(ctx, "store eligible affiliates", func() error {
				return w.upsertEligibleAffiliates(ctx, o.WeekStart, cfg.GeoID, pairs)
			}); err != nil {
				return res, err
			}
			logf("INFO", "eligibility affiliates stored table=%s week=%s rows=%d", db.table(eligibleAffiliateTable), week, len(pairs))
			// Re-read so each pair carries its stored progress (kept by the upsert).
			// With no pairs there is nothing to read, and the read would fall back
			// to an older week.
			if len(pairs) > 0 {
				if pairs, _, err = loadPairs(ctx, db, cfg, o.WeekStart); err != nil {
					return res, err
				}
			}
		}
	default:
		var at time.Time
		if pairs, at, err = loadPairs(ctx, db, cfg, o.WeekStart); err != nil {
			return res, err
		}
		res.Week = at
		why := "refresh disabled"
		if o.RefreshAffiliates {
			why = "week already computed, resuming (--recompute to redo)"
		}
		logf("SKIP", "eligibility affiliates %s; using stored week=%s rows=%d", why, at.Format("2006-01-02"), len(pairs))
	}

	if !o.CreateLinks {
		logf("SKIP", "eligibility links: create-links disabled pairs=%d", len(pairs))
		return res, nil
	}
	todo, done := skipFinished(pairs, cfg.LinkCount)
	res.Done = done
	res.Keys = make([]pairKey, len(todo))
	for i, p := range todo {
		res.Keys[i] = p.pairKey
	}
	logf("INFO", "resume week=%s pairs=%d done=%d to_run=%d", res.Week.Format("2006-01-02"), len(pairs), done, len(todo))
	logf("INFO", "eligibility links pairs=%d links_per_pair=%d max_links=%d", len(res.Keys), cfg.LinkCount, len(res.Keys)*cfg.LinkCount)
	return res, nil
}

// loadPairs reads the stored pairs of the latest week on or before week, with
// their progress, minus the excluded affiliates.
func loadPairs(ctx context.Context, db *DB, cfg *Config, week time.Time) ([]pairUnits, time.Time, error) {
	var pairs []pairUnits
	var at time.Time
	err := withDBRetry(ctx, "load eligible affiliates", func() (e error) {
		pairs, at, e = db.loadEligibleAffiliates(ctx, cfg.GeoID, week)
		return e
	})
	if err != nil {
		return nil, time.Time{}, err
	}
	return dropExcluded(pairs, cfg.ExcludeAffiliates), at, nil
}

// carryForward adds the pairs of the latest stored week before week (and on or after
// carryFromWeek) to the freshly computed pairs, so a pair is never dropped by the
// Monday refresh. Each week holds the week before it, so the latest week carries every
// pair since carryFromWeek. Links are still made by Rule 1: a carried pair whose 288
// slots exist gets nothing.
func carryForward(ctx context.Context, db *DB, cfg *Config, week time.Time, computed []pairUnits) ([]pairUnits, error) {
	floor, err := time.Parse("2006-01-02", carryFromWeek)
	if err != nil {
		return nil, fmt.Errorf("carryFromWeek: %w", err)
	}
	var prev time.Time
	var ok bool
	if err := withDBRetry(ctx, "find previous week", func() (e error) {
		prev, ok, e = db.previousWeek(ctx, db.table(eligibleAffiliateTable), cfg.GeoID, week, floor)
		return e
	}); err != nil {
		return nil, err
	}
	if !ok {
		logf("SKIP", "eligibility carry-forward: no stored week in [%s, %s)", carryFromWeek, week.Format("2006-01-02"))
		return computed, nil
	}
	previous, _, err := loadPairs(ctx, db, cfg, prev)
	if err != nil {
		return nil, err
	}
	merged, carried := mergeCarried(computed, previous)
	logf("INFO", "eligibility carry-forward from_week=%s computed=%d carried=%d total=%d",
		prev.Format("2006-01-02"), len(computed), carried, len(merged))
	return merged, nil
}

// mergeCarried returns computed plus every previous pair that is not in computed,
// sorted by (asin, affiliate). A pair in both keeps its computed units; a carried
// pair keeps its old units. Progress fields are cleared: the link table decides.
func mergeCarried(computed, previous []pairUnits) ([]pairUnits, int) {
	seen := make(map[pairKey]bool, len(computed))
	out := make([]pairUnits, 0, len(computed)+len(previous))
	for _, p := range computed {
		seen[p.pairKey] = true
		out = append(out, p)
	}
	carried := 0
	for _, p := range previous {
		if seen[p.pairKey] {
			continue
		}
		seen[p.pairKey] = true
		out = append(out, pairUnits{pairKey: p.pairKey, Units: p.Units})
		carried++
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ASIN != out[j].ASIN {
			return out[i].ASIN < out[j].ASIN
		}
		return out[i].Affiliate < out[j].Affiliate
	})
	return out, carried
}

// previousWeek returns the latest stored week in [floor, before), ok=false if none.
func (d *DB) previousWeek(ctx context.Context, table, geo string, before, floor time.Time) (time.Time, bool, error) {
	var w sql.NullTime
	if err := d.db.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT MAX(week_start) FROM %s WHERE geo_id = $1 AND week_start < $2 AND week_start >= $3`, table),
		geo, before.Format("2006-01-02"), floor.Format("2006-01-02")).Scan(&w); err != nil {
		return time.Time{}, false, fmt.Errorf("read previous week of %s: %w", table, err)
	}
	return w.Time, w.Valid, nil
}

// skipFinished drops the pairs an earlier run finished. A pair counts as finished
// only if it was done against at least linkCount links: after a LINK_COUNT=2 run,
// a 288 run must still fill the remaining slots. Every other status is re-run; the
// link table decides which slots are still missing.
func skipFinished(pairs []pairUnits, linkCount int) (todo []pairUnits, done int) {
	for _, p := range pairs {
		if p.Status == statusDone && p.LinksWanted >= linkCount {
			done++
			continue
		}
		todo = append(todo, p)
	}
	return todo, done
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func asinList(a []asinUnits) []string {
	out := make([]string, len(a))
	for i, r := range a {
		out[i] = r.ASIN
	}
	return out
}

func countAffiliates(p []pairUnits) int {
	seen := map[string]bool{}
	for _, r := range p {
		seen[r.Affiliate] = true
	}
	return len(seen)
}

func sampleASINs(a []asinUnits) string {
	var parts []string
	for i := 0; i < len(a) && i < 5; i++ {
		parts = append(parts, fmt.Sprintf("%s:%g", a[i].ASIN, a[i].Units))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func samplePairs(p []pairUnits) string {
	var parts []string
	for i := 0; i < len(p) && i < 5; i++ {
		parts = append(parts, fmt.Sprintf("%s/%s:%g", p[i].Affiliate, p[i].ASIN, p[i].Units))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// activeReportTable resolves the report half the frontend reads. Unlike
// resolveTable it falls back to {prefix}attribution_reports_static_1 (the
// report's own fallback), never to a table name that does not exist.
func (d *DB) activeReportTable(ctx context.Context) (string, error) {
	return d.resolvePointer(ctx, "frontend_attribution_report", d.table("attribution_reports_static_1"))
}

// eligibilityTablesProblem returns "" when both tables exist with the progress
// columns, else what is missing. Only a failed read is an error.
func (d *DB) eligibilityTablesProblem(ctx context.Context) (string, error) {
	for _, t := range []string{eligibleASINTable, eligibleAffiliateTable} {
		var ok bool
		if err := d.db.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, d.table(t)).Scan(&ok); err != nil {
			return "", fmt.Errorf("check table %s: %w", d.table(t), err)
		}
		if !ok {
			return fmt.Sprintf("table %s does not exist: run sql/eligibility_tables.sql (with your prefix) first", d.table(t)), nil
		}
	}
	var ok bool
	if err := d.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM pg_attribute
		               WHERE attrelid = to_regclass($1) AND attname = 'status' AND NOT attisdropped)`,
		d.table(eligibleAffiliateTable)).Scan(&ok); err != nil {
		return "", fmt.Errorf("check progress columns: %w", err)
	}
	if !ok {
		return fmt.Sprintf("table %s has no progress columns: run the updated sql/eligibility_tables.sql first", d.table(eligibleAffiliateTable)), nil
	}
	return "", nil
}

// weekRows counts the rows stored for exactly this week and geo.
func (d *DB) weekRows(ctx context.Context, table, geo string, week time.Time) (int, error) {
	var n int
	if err := d.db.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT count(*) FROM %s WHERE week_start = $1 AND geo_id = $2`, table),
		week.Format("2006-01-02"), geo).Scan(&n); err != nil {
		return 0, fmt.Errorf("count %s: %w", table, err)
	}
	return n, nil
}

// readNoJIT runs a read-only query with JIT off and a statement bound: the
// report half has hundreds of daily partitions, where JIT costs more than the scan.
func (d *DB) readNoJIT(ctx context.Context, query string, args []any, scan func(*sql.Rows) error) error {
	tx, err := d.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SET LOCAL jit = off"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = '"+eligibilityTimeout+"'"); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (d *DB) computeEligibleASINs(ctx context.Context, reportTable, asinTable, geo string, from, to time.Time, minUnits int) ([]asinUnits, error) {
	var out []asinUnits
	err := d.readNoJIT(ctx, eligibleASINSQL(reportTable, asinTable),
		[]any{geo, from.Format("2006-01-02"), to.Format("2006-01-02"), minUnits},
		func(r *sql.Rows) error {
			var a asinUnits
			if err := r.Scan(&a.ASIN, &a.Units); err != nil {
				return err
			}
			out = append(out, a)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("compute eligible asins: %w", err)
	}
	return out, nil
}

func (d *DB) computeEligibleAffiliates(ctx context.Context, reportTable, geo string, asins []string, from, to time.Time, minUnits int, exclude []string) ([]pairUnits, error) {
	if len(asins) == 0 {
		return nil, nil
	}
	var out []pairUnits
	err := d.readNoJIT(ctx, eligibleAffiliateSQL(reportTable),
		[]any{pq.Array(asins), geo, minUnits, pq.Array(nonNil(exclude)), from.Format("2006-01-02"), to.Format("2006-01-02")},
		func(r *sql.Rows) error {
			var p pairUnits
			if err := r.Scan(&p.ASIN, &p.Affiliate, &p.Units); err != nil {
				return err
			}
			p.Affiliate = strings.TrimSpace(p.Affiliate)
			out = append(out, p)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("compute eligible affiliates: %w", err)
	}
	return out, nil
}

// replaceEligibleASINs swaps the week's rows in one transaction (re-runs are idempotent).
func (d *DB) replaceEligibleASINs(ctx context.Context, week time.Time, geo string, rows []asinUnits) error {
	asins := make([]string, len(rows))
	units := make([]float64, len(rows))
	for i, r := range rows {
		asins[i], units[i] = r.ASIN, r.Units
	}
	t := d.table(eligibleASINTable)
	return d.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE week_start = $1 AND geo_id = $2`, t),
			week.Format("2006-01-02"), geo); err != nil {
			return fmt.Errorf("clear %s: %w", t, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			INSERT INTO %s (week_start, geo_id, asin, units_90d, computed_at)
			SELECT $1::date, $2, x.asin, x.units, NOW()
			FROM unnest($3::text[], $4::float8[]) AS x(asin, units)`, t),
			week.Format("2006-01-02"), geo, pq.Array(asins), pq.Array(units)); err != nil {
			return fmt.Errorf("insert %s: %w", t, err)
		}
		return nil
	})
}

// upsertEligibleAffiliates stores the week's pairs in one transaction. The
// units_all_time column keeps its old name but holds the window's units. Pairs that
// are no longer eligible are deleted; pairs that still are keep their progress
// columns, so a --recompute does not restart finished work.
func (d *DB) upsertEligibleAffiliates(ctx context.Context, week time.Time, geo string, rows []pairUnits) error {
	asins := make([]string, len(rows))
	affs := make([]string, len(rows))
	units := make([]float64, len(rows))
	for i, r := range rows {
		asins[i], affs[i], units[i] = r.ASIN, r.Affiliate, r.Units
	}
	t := d.table(eligibleAffiliateTable)
	return d.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, upsertAffiliatesDeleteSQL(t),
			week.Format("2006-01-02"), geo, pq.Array(asins), pq.Array(affs)); err != nil {
			return fmt.Errorf("clear %s: %w", t, err)
		}
		if _, err := tx.ExecContext(ctx, upsertAffiliatesInsertSQL(t),
			week.Format("2006-01-02"), geo, pq.Array(asins), pq.Array(affs), pq.Array(units)); err != nil {
			return fmt.Errorf("insert %s: %w", t, err)
		}
		return nil
	})
}

func upsertAffiliatesDeleteSQL(t string) string {
	return fmt.Sprintf(`
		DELETE FROM %s e
		WHERE e.week_start = $1 AND e.geo_id = $2
		  AND NOT EXISTS (SELECT 1 FROM unnest($3::text[], $4::text[]) AS x(asin, aff)
		                  WHERE x.asin = e.asin AND x.aff = e.affiliate_id)`, t)
}

func upsertAffiliatesInsertSQL(t string) string {
	return fmt.Sprintf(`
		INSERT INTO %s (week_start, geo_id, asin, affiliate_id, units_all_time, computed_at)
		SELECT $1::date, $2, x.asin, x.aff, x.units, NOW()
		FROM unnest($3::text[], $4::text[], $5::float8[]) AS x(asin, aff, units)
		ON CONFLICT (week_start, geo_id, asin, affiliate_id)
		DO UPDATE SET units_all_time = EXCLUDED.units_all_time, computed_at = EXCLUDED.computed_at`, t)
}

func (d *DB) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// loadEligibleASINs returns the latest stored week on or before week.
func (d *DB) loadEligibleASINs(ctx context.Context, geo string, week time.Time) ([]asinUnits, time.Time, error) {
	t := d.table(eligibleASINTable)
	stored, err := d.latestWeek(ctx, t, geo, week)
	if err != nil {
		return nil, time.Time{}, err
	}
	rows, err := d.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT asin, units_90d::float8 FROM %s WHERE geo_id = $1 AND week_start = $2 ORDER BY asin`, t),
		geo, stored.Format("2006-01-02"))
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("read %s: %w", t, err)
	}
	defer rows.Close()
	var out []asinUnits
	for rows.Next() {
		var a asinUnits
		if err := rows.Scan(&a.ASIN, &a.Units); err != nil {
			return nil, time.Time{}, err
		}
		out = append(out, a)
	}
	return out, stored, rows.Err()
}

func (d *DB) loadEligibleAffiliates(ctx context.Context, geo string, week time.Time) ([]pairUnits, time.Time, error) {
	t := d.table(eligibleAffiliateTable)
	stored, err := d.latestWeek(ctx, t, geo, week)
	if err != nil {
		return nil, time.Time{}, err
	}
	rows, err := d.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT asin, affiliate_id, units_all_time::float8, status, COALESCE(links_wanted, 0) FROM %s
		WHERE geo_id = $1 AND week_start = $2 ORDER BY asin, affiliate_id`, t),
		geo, stored.Format("2006-01-02"))
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("read %s: %w", t, err)
	}
	defer rows.Close()
	var out []pairUnits
	for rows.Next() {
		var p pairUnits
		if err := rows.Scan(&p.ASIN, &p.Affiliate, &p.Units, &p.Status, &p.LinksWanted); err != nil {
			return nil, time.Time{}, err
		}
		out = append(out, p)
	}
	return out, stored, rows.Err()
}

func (d *DB) latestWeek(ctx context.Context, table, geo string, week time.Time) (time.Time, error) {
	var stored sql.NullTime
	if err := d.db.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT MAX(week_start) FROM %s WHERE geo_id = $1 AND week_start <= $2`, table),
		geo, week.Format("2006-01-02")).Scan(&stored); err != nil {
		return time.Time{}, fmt.Errorf("read latest week of %s: %w", table, err)
	}
	if !stored.Valid {
		return time.Time{}, fmt.Errorf("%s has no stored week for geo %s on or before %s: run with the refresh enabled first",
			table, geo, week.Format("2006-01-02"))
	}
	return stored.Time, nil
}

// uniqueSides returns the distinct affiliates and ASINs of the pairs, in first-seen order.
func uniqueSides(keys []pairKey) (affiliates, asins []string) {
	seenA, seenS := map[string]bool{}, map[string]bool{}
	for _, k := range keys {
		if !seenA[k.Affiliate] {
			seenA[k.Affiliate] = true
			affiliates = append(affiliates, k.Affiliate)
		}
		if !seenS[k.ASIN] {
			seenS[k.ASIN] = true
			asins = append(asins, k.ASIN)
		}
	}
	return affiliates, asins
}

// dropExcluded removes excluded affiliates from stored pairs (rows written before
// the exclusion list changed).
func dropExcluded(p []pairUnits, exclude []string) []pairUnits {
	ex := map[string]bool{}
	for _, e := range exclude {
		ex[e] = true
	}
	out := p[:0]
	for _, r := range p {
		if !ex[r.Affiliate] {
			out = append(out, r)
		}
	}
	return out
}
