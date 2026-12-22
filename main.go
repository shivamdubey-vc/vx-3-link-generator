// vx-link-gen creates LINK_COUNT links (default 288) for every eligible
// (affiliate, ASIN) pair through vx-3-backend's own API. The pairs come from the
// weekly eligibility rule (eligibility.go), stored in {prefix}eligible_asin and
// {prefix}eligible_affiliate_asin.
//
// One long-lived admin token (ADMIN_API_TOKEN, minted once with
// POST /login {"platform":"velocityx-launch"}) mints a short-lived token for each
// affiliate via POST /proxy-login ("login as affiliate"), and each link is created
// with POST /generate-link as that affiliate, labelled link_type="system". The
// backend does the vendor call, the payout chain and every write; this tool only
// READS the database to plan the work (plus the two eligibility tables), so
// re-runs fill only the gap.
//
// Each source (levanta, archer, …) is paced RATE_MULTIPLIER (default 5) times
// slower than vx-3-backend's own limiter; sources run in parallel.
//
// Usage:
//
//	vx-link-gen [--refresh-asins=true] [--refresh-affiliates=true]
//	            [--create-links=true] [--as-of=YYYY-MM-DD] [--dry-run] [--env=/path/to/.env]
//
// Cron (every Monday 03:00):
//
//	0 3 * * 1 cd /opt/vx-link-gen && flock -n /tmp/vxlinks.lock ./vx-link-gen >> links.log 2>&1
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const tokenWarnDays = 15

// Sources whose brand->advertiser->source chain may re-route a campaign's label
// (chainVerifiedLinkSources in vx-3-backend generate_link_source.go).
var chainVerifiedSources = map[string]bool{
	"levanta": true, "wayward": true, "archer": true,
	"partnerboost": true, "artemis": true, "maverickx": true,
}

type pair struct {
	Affiliate string
	ASIN      string
	Campaign  campaignPick
	Interval  time.Duration

	Wanted, Existing, Created, Dup, Failed, NotRun int
	Skip                                           string // why the pair was not attempted
	Reason                                         string // last error of a failed or not-run call
	todo                                           []string
	dead                                           bool
	recorded                                       bool // progress already written this run
}

func logf(level, format string, args ...any) {
	log.Printf("%-5s "+format, append([]any{level}, args...)...)
}

func main() {
	os.Exit(run())
}

