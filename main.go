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
// slower than vx-3-backend's own limiter, and NIGHT_RATE_MULTIPLIER (default 2)
// times slower during the IST night window NIGHT_START..NIGHT_END (default
// 23:00-07:00); the pace is re-chosen on every call. Sources run in parallel,
// each at its own pace, and every source works through the SAME affiliate order
// (fewest remaining links first), one pair at a time: affiliates finish one by
// one, and an affiliate's proxy token is minted just before its first link and
// dropped once its last source is done with it.
//
// Usage (one run, then exit):
//
//	vx-link-gen --once [--refresh-asins=true] [--refresh-affiliates=true] [--recompute]
//	            [--create-links=true] [--as-of=YYYY-MM-DD] [--dry-run] [--env=/path/to/.env]
//
// Any run flag implies --once. With no run flag the binary is a service, like
// vx-3-report (server.go): a Gin server on LINKGEN_ADDR that starts a run on
// POST /api/v1/links/run (header X-Link-Cron-Key = LINKGEN_CRON_KEY). Cron, every Monday 03:00:
//
//	0 3 * * 1 /usr/local/bin/vx-3-link-generator-run >> /home/ubuntu/vx-dev/vx-3-link-generator/cron.log 2>&1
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
	Interval  intervalSched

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
	once := flag.Bool("once", false, "do one run and exit instead of starting the service (implied by any run flag below)")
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Like vx-3-report, the binary is a server by default. A one-off run is --once,
	// or any run flag given explicitly (so `./vx-link-gen --dry-run` still just runs).
	if !*once && !runFlagSet(flag.CommandLine) {
		if err := serve(ctx); err != nil {
			logf("ERROR", "serve: %v", err)
			return 2
		}
		return 0
	}
	res := runOnce(ctx, fmt.Sprintf("cli-%d", time.Now().Unix()), runOpts{
		DryRun: *dryRun, RefreshASINs: *refreshASINs, RefreshAffiliates: *refreshAffiliates,
		CreateLinks: *createLinks, Recompute: *recompute, AsOf: *asOf,
	})
	return res.Code
}

// runFlags are the flags that only make sense for one run; setting any of them
// explicitly selects a one-off run.
var runFlags = map[string]bool{
	"dry-run": true, "refresh-asins": true, "refresh-affiliates": true,
	"create-links": true, "recompute": true, "as-of": true, "eligibility": true,
}

func runFlagSet(fs *flag.FlagSet) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if runFlags[f.Name] {
			set = true
		}
	})
	return set
}

// runOpts are the per-run switches, shared by the CLI flags and POST /run.
type runOpts struct {
	DryRun            bool   `json:"dry_run"`
	RefreshASINs      bool   `json:"refresh_asins"`
	RefreshAffiliates bool   `json:"refresh_affiliates"`
	CreateLinks       bool   `json:"create_links"`
	Recompute         bool   `json:"recompute"`
	AsOf              string `json:"as_of"`
}

// defaultRunOpts are the CLI flag defaults.
func defaultRunOpts() runOpts {
	return runOpts{RefreshASINs: true, RefreshAffiliates: true, CreateLinks: true}
}

// runResult is how one run ended. Code is the CLI exit code: 0 ok, 1 some links
// failed or did not run, 2 config/DB/admin-token/proxy-login-route error.
type runResult struct {
	Code   int     `json:"exit_code"`
	Error  string  `json:"error,omitempty"`
	Totals *totals `json:"totals,omitempty"`
}

func failRun(format string, args ...any) runResult {
	msg := fmt.Sprintf(format, args...)
	logf("ERROR", "%s", msg)
	return runResult{Code: 2, Error: msg}
}

