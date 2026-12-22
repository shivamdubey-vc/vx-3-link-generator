package main

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Pair statuses stored in {prefix}eligible_affiliate_asin.status.
const (
	statusPending = "pending" // not worked yet (the column default)
	statusDone    = "done"    // every slot exists
	statusPartial = "partial" // some links created, some failed or not run
	statusFailed  = "failed"  // links failed and none were created
	statusSkipped = "skipped" // blocked at plan time (affiliate, ASIN or campaign check)
	statusNotRun  = "not_run" // the run stopped before these links ran
)

// progressWriteTimeout bounds one status write. Writes use their own context so
// the final writes after a Ctrl-C still land.
const progressWriteTimeout = 30 * time.Second

// maxErrorLen caps last_error; backend bodies can be long.
const maxErrorLen = 1000

// pairStatus derives the stored status from the pair's counters.
func pairStatus(p *pair) string {
	switch {
	case p.Skip != "":
		return statusSkipped
	case p.Failed == 0 && p.NotRun == 0 && p.Existing+p.Created+p.Dup >= p.Wanted:
		return statusDone
	case p.Created > 0:
		return statusPartial
	case p.Failed == 0:
		return statusNotRun
	default:
		return statusFailed
	}
}

// progress writes each pair's outcome to the eligibility table. It is a cache
// over the link table (the truth for which slots exist): a failed write is a
// WARN and never stops link creation; the pair is simply re-planned next run.
type progress struct {
	db   *DB
	week time.Time
	geo  string

	mu     sync.Mutex
	missed int // writes that matched no row
}

func newProgress(db *DB, week time.Time, geo string) *progress {
	return &progress{db: db, week: week, geo: geo}
}

// finish records p once. Safe for concurrent calls on different pairs.
func (pr *progress) finish(p *pair) {
	if pr == nil || p.recorded {
		return
	}
	p.recorded = true
	status := pairStatus(p)
	errText := p.Reason
	if p.Skip != "" {
		errText = p.Skip
	}
	if len(errText) > maxErrorLen {
		errText = errText[:maxErrorLen]
	}
	ctx, cancel := context.WithTimeout(context.Background(), progressWriteTimeout)
	defer cancel()
	var n int64
	err := withDBRetry(ctx, "record pair progress", func() (e error) {
		n, e = pr.db.recordPairProgress(ctx, pr.week, pr.geo, p, status, errText)
		return e
	})
	switch {
	case err != nil:
		logf("WARN", "progress write failed affiliate=%s asin=%s status=%s: %v", p.Affiliate, p.ASIN, status, err)
	case n == 0:
		pr.mu.Lock()
		pr.missed++
		pr.mu.Unlock()
	}
}

// finishAll records every pair not recorded yet: plan-time skips, pairs with
// nothing to create, and pairs a stopped source or a cancelled run left behind.
func (pr *progress) finishAll(pairs []*pair) {
	if pr == nil {
		return
	}
	for _, p := range pairs {
		pr.finish(p)
	}
	if pr.missed > 0 {
		logf("WARN", "progress: %d pair(s) matched no row in %s week=%s", pr.missed, pr.db.table(eligibleAffiliateTable), pr.week.Format("2006-01-02"))
	}
}

func recordPairProgressSQL(t string) string {
	return fmt.Sprintf(`
		UPDATE %s SET
			status = $5, links_wanted = $6, links_existing = $7, links_created = $8,
			links_failed = $9, links_not_run = $10, last_error = NULLIF($11, ''),
			attempts = attempts + 1, updated_at = NOW()
		WHERE week_start = $1 AND geo_id = $2 AND asin = $3 AND affiliate_id = $4`, t)
}

func (d *DB) recordPairProgress(ctx context.Context, week time.Time, geo string, p *pair, status, errText string) (int64, error) {
	r, err := d.db.ExecContext(ctx, recordPairProgressSQL(d.table(eligibleAffiliateTable)),
		week.Format("2006-01-02"), geo, p.ASIN, p.Affiliate,
		status, p.Wanted, p.Existing+p.Dup, p.Created, p.Failed, p.NotRun, errText)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}