func run() int {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	dryRun := flag.Bool("dry-run", false, "plan only: read the DB, mint no tokens, create no links")
	envPath := flag.String("env", "", "path to a .env file (default: .env next to the binary, then ./.env)")
	// Kept so an old cron line passing --eligibility still runs; eligibility is the only mode.
	flag.Bool("eligibility", true, "no-op: eligibility is the only mode")
	refreshASINs := flag.Bool("refresh-asins", true, "eligibility: compute and store this week's eligible ASINs if the week is not stored yet")
	refreshAffiliates := flag.Bool("refresh-affiliates", true, "eligibility: compute and store this week's eligible affiliates if the week is not stored yet")
	createLinks := flag.Bool("create-links", true, "eligibility: create links for the eligible pairs")
	recompute := flag.Bool("recompute", false, "eligibility: recompute a week that is already stored (a re-run of the same week otherwise resumes it)")
	asOf := flag.String("as-of", "", "eligibility: a date in the week to compute (default: the current week's Monday, UTC)")
	flag.Parse()

	if err := loadEnvFiles(*envPath); err != nil {
		logf("ERROR", "load env file: %v", err)
		return 2
	}
	cfg, err := loadConfig()
	if err != nil {
		logf("ERROR", "config: %v", err)
		return 2
	}
	week, err := parseAsOf(*asOf, time.Now())
	if err != nil {
		logf("ERROR", "%v", err)
		return 2
	}
	// A refresh-only eligibility run makes no API call, so it does not need a valid token.
	if *createLinks {
		if err := checkAdminToken(cfg.AdminAPIToken); err != nil {
			logf("ERROR", "%v", err)
			return 2
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	start := time.Now()
	runDate := start.UTC().Format("20060102") // stamped on every link name this run creates
	logf("INFO", "start per_pair=%d link_date=%s geo=%s sub_id=%q multiplier=%g dry_run=%v",
		cfg.LinkCount, runDate, cfg.GeoID, cfg.SubID, cfg.RateMultiplier, *dryRun)

	db, err := openDB(cfg)
	if err != nil {
		logf("ERROR", "%v", err)
		return 2
	}
	defer db.Close()

	elig, err := runEligibility(ctx, cfg, db, eligibilityOpts{
		RefreshASINs: *refreshASINs, RefreshAffiliates: *refreshAffiliates, Recompute: *recompute,
		CreateLinks: *createLinks, DryRun: *dryRun, WeekStart: week,
	})
	keys := elig.Keys
	if err != nil {
		logf("ERROR", "eligibility: %v", err)
		return 2
	}
	if !*createLinks {
		logf("INFO", "done create_links=false dur=%s", time.Since(start).Round(time.Millisecond))
		return 0
	}
	if len(keys) == 0 {
		logf("INFO", "nothing to create: no eligible pairs left done=%d dur=%s", elig.Done, time.Since(start).Round(time.Millisecond))
		return 0
	}

	// Planning only reads, so a dropped connection is retried as a whole.
	var pairs []*pair
	var users map[string]userRow
	err = withDBRetry(ctx, "plan", func() (e error) {
		pairs, users, e = planPairs(ctx, cfg, db, keys, runDate)
		return e
	})
	if err != nil {
		logf("ERROR", "plan: %v", err)
		return 2
	}
	for _, p := range pairs {
		if p.Skip != "" {
			logf("SKIP", "affiliate=%s asin=%s reason=%q", p.Affiliate, p.ASIN, p.Skip)
			continue
		}
		logf("INFO", "plan affiliate=%s asin=%s campaign=%d source=%s interval=%s wanted=%d existing=%d to_create=%d",
			p.Affiliate, p.ASIN, p.Campaign.CampaignID, p.Campaign.Source, p.Interval, p.Wanted, p.Existing, len(p.todo))
	}

	if *dryRun {
		printSummary(pairs, start)
		reportFailures(cfg.FailuresDir, pairs, start)
		return 0
	}

	// Progress goes to the eligibility table through a writable connection. It is
	// only a cache over the link table, so without it the run still goes ahead.
	var prog *progress
	var onFinish func(*pair)
	if w, err := openWriteDB(cfg); err != nil {
		logf("WARN", "progress writer unavailable, pair status will not be recorded: %v", err)
	} else {
		defer w.Close()
		prog = newProgress(w, elig.Week, cfg.GeoID)
		onFinish = prog.finish
	}

	fatal := execute(ctx, cfg, db, pairs, users, onFinish)
	prog.finishAll(pairs)
	failed := printSummary(pairs, start)
	reportFailures(cfg.FailuresDir, pairs, start)
	switch {
	case fatal != nil:
		logf("ERROR", "run stopped: %v", fatal)
		return 2
	case failed:
		return 1
	}
	return 0
}

func checkAdminToken(token string) error {
	exp, err := jwtExpiry(token)
	if err != nil {
		return fmt.Errorf("ADMIN_API_TOKEN: %v", err)
	}
	if exp.IsZero() {
		logf("WARN", "admin token has no exp claim")
		return nil
	}
	days := time.Until(exp).Hours() / 24
	if days <= 0 {
		return fmt.Errorf("ADMIN_API_TOKEN expired on %s; re-mint with platform=velocityx-launch", exp.UTC().Format("2006-01-02"))
	}
	level := "INFO"
	if days < tokenWarnDays {
		level = "WARN"
	}
	logf(level, "admin token expires=%s days_left=%.0f", exp.UTC().Format("2006-01-02"), days)
	return nil
}

// planPairs reads everything the run needs and returns one pair per key (the
// eligible (affiliate, asin) pairs), each either skipped with a reason or
// carrying its todo names.
// runDate (YYYYMMDD, UTC) is stamped on the names of the links this run creates.
func planPairs(ctx context.Context, cfg *Config, db *DB, keys []pairKey, runDate string) ([]*pair, map[string]userRow, error) {
	affiliates, asinList := uniqueSides(keys)
	asinTable, err := db.resolveTable(ctx, "asin")
	if err != nil {
		return nil, nil, err
	}
	cpTable, err := db.resolveTable(ctx, "campaign_product")
	if err != nil {
		return nil, nil, err
	}
	campTable, err := db.resolveTable(ctx, "campaign")
	if err != nil {
		return nil, nil, err
	}
	brandTable, err := db.resolveTable(ctx, "brand")
	if err != nil {
		return nil, nil, err
	}

	users, err := db.users(ctx, affiliates)
	if err != nil {
		return nil, nil, err
	}
	var userIDs []string
	for _, u := range users {
		userIDs = append(userIDs, u.UserID)
	}
	catalog, err := db.asins(ctx, asinTable, asinList)
	if err != nil {
		return nil, nil, err
	}
	grants, err := db.privateGrants(ctx, asinList, userIDs)
	if err != nil {
		return nil, nil, err
	}
	campaigns, err := db.pickCampaigns(ctx, cpTable, campTable, asinList, cfg.GeoID)
	if err != nil {
		return nil, nil, err
	}
	// Effective source per campaign, resolved once per campaign.
	sourceByCampaign := map[int]string{}
	for asin, c := range campaigns {
		src, ok := sourceByCampaign[c.CampaignID]
		if !ok {
			src = effectiveSource(c.Label, func() (string, bool) {
				return db.chainSource(ctx, brandTable, c.BrandID, c.AdvertiserID)
			})
			sourceByCampaign[c.CampaignID] = src
		}
		c.Source = src
		campaigns[asin] = c
	}
	existing, err := db.existingLinkNames(ctx, affiliates, asinList, cfg.SubID)
	if err != nil {
		return nil, nil, err
	}

	var pairs []*pair
	for _, k := range keys {
		aff, asin := k.Affiliate, k.ASIN
		u, uok := users[aff]
		p := &pair{Affiliate: aff, ASIN: asin, Wanted: cfg.LinkCount}
		pairs = append(pairs, p)
		switch {
		case !uok:
			p.Skip = "affiliate not found in user table"
			continue
		case u.Disabled:
			p.Skip = "affiliate is disabled"
			continue
		}
		if reason := asinBlockReason(catalog, grants, asin, u); reason != "" {
			p.Skip = reason
			continue
		}
		c, ok := campaigns[asin]
		if !ok {
			p.Skip = "no active campaign for this ASIN in geo " + cfg.GeoID
			continue
		}
		p.Campaign = c
		if p.Interval, err = cfg.intervalFor(c.Source); err != nil {
			return nil, nil, err
		}
		if name := linkName(aff, asin, 1, cfg.LinkCount, runDate); !linkNameRe.MatchString(name) {
			p.Skip = "link name " + name + " has characters other than letters, digits, '_' and '-'"
			continue
		}
		p.todo = missingLinkNames(aff, asin, cfg.LinkCount, runDate, existing[aff+"|"+asin])
		p.Existing = cfg.LinkCount - len(p.todo)
	}
	return pairs, users, nil
}

// asinBlockReason applies the backend's pre-checks for a non-admin caller
// (GenerateAttributionLink): catalog presence, private access, status, visibility.
func asinBlockReason(catalog map[string]asinRow, grants map[string]bool, asin string, u userRow) string {
	a, ok := catalog[asin]
	if !ok {
		return "ASIN not in the product catalog"
	}
	role := strings.ToLower(u.Role)
	if (role == "publisher" || role == "advertiser") && strings.EqualFold(a.AccessType, "private") && !grants[asin+"|"+u.UserID] {
		return "private ASIN, affiliate has no access"
	}
	if a.Status != "" && a.Status != "active" && a.Status != "out_of_stock" {
		return "ASIN status is " + a.Status
	}
	if a.Visible.Valid && !a.Visible.Bool {
		return "ASIN is hidden"
	}
	return ""
}

// effectiveSource mirrors the backend's dispatch key: the campaign's label,
// re-routed to the brand->advertiser->source chain when that names a different,
// chain-verified network. Direct and Impact always keep their label.
func effectiveSource(label string, chain func() (string, bool)) string {
	key := sourceKey(label)
	if key == "direct" || key == "impact" {
		return key
	}
	name, ok := chain()
	if !ok {
		return key
	}
	ck := sourceKey(name)
	if ck != "" && ck != key && chainVerifiedSources[ck] {
		return ck
	}
	return key
}

// linkName is the link name for one slot: <affiliate>_<asin>_L<nnn>_<YYYYMMDD>,
// e.g. AFF125984_B0006VP84Q_L001_20261222. The slot is zero-padded to at least 3
// digits (L001 … L288; L0001 … once LINK_COUNT passes 999). date is the run's
// start date in UTC.
func linkName(affiliate, asin string, slot, count int, date string) string {
	width := len(fmt.Sprint(count))
	if width < 3 {
		width = 3
	}
	return fmt.Sprintf("%s_%s_L%0*d_%s", affiliate, asin, width, slot, date)
}

// storedSlots returns the slot numbers (1 for L001, …) the pair already has
// links for, whatever date their name carries, so a re-run on a later day does
// not create the same slot again. The backend stores a name as
// "<AFF>_API_<name>" (some paths store it bare); both forms match. Names in any
// other format (the old <prefix>_001 names) are not counted.
func storedSlots(affiliate, asin string, stored []string) map[int]bool {
	re := regexp.MustCompile(`(?i)^` + regexp.QuoteMeta(affiliate) + `_` + regexp.QuoteMeta(asin) + `_L(\d+)_\d{8}$`)
	have := map[int]bool{}
	for _, s := range stored {
		if i := strings.LastIndex(s, "_API_"); i >= 0 {
			s = s[i+len("_API_"):]
		}
		if m := re.FindStringSubmatch(s); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				have[n] = true
			}
		}
	}
	return have
}