// runOnce does one full run: eligibility, planning, link creation. ctx
// cancellation stops it the way Ctrl-C does (in-flight work stops, progress is
// written so the next run resumes).
func runOnce(ctx context.Context, runID string, o runOpts) runResult {
	cfg, err := loadConfig()
	if err != nil {
		return failRun("config: %v", err)
	}
	week, err := parseAsOf(o.AsOf, time.Now())
	if err != nil {
		return failRun("%v", err)
	}
	// A refresh-only eligibility run makes no API call, so it does not need a valid token.
	if o.CreateLinks {
		if err := checkAdminToken(cfg.AdminAPIToken); err != nil {
			return failRun("%v", err)
		}
	}

	start := time.Now()
	runDate := start.UTC().Format("20060102") // stamped on every link name this run creates
	logf("INFO", "start run_id=%s per_pair=%d link_date=%s geo=%s sub_id=%q multiplier=%g night_multiplier=%g night=%s-%s_IST dry_run=%v",
		runID, cfg.LinkCount, runDate, cfg.GeoID, cfg.SubID, cfg.RateMultiplier, cfg.NightMultiplier,
		clockString(cfg.NightStart), clockString(cfg.NightEnd), o.DryRun)

	db, err := openDB(cfg)
	if err != nil {
		return failRun("%v", err)
	}
	defer db.Close()

	elig, err := runEligibility(ctx, cfg, db, eligibilityOpts{
		RefreshASINs: o.RefreshASINs, RefreshAffiliates: o.RefreshAffiliates, Recompute: o.Recompute,
		CreateLinks: o.CreateLinks, DryRun: o.DryRun, WeekStart: week,
	})
	if err != nil {
		return failRun("eligibility: %v", err)
	}
	keys := elig.Keys
	if !o.CreateLinks {
		logf("INFO", "done run_id=%s create_links=false dur=%s", runID, time.Since(start).Round(time.Millisecond))
		return runResult{}
	}
	if len(keys) == 0 {
		logf("INFO", "done run_id=%s nothing to create: no eligible pairs left done=%d dur=%s", runID, elig.Done, time.Since(start).Round(time.Millisecond))
		return runResult{Totals: &totals{DonePairs: elig.Done}}
	}

	// Planning only reads, so a dropped connection is retried as a whole.
	var pairs []*pair
	var users map[string]userRow
	err = withDBRetry(ctx, "plan", func() (e error) {
		pairs, users, e = planPairs(ctx, cfg, db, keys, runDate, elig.Week.Format("20060102"))
		return e
	})
	if err != nil {
		return failRun("plan: %v", err)
	}
	for _, p := range pairs {
		if p.Skip != "" {
			logf("SKIP", "affiliate=%s asin=%s reason=%q", p.Affiliate, p.ASIN, p.Skip)
			continue
		}
		logf("INFO", "plan affiliate=%s asin=%s campaign=%d source=%s interval=%s wanted=%d existing=%d to_create=%d",
			p.Affiliate, p.ASIN, p.Campaign.CampaignID, p.Campaign.Source, p.Interval, p.Wanted, p.Existing, len(p.todo))
	}

	if o.DryRun {
		t := printSummary(pairs, start)
		t.DonePairs = elig.Done
		reportFailures(cfg.FailuresDir, pairs, start)
		logf("INFO", "done run_id=%s dry_run=true", runID)
		return runResult{Totals: &t}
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
	t := printSummary(pairs, start)
	t.DonePairs = elig.Done
	reportFailures(cfg.FailuresDir, pairs, start)
	res := runResult{Totals: &t}
	switch {
	case fatal != nil:
		res.Code, res.Error = 2, "run stopped: "+fatal.Error()
		logf("ERROR", "run stopped: %v", fatal)
	case t.Failed > 0 || t.NotRun > 0:
		res.Code = 1
	}
	logf("INFO", "done run_id=%s exit_code=%d", runID, res.Code)
	return res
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
// weekFrom (YYYYMMDD, the eligibility week's Monday) limits the existing links
// that count: each week every eligible pair gets its own full set of links.
func planPairs(ctx context.Context, cfg *Config, db *DB, keys []pairKey, runDate, weekFrom string) ([]*pair, map[string]userRow, error) {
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
		p.todo = missingLinkNames(aff, asin, cfg.LinkCount, runDate, weekFrom, existing[aff+"|"+asin])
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
// links for in this week: links whose name carries a date on or after weekFrom
// (YYYYMMDD, the week's Monday). A re-run later in the same week does not create
// a slot again; links from earlier weeks do not count, so every week each
// eligible pair gets a fresh set. There is no upper bound, so a run for an older
// week (--as-of) still resumes its own links, which carry today's date.
// The backend stores a name as
// "<AFF>_API_<name>" (some paths store it bare); both forms match. Names in any
// other format (the old <prefix>_001 names) are not counted.
func storedSlots(affiliate, asin, weekFrom string, stored []string) map[int]bool {
	re := regexp.MustCompile(`(?i)^` + regexp.QuoteMeta(affiliate) + `_` + regexp.QuoteMeta(asin) + `_L(\d+)_(\d{8})$`)
	have := map[int]bool{}
	for _, s := range stored {
		if i := strings.LastIndex(s, "_API_"); i >= 0 {
			s = s[i+len("_API_"):]
		}
		if m := re.FindStringSubmatch(s); m != nil && m[2] >= weekFrom {
			if n, err := strconv.Atoi(m[1]); err == nil {
				have[n] = true
			}
		}
	}
	return have
}

// missingLinkNames returns the names of every slot 1..count the pair does not
// have yet, stamped with date.
func missingLinkNames(affiliate, asin string, count int, date, weekFrom string, stored []string) []string {
	have := storedSlots(affiliate, asin, weekFrom, stored)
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

	// Every source works through the same affiliate order, one pair at a time,
	// so affiliates finish one by one while each source keeps its own pace.
	rank := affiliateRank(bySource)
	for _, list := range bySource {
		sortByAffiliate(list, rank)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	api := newAPIClient(cfg)
	ts := newTokenStore(api, users)
	tracker := newAffTracker(bySource, ts.forget)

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
			runSource(runCtx, src, list, cfg.SourceMaxConsecutiveFailures, create, setFatal, checkLinkType, onFinished, tracker)
		}()
	}
	wg.Wait()
	return fatal
}

// linkCreator makes one link for a pair, waiting on the source's pacer first.
type linkCreator func(ctx context.Context, pc *pacer, p *pair, name string) (linkOutcome, error)

// runSource creates every planned link of one source, one pair at a time, in
// list order (execute sorts it by affiliate rank), so each affiliate's links in
// this source are all made before the next affiliate starts. Failures stay local:
//   - an affiliate that cannot be logged in drops only its own pairs;
//   - a 400/403/404 drops only that (affiliate, asin) pair;
//   - a link that still fails after its retries counts toward maxConsecFail: that
//     many in a row (0 disables) stops THIS source, its remaining links are not_run;
//   - a panic stops THIS source the same way.
//
// Other sources run in their own goroutines and are never affected. tr (may be
// nil) is told when this source has finished each affiliate, including every
// affiliate it never reached because it stopped.
func runSource(ctx context.Context, src string, list []*pair, maxConsecFail int, create linkCreator,
	setFatal func(error), onCreated func(*pair, string), onFinished func(*pair), tr *affTracker) {
	pc := newSchedPacer(src, list[0].Interval)
	t0 := time.Now()
	logf("INFO", "source=%s start pairs=%d interval=%s", src, len(list), pc.sched)
	done := 0

	// Registered first so it runs last, after the panic handler below has
	// marked the remaining links not run.
	released := map[string]bool{}
	release := func(aff string) {
		if !released[aff] {
			released[aff] = true
			tr.release(aff)
		}
	}
	defer func() {
		for _, p := range list {
			release(p.Affiliate)
		}
	}()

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
	for i, p := range list {
		tr.begin(p.Affiliate)
		stopped := false
		for !p.dead && len(p.todo) > 0 {
			name := p.todo[0]
			p.todo = p.todo[1:]
			cur, curName = p, name
			out, err := create(ctx, pc, p, name)
			kind := handleResult(p, name, out, err, setFatal, ctx)
			cur = nil
			switch kind {
			case resultStop:
				stopped = true
				continue
			case resultCreated:
				consec = 0
				if onCreated != nil {
					onCreated(p, name)
				}
			case resultDup:
				consec = 0
			case resultSourceStop:
				reason := "source stopped: " + p.Reason
				last := p.Reason
				n := stopSource(list, reason)
				logf("ERROR", "source=%s stopped: vendor auth failed not_run=%d last_err=%s dur=%s",
					src, n, last, time.Since(t0).Round(time.Millisecond))
				return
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
		}
		if !stopped && onFinished != nil {
			onFinished(p)
		}
		if i == len(list)-1 || list[i+1].Affiliate != p.Affiliate {
			release(p.Affiliate)
		}
	}
	logf("INFO", "source=%s done calls=%d dur=%s", src, done, time.Since(t0).Round(time.Millisecond))
}

// affiliateRank orders affiliates by their remaining links over all sources,
// fewest first, ties by affiliate ID: small affiliates finish early, and the
// order is the same on a resume.
func affiliateRank(bySource map[string][]*pair) map[string]int {
	work := map[string]int{}
	for _, list := range bySource {
		for _, p := range list {
			work[p.Affiliate] += len(p.todo)
		}
	}
	affs := make([]string, 0, len(work))
	for a := range work {
		affs = append(affs, a)
	}
	sort.Slice(affs, func(i, j int) bool {
		if work[affs[i]] != work[affs[j]] {
			return work[affs[i]] < work[affs[j]]
		}
		return affs[i] < affs[j]
	})
	rank := make(map[string]int, len(affs))
	for i, a := range affs {
		rank[a] = i
	}
	return rank
}

// sortByAffiliate sorts one source's pairs by affiliate rank, then ASIN, so the
// affiliate's pairs sit together.
func sortByAffiliate(list []*pair, rank map[string]int) {
	sort.SliceStable(list, func(i, j int) bool {
		ri, rj := rank[list[i].Affiliate], rank[list[j].Affiliate]
		if ri != rj {
			return ri < rj
		}
		return list[i].ASIN < list[j].ASIN
	})
}

// affTracker knows how many sources still have work for each affiliate. When
// the last one finishes it, the affiliate's token is dropped and one summary
// line is logged. A nil tracker does nothing.
type affTracker struct {
	mu        sync.Mutex
	remaining map[string]int
	pairs     map[string][]*pair
	started   map[string]time.Time
	forget    func(affiliate string)
}

func newAffTracker(bySource map[string][]*pair, forget func(string)) *affTracker {
	t := &affTracker{remaining: map[string]int{}, pairs: map[string][]*pair{},
		started: map[string]time.Time{}, forget: forget}
	for _, list := range bySource {
		seen := map[string]bool{}
		for _, p := range list {
			t.pairs[p.Affiliate] = append(t.pairs[p.Affiliate], p)
			if !seen[p.Affiliate] {
				seen[p.Affiliate] = true
				t.remaining[p.Affiliate]++
			}
		}
	}
	return t
}

// begin notes when the first source reached the affiliate.
func (t *affTracker) begin(aff string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.started[aff]; !ok {
		t.started[aff] = time.Now()
		logf("INFO", "affiliate=%s start sources=%d", aff, t.remaining[aff])
	}
}

// release is called once per (source, affiliate) when that source is finished
// with the affiliate.
func (t *affTracker) release(aff string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.remaining[aff] <= 0 {
		return
	}
	t.remaining[aff]--
	if t.remaining[aff] > 0 {
		return
	}
	if t.forget != nil {
		t.forget(aff)
	}
	var created, dup, failed, notRun int
	for _, p := range t.pairs[aff] {
		created += p.Created
		dup += p.Dup
		failed += p.Failed
		notRun += p.NotRun + len(p.todo)
	}
	dur := time.Duration(0)
	if s, ok := t.started[aff]; ok {
		dur = time.Since(s).Round(time.Millisecond)
	}
	logf("INFO", "affiliate=%s done pairs=%d created=%d dup=%d failed=%d not_run=%d dur=%s",
		aff, len(t.pairs[aff]), created, dup, failed, notRun, dur)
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
	resultCreated    resultKind = iota
	resultDup                   // already existed (409)
	resultGiveUp                // still failing after the retries: counts toward the source breaker
	resultPairDrop              // affiliate- or pair-specific refusal: the pair is dropped, the source carries on
	resultStop                  // the run is stopping (fatal error or cancelled)
	resultSourceStop            // the source's vendor auth failed: stop this source at once
)

// handleResult records one call's outcome on the pair and reports its kind.
func handleResult(p *pair, name string, out linkOutcome, err error, setFatal func(error), ctx context.Context) resultKind {
	var ae *affiliateError
	var pe *pairError
	var se *sourceError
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
	case errors.As(err, &se):
		// The link is put back so stopSource counts it as not run with the rest.
		p.todo = append([]string{name}, p.todo...)
		p.Reason = err.Error()
		return resultSourceStop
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

// totals are a run's link counts, for the log and GET /status.
type totals struct {
	Pairs     int `json:"pairs"`
	Skipped   int `json:"skipped"`
	Wanted    int `json:"wanted"`
	Existing  int `json:"existing"`
	Created   int `json:"created"`
	Dup       int `json:"dup"`
	Failed    int `json:"failed"`
	NotRun    int `json:"not_run"`
	DonePairs int `json:"done_pairs"` // pairs an earlier run finished, skipped this run
}

// printSummary logs one line per pair plus a total, and returns the totals.
func printSummary(pairs []*pair, start time.Time) totals {
	t := totals{Pairs: len(pairs)}
	for _, p := range pairs {
		if p.Skip != "" {
			t.Skipped++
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
		t.Pairs, t.Skipped, t.Wanted, t.Existing, t.Created, t.Dup, t.Failed, t.NotRun, time.Since(start).Round(time.Millisecond))
	return t
}
