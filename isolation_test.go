package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBackend answers /proxy-login and /generate-link. Proxy-login returns
// "tok-<user_id>" unless loginStatus names another status for that user.
// generate-link asks linkStatus(asin, name, attempt) for the status to answer.
type fakeBackend struct {
	mu          sync.Mutex
	logins      map[string]int
	linkCalls   map[string]int // asin|name -> attempts
	loginStatus map[string]int
	linkStatus  func(asin, name string, attempt int) int
	linkBody    func(asin string) string // optional response body for /generate-link
	seq         []string                 // "login:<user_id>" / "link:<affiliate>|<asin>", in arrival order
}

func newFakeBackend(t *testing.T, fb *fakeBackend) *httptest.Server {
	t.Helper()
	fb.logins = map[string]int{}
	fb.linkCalls = map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		defer fb.mu.Unlock()
		switch r.URL.Path {
		case "/proxy-login":
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			uid := body["target_user_id"]
			fb.logins[uid]++
			fb.seq = append(fb.seq, "login:"+uid)
			if st, ok := fb.loginStatus[uid]; ok {
				w.WriteHeader(st)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"token": "tok-" + uid})
		case "/generate-link":
			var req linkRequest
			json.NewDecoder(r.Body).Decode(&req)
			key := req.ASIN + "|" + req.LinkName
			fb.linkCalls[key]++
			fb.seq = append(fb.seq, "link:"+req.AffiliateID+"|"+req.ASIN)
			st := http.StatusOK
			if fb.linkStatus != nil {
				st = fb.linkStatus(req.ASIN, req.LinkName, fb.linkCalls[key])
			}
			w.WriteHeader(st)
			if fb.linkBody != nil {
				w.Write([]byte(fb.linkBody(req.ASIN)))
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fastRetries(t *testing.T) {
	t.Helper()
	saved := retryBackoff
	retryBackoff = []time.Duration{time.Millisecond}
	t.Cleanup(func() { retryBackoff = saved })
}

const testDate = "20261222"

// nm is the name of a pair's slot in these tests.
func nm(aff, asin string, slot, count int) string { return linkName(aff, asin, slot, count, testDate) }

func testPair(aff, asin, source string, n int) *pair {
	return &pair{
		Affiliate: aff, ASIN: asin, Wanted: n,
		Campaign: campaignPick{CampaignID: 1, Source: source},
		todo:     missingLinkNames(aff, asin, n, testDate, testDate, nil),
	}
}

func testConfig(base string, maxConsec int) *Config {
	return &Config{APIBaseURL: base, AdminAPIToken: "admin", GeoID: "US", MaxRetries: 1,
		SourceMaxConsecutiveFailures: maxConsec}
}

// --- proxy-login ---

func TestProxyLoginNoTokenIsCachedAndNamesOnlyKeys(t *testing.T) {
	logins := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logins++
		http.SetCookie(w, &http.Cookie{Name: "access_cookie", Value: "SECRET-COOKIE"})
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"SECRET-TOKEN","user":{"id":1}}`))
	}))
	defer srv.Close()

	api := &APIClient{base: srv.URL, adminToken: "admin", geoID: "US", maxRetries: 2, http: srv.Client()}
	ts := newTokenStore(api, map[string]userRow{"AFF1": {UserID: "u1"}})
	for i := 0; i < 2; i++ {
		_, err := api.createLink(context.Background(), ts, newPacer(0), linkRequest{ASIN: "A", LinkName: "n_001", AffiliateID: "AFF1"})
		var ae *affiliateError
		if !errors.As(err, &ae) {
			t.Fatalf("call %d: want affiliateError, got %v", i, err)
		}
		msg := err.Error()
		for _, want := range []string{"access_token", "user", "access_cookie", "HTTP 200"} {
			if !strings.Contains(msg, want) {
				t.Errorf("error %q lacks %q", msg, want)
			}
		}
		if strings.Contains(msg, "SECRET") {
			t.Errorf("error leaks a value: %q", msg)
		}
	}
	if logins != 1 {
		t.Errorf("logins = %d, want 1 (failure cached)", logins)
	}
}

func TestProxyLoginGiveUpIsCached(t *testing.T) {
	fastRetries(t)
	fb := &fakeBackend{loginStatus: map[string]int{"u1": http.StatusServiceUnavailable}}
	srv := newFakeBackend(t, fb)
	api := &APIClient{base: srv.URL, adminToken: "admin", geoID: "US", maxRetries: 1, http: srv.Client()}
	ts := newTokenStore(api, map[string]userRow{"AFF1": {UserID: "u1"}})
	for i := 0; i < 2; i++ {
		_, err := api.createLink(context.Background(), ts, newPacer(0), linkRequest{ASIN: "A", LinkName: "n_001", AffiliateID: "AFF1"})
		var ae *affiliateError
		if !errors.As(err, &ae) {
			t.Fatalf("call %d: want affiliateError, got %v", i, err)
		}
	}
	if fb.logins["u1"] != 2 {
		t.Errorf("logins = %d, want 2 (one call with one retry, then cached)", fb.logins["u1"])
	}
}

func TestProxyLoginMissingRouteIsFatal(t *testing.T) {
	for _, st := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		fb := &fakeBackend{loginStatus: map[string]int{"u1": st}}
		srv := newFakeBackend(t, fb)
		api := &APIClient{base: srv.URL, adminToken: "admin", geoID: "US", maxRetries: 1, http: srv.Client()}
		ts := newTokenStore(api, map[string]userRow{"AFF1": {UserID: "u1"}})
		_, err := api.createLink(context.Background(), ts, newPacer(0), linkRequest{ASIN: "A", LinkName: "n_001", AffiliateID: "AFF1"})
		if !errors.Is(err, errProxyLoginUnavailable) || !isFatal(err) {
			t.Errorf("status %d: want fatal errProxyLoginUnavailable, got %v", st, err)
		}
	}
}

func TestProxyLoginCancelIsNotCached(t *testing.T) {
	fb := &fakeBackend{}
	srv := newFakeBackend(t, fb)
	api := &APIClient{base: srv.URL, adminToken: "admin", geoID: "US", maxRetries: 1, http: srv.Client()}
	ts := newTokenStore(api, map[string]userRow{"AFF1": {UserID: "u1"}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ts.get(ctx, "AFF1", false, ""); err == nil {
		t.Fatal("want an error on a cancelled ctx")
	}
	if ts.entries["AFF1"].err != nil {
		t.Errorf("cancel was cached: %v", ts.entries["AFF1"].err)
	}
	if tok, err := ts.get(context.Background(), "AFF1", false, ""); err != nil || tok != "tok-u1" {
		t.Errorf("after cancel: tok=%q err=%v", tok, err)
	}
}

// --- failure isolation in execute ---

// One source whose every link fails stops after the breaker; the other source
// creates all its links.
func TestFailingSourceStopsAloneAfterBreaker(t *testing.T) {
	fastRetries(t)
	fb := &fakeBackend{linkStatus: func(asin, _ string, _ int) int {
		if asin == "LV" {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	}}
	srv := newFakeBackend(t, fb)
	lv := testPair("AFF1", "LV", "levanta", 20)
	ar := testPair("AFF1", "AR", "archer", 5)
	users := map[string]userRow{"AFF1": {UserID: "u1"}}

	if err := execute(context.Background(), testConfig(srv.URL, 10), nil, []*pair{lv, ar}, users, nil); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if lv.Failed != 10 || lv.NotRun != 10 || lv.Created != 0 {
		t.Errorf("levanta: failed=%d not_run=%d created=%d, want 10/10/0", lv.Failed, lv.NotRun, lv.Created)
	}
	if !strings.Contains(lv.Reason, "source stopped after 10 consecutive failures") {
		t.Errorf("levanta reason = %q", lv.Reason)
	}
	if ar.Created != 5 || ar.Failed != 0 || ar.NotRun != 0 {
		t.Errorf("archer: created=%d failed=%d not_run=%d, want 5/0/0", ar.Created, ar.Failed, ar.NotRun)
	}
}

// An affiliate whose proxy-login is refused fails alone; one login attempt only.
func TestFailingAffiliateDoesNotStopOthers(t *testing.T) {
	fastRetries(t)
	fb := &fakeBackend{loginStatus: map[string]int{"uX": http.StatusForbidden}}
	srv := newFakeBackend(t, fb)
	x1 := testPair("AFFX", "A", "levanta", 3)
	x2 := testPair("AFFX", "B", "archer", 3)
	y := testPair("AFFY", "A", "levanta", 3)
	users := map[string]userRow{"AFFX": {UserID: "uX"}, "AFFY": {UserID: "uY"}}

	if err := execute(context.Background(), testConfig(srv.URL, 10), nil, []*pair{x1, x2, y}, users, nil); err != nil {
		t.Fatalf("execute: %v", err)
	}
	for _, p := range []*pair{x1, x2} {
		if p.Failed != 3 || p.Created != 0 {
			t.Errorf("%s/%s: failed=%d created=%d, want 3/0", p.Affiliate, p.ASIN, p.Failed, p.Created)
		}
	}
	if y.Created != 3 {
		t.Errorf("AFFY created=%d, want 3", y.Created)
	}
	if fb.logins["uX"] != 1 {
		t.Errorf("AFFX logins = %d, want 1", fb.logins["uX"])
	}
}

// A 404 on one ASIN drops that pair only; it does not count toward the breaker.
func TestFailingASINDoesNotStopOthers(t *testing.T) {
	fastRetries(t)
	fb := &fakeBackend{linkStatus: func(asin, _ string, _ int) int {
		if asin == "GONE" {
			return http.StatusNotFound
		}
		return http.StatusOK
	}}
	srv := newFakeBackend(t, fb)
	gone := testPair("AFF1", "GONE", "levanta", 4)
	ok := testPair("AFF1", "OK", "levanta", 4)
	users := map[string]userRow{"AFF1": {UserID: "u1"}}

	if err := execute(context.Background(), testConfig(srv.URL, 1), nil, []*pair{gone, ok}, users, nil); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if gone.Failed != 4 || gone.Created != 0 {
		t.Errorf("GONE: failed=%d created=%d, want 4/0", gone.Failed, gone.Created)
	}
	if ok.Created != 4 || ok.NotRun != 0 {
		t.Errorf("OK: created=%d not_run=%d, want 4/0 (a pair drop must not trip the breaker)", ok.Created, ok.NotRun)
	}
	if n := fb.linkCalls["GONE|"+nm("AFF1", "GONE", 1, 4)]; n != 1 {
		t.Errorf("GONE attempts = %d, want 1 (4xx is not retried)", n)
	}
}

// A link that fails once then succeeds is retried and created; successes reset
// the breaker, so many such links never stop the source.
func TestRetriedLinkIsCreatedAndResetsBreaker(t *testing.T) {
	fastRetries(t)
	fb := &fakeBackend{linkStatus: func(_, _ string, attempt int) int {
		if attempt == 1 {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	}}
	srv := newFakeBackend(t, fb)
	p := testPair("AFF1", "A", "levanta", 5)
	users := map[string]userRow{"AFF1": {UserID: "u1"}}

	if err := execute(context.Background(), testConfig(srv.URL, 1), nil, []*pair{p}, users, nil); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if p.Created != 5 || p.Failed != 0 || p.NotRun != 0 {
		t.Errorf("created=%d failed=%d not_run=%d, want 5/0/0", p.Created, p.Failed, p.NotRun)
	}
	if n := fb.linkCalls["A|"+nm("AFF1", "A", 1, 5)]; n != 2 {
		t.Errorf("attempts = %d, want 2", n)
	}
}

// Links that keep failing are retried MAX_RETRIES times (3 retries = 4 attempts).
func TestLinkRetriedThreeTimes(t *testing.T) {
	fastRetries(t)
	fb := &fakeBackend{linkStatus: func(string, string, int) int { return http.StatusBadGateway }}
	srv := newFakeBackend(t, fb)
	cfg := testConfig(srv.URL, 0)
	cfg.MaxRetries = 3
	p := testPair("AFF1", "A", "levanta", 1)
	if err := execute(context.Background(), cfg, nil, []*pair{p}, map[string]userRow{"AFF1": {UserID: "u1"}}, nil); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if n := fb.linkCalls["A|"+nm("AFF1", "A", 1, 1)]; n != 4 {
		t.Errorf("attempts = %d, want 4", n)
	}
	if p.Failed != 1 {
		t.Errorf("failed = %d, want 1", p.Failed)
	}
}

// A panic in one source marks its remaining links not run; the other source finishes.
func TestPanickingSourceDoesNotStopOthers(t *testing.T) {
	bad := testPair("AFF1", "BAD", "levanta", 3)
	good := testPair("AFF1", "GOOD", "archer", 3)
	create := func(_ context.Context, _ *pacer, p *pair, _ string) (linkOutcome, error) {
		if p.ASIN == "BAD" {
			panic("boom")
		}
		return outcomeCreated, nil
	}
	var wg sync.WaitGroup
	for _, p := range []*pair{bad, good} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runSource(context.Background(), p.Campaign.Source, []*pair{p}, 10, create, func(error) {}, nil, nil, nil)
		}()
	}
	wg.Wait()
	if bad.NotRun != 3 || !strings.Contains(bad.Reason, "source panicked: boom") {
		t.Errorf("BAD: not_run=%d reason=%q, want 3 and a panic reason", bad.NotRun, bad.Reason)
	}
	if good.Created != 3 {
		t.Errorf("GOOD created=%d, want 3", good.Created)
	}
}

func TestSourceMaxConsecutiveFailuresConfig(t *testing.T) {
	setBaseEnv(t)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SourceMaxConsecutiveFailures != 10 {
		t.Errorf("default = %d, want 10", cfg.SourceMaxConsecutiveFailures)
	}
	t.Setenv("SOURCE_MAX_CONSECUTIVE_FAILURES", "-1")
	if _, err := loadConfig(); err == nil {
		t.Error("a negative SOURCE_MAX_CONSECUTIVE_FAILURES must error")
	}
}