// missingLinkNames returns the names of every slot 1..count the pair does not
// have yet, stamped with date.
func missingLinkNames(affiliate, asin string, count int, date string, stored []string) []string {
	have := storedSlots(affiliate, asin, stored)
	var out []string
	for slot := 1; slot <= count; slot++ {
		if !have[slot] {
			out = append(out, linkName(affiliate, asin, slot, count, date))
		}
	}
	return out
}

// execute runs one goroutine per source. It returns a non-nil error only for a
// failure that stops the whole run (the admin token was rejected, or the backend
// has no /proxy-login route). Every other failure stays inside its affiliate,
// (affiliate, ASIN) pair or source: see runSource.
// onFinished (may be nil) is called once for each pair whose links all ran.
func execute(ctx context.Context, cfg *Config, db *DB, pairs []*pair, users map[string]userRow, onFinished func(*pair)) error {
	bySource := map[string][]*pair{}
	for _, p := range pairs {
		if p.Skip == "" && len(p.todo) > 0 {
			bySource[p.Campaign.Source] = append(bySource[p.Campaign.Source], p)
		}
	}
	if len(bySource) == 0 {
		logf("INFO", "nothing to create")
		return nil
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	api := newAPIClient(cfg)
	ts := newTokenStore(api, users)

	var (
		fatalMu sync.Mutex
		fatal   error
		once    sync.Once
		wg      sync.WaitGroup
	)
	setFatal := func(err error) {
		fatalMu.Lock()
		if fatal == nil {
			fatal = err
		}
		fatalMu.Unlock()
		cancel()
	}
	// One DB read after the first created link: warns if the backend does not
	// yet store link_type "system" (the backend change is not deployed).
	checkLinkType := func(p *pair, name string) {
		if db == nil {
			return
		}
		once.Do(func() {
			lt, err := db.storedLinkType(ctx, p.Affiliate, p.ASIN, name)
			switch {
			case err != nil:
				logf("WARN", "link_type check failed: %v", err)
			case lt != "system":
				logf("WARN", "backend stored link_type=%q, not \"system\": deploy the vx-3-backend link_type change", lt)
			}
		})
	}
	create := func(ctx context.Context, pc *pacer, p *pair, name string) (linkOutcome, error) {
		return api.createLink(ctx, ts, pc, linkRequest{
			VXCampaignID: p.Campaign.CampaignID, ASIN: p.ASIN, LinkName: name,
			AffiliateID: p.Affiliate, SubID: cfg.SubID, Geo: cfg.GeoID, LinkType: "system",
		})
	}

	sources := make([]string, 0, len(bySource))
	for s := range bySource {
		sources = append(sources, s)
	}
	sort.Strings(sources)
	for _, src := range sources {
		list := bySource[src]
		wg.Add(1)
		go func() {
			defer wg.Done()
			runSource(runCtx, src, list, cfg.SourceMaxConsecutiveFailures, create, setFatal, checkLinkType, onFinished)
		}()
	}
	wg.Wait()
	return fatal
}

// linkCreator makes one link for a pair, waiting on the source's pacer first.
type linkCreator func(ctx context.Context, pc *pacer, p *pair, name string) (linkOutcome, error)

// runSource creates every planned link of one source, round-robin across its
// pairs so no (affiliate, asin) waits for another to finish. Failures stay local:
//   - an affiliate that cannot be logged in drops only its own pairs;
//   - a 400/403/404 drops only that (affiliate, asin) pair;
//   - a link that still fails after its retries counts toward maxConsecFail: that
//     many in a row (0 disables) stops THIS source, its remaining links are not_run;
//   - a panic stops THIS source the same way.
//
// Other sources run in their own goroutines and are never affected.
func runSource(ctx context.Context, src string, list []*pair, maxConsecFail int, create linkCreator,
	setFatal func(error), onCreated func(*pair, string), onFinished func(*pair)) {
	pc := newPacer(list[0].Interval)
	t0 := time.Now()
	logf("INFO", "source=%s start pairs=%d interval=%s", src, len(list), pc.interval)
	done := 0

	// The link in flight when a panic hits is put back so it is counted as not run.
	var cur *pair
	var curName string
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if cur != nil {
			cur.todo = append([]string{curName}, cur.todo...)
			cur.dead = false
		}
		reason := fmt.Sprintf("source panicked: %v", r)
		n := stopSource(list, reason)
		logf("ERROR", "source=%s %s not_run=%d dur=%s", src, reason, n, time.Since(t0).Round(time.Millisecond))
	}()

	consec := 0
	for active := list; len(active) > 0; {
		var next []*pair
		for _, p := range active {
			if p.dead || len(p.todo) == 0 {
				continue
			}
			name := p.todo[0]
			p.todo = p.todo[1:]
			cur, curName = p, name
			out, err := create(ctx, pc, p, name)
			kind := handleResult(p, name, out, err, setFatal, ctx)
			cur = nil
			switch kind {
			case resultStop:
				continue
			case resultCreated:
				consec = 0
				if onCreated != nil {
					onCreated(p, name)
				}
			case resultDup:
				consec = 0
			case resultGiveUp:
				consec++
				if maxConsecFail > 0 && consec >= maxConsecFail {
					reason := fmt.Sprintf("source stopped after %d consecutive failures: %s", consec, p.Reason)
					n := stopSource(list, reason)
					logf("ERROR", "source=%s stopped after %d consecutive failures not_run=%d last_err=%s dur=%s",
						src, consec, n, p.Reason, time.Since(t0).Round(time.Millisecond))
					return
				}
			}
			done++
			if done%50 == 0 {
				logf("INFO", "source=%s progress done=%d", src, done)
			}
			if !p.dead && len(p.todo) > 0 {
				next = append(next, p)
			} else if onFinished != nil {
				onFinished(p)
			}
		}
		active = next
	}
	logf("INFO", "source=%s done calls=%d dur=%s", src, done, time.Since(t0).Round(time.Millisecond))
}

// stopSource marks every remaining link of the source's live pairs as not run,
// with reason. It returns how many links that was.
func stopSource(list []*pair, reason string) int {
	n := 0
	for _, p := range list {
		if p.dead || len(p.todo) == 0 {
			continue
		}
		p.NotRun += len(p.todo)
		n += len(p.todo)
		p.Reason = reason
		p.todo, p.dead = nil, true
	}
	return n
}

// resultKind is what one link call meant for its source.
type resultKind int

const (
	resultCreated  resultKind = iota
	resultDup                 // already existed (409)
	resultGiveUp              // still failing after the retries: counts toward the source breaker
	resultPairDrop            // affiliate- or pair-specific refusal: the pair is dropped, the source carries on
	resultStop                // the run is stopping (fatal error or cancelled)
)

// handleResult records one call's outcome on the pair and reports its kind.
func handleResult(p *pair, name string, out linkOutcome, err error, setFatal func(error), ctx context.Context) resultKind {
	var ae *affiliateError
	var pe *pairError
	switch {
	case err == nil && out == outcomeCreated:
		p.Created++
		return resultCreated
	case err == nil:
		p.Dup++
		return resultDup
	case isFatal(err):
		setFatal(err)
		p.NotRun += 1 + len(p.todo)
		p.Reason = "run stopped: " + err.Error()
		p.todo, p.dead = nil, true
		return resultStop
	case ctx.Err() != nil:
		p.NotRun += 1 + len(p.todo)
		if p.Reason == "" {
			p.Reason = "run cancelled"
		}
		p.todo, p.dead = nil, true
		return resultStop
	case errors.As(err, &ae), errors.As(err, &pe):
		p.Failed += 1 + len(p.todo)
		p.Reason = err.Error()
		logf("ERROR", "affiliate=%s asin=%s name=%s %v; dropping the pair's remaining %d", p.Affiliate, p.ASIN, name, err, len(p.todo))
		p.todo, p.dead = nil, true
		return resultPairDrop
	default:
		p.Failed++
		p.Reason = err.Error()
		logf("ERROR", "affiliate=%s asin=%s name=%s %v", p.Affiliate, p.ASIN, name, err)
		return resultGiveUp
	}
}

// printSummary logs one line per pair plus a total; it reports whether anything failed.
func printSummary(pairs []*pair, start time.Time) bool {
	var t pair
	skipped := 0
	for _, p := range pairs {
		if p.Skip != "" {
			skipped++
			continue
		}
		logf("INFO", "result affiliate=%s asin=%s source=%s wanted=%d existing=%d created=%d dup=%d failed=%d not_run=%d",
			p.Affiliate, p.ASIN, p.Campaign.Source, p.Wanted, p.Existing, p.Created, p.Dup, p.Failed, p.NotRun)
		t.Wanted += p.Wanted
		t.Existing += p.Existing
		t.Created += p.Created
		t.Dup += p.Dup
		t.Failed += p.Failed
		t.NotRun += p.NotRun
	}
	level := "INFO"
	if t.Failed > 0 || t.NotRun > 0 {
		level = "WARN"
	}
	logf(level, "total pairs=%d skipped=%d wanted=%d existing=%d created=%d dup=%d failed=%d not_run=%d dur=%s",
		len(pairs), skipped, t.Wanted, t.Existing, t.Created, t.Dup, t.Failed, t.NotRun, time.Since(start).Round(time.Millisecond))
	return t.Failed > 0 || t.NotRun > 0
}
