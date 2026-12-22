package main

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestPairStatus(t *testing.T) {
	cases := []struct {
		name string
		p    pair
		want string
	}{
		{"skipped", pair{Wanted: 3, Skip: "ASIN is hidden"}, statusSkipped},
		{"all created", pair{Wanted: 3, Created: 3}, statusDone},
		{"all existed", pair{Wanted: 3, Existing: 3}, statusDone},
		{"mix incl. 409", pair{Wanted: 3, Existing: 1, Created: 1, Dup: 1}, statusDone},
		{"some failed", pair{Wanted: 3, Created: 2, Failed: 1}, statusPartial},
		{"some not run", pair{Wanted: 3, Created: 1, NotRun: 2}, statusPartial},
		{"none created, failed", pair{Wanted: 3, Failed: 3}, statusFailed},
		{"none created, failed + not run", pair{Wanted: 3, Failed: 1, NotRun: 2}, statusFailed},
		{"none ran", pair{Wanted: 3, Existing: 1, NotRun: 2}, statusNotRun},
	}
	for _, c := range cases {
		if got := pairStatus(&c.p); got != c.want {
			t.Errorf("%s: status = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestSkipFinished(t *testing.T) {
	pairs := []pairUnits{
		{pairKey: pairKey{"AFF1", "A"}, Status: statusDone, LinksWanted: 288},
		{pairKey: pairKey{"AFF1", "B"}, Status: statusDone, LinksWanted: 2}, // done for a smaller LINK_COUNT
		{pairKey: pairKey{"AFF1", "C"}, Status: statusPartial, LinksWanted: 288},
		{pairKey: pairKey{"AFF1", "D"}, Status: statusFailed, LinksWanted: 288},
		{pairKey: pairKey{"AFF1", "E"}, Status: statusPending},
		{pairKey: pairKey{"AFF1", "F"}}, // freshly computed (dry run)
	}
	todo, done := skipFinished(pairs, 288)
	if done != 1 {
		t.Errorf("done = %d, want 1", done)
	}
	var got []string
	for _, p := range todo {
		got = append(got, p.ASIN)
	}
	if strings.Join(got, ",") != "B,C,D,E,F" {
		t.Errorf("todo = %v, want B,C,D,E,F", got)
	}
}

// Every pair whose links all ran is reported once by execute; a pair left by the
// source breaker is not (finishAll records it after the run).
func TestExecuteReportsFinishedPairsOnce(t *testing.T) {
	fastRetries(t)
	fb := &fakeBackend{linkStatus: func(asin, _ string, _ int) int {
		switch asin {
		case "LV":
			return http.StatusServiceUnavailable
		case "GONE":
			return http.StatusNotFound
		}
		return http.StatusOK
	}}
	srv := newFakeBackend(t, fb)
	lv := testPair("AFF1", "LV", "levanta", 5)    // breaker stops it after 2
	ok := testPair("AFF1", "OK", "archer", 3)     // completes
	gone := testPair("AFF1", "GONE", "archer", 3) // dropped on the 404
	users := map[string]userRow{"AFF1": {UserID: "u1"}}

	var mu sync.Mutex
	seen := map[string]int{}
	onFinished := func(p *pair) {
		mu.Lock()
		seen[p.ASIN]++
		mu.Unlock()
	}
	if err := execute(context.Background(), testConfig(srv.URL, 2), nil, []*pair{lv, ok, gone}, users, onFinished); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if seen["OK"] != 1 || seen["GONE"] != 1 || seen["LV"] != 0 {
		t.Errorf("finished = %v, want OK:1 GONE:1 LV:0", seen)
	}
	if pairStatus(ok) != statusDone || pairStatus(gone) != statusFailed || pairStatus(lv) != statusFailed {
		t.Errorf("statuses ok=%s gone=%s lv=%s", pairStatus(ok), pairStatus(gone), pairStatus(lv))
	}
	if lv.NotRun != 3 {
		t.Errorf("lv not_run = %d, want 3", lv.NotRun)
	}
}

// A nil progress (dry run, or no writer) is a no-op.
func TestNilProgressIsNoop(t *testing.T) {
	var pr *progress
	p := testPair("AFF1", "A", "archer", 1)
	pr.finish(p)
	pr.finishAll([]*pair{p})
	if p.recorded {
		t.Error("nil progress marked the pair recorded")
	}
}

func TestProgressSQLShape(t *testing.T) {
	up := recordPairProgressSQL("dev_az_eligible_affiliate_asin")
	for _, want := range []string{"attempts = attempts + 1", "updated_at = NOW()",
		"WHERE week_start = $1 AND geo_id = $2 AND asin = $3 AND affiliate_id = $4"} {
		if !strings.Contains(up, want) {
			t.Errorf("progress UPDATE lacks %q", want)
		}
	}
	ins := upsertAffiliatesInsertSQL("dev_az_eligible_affiliate_asin")
	if !strings.Contains(ins, "ON CONFLICT (week_start, geo_id, asin, affiliate_id)") {
		t.Error("recompute insert is not an upsert")
	}
	// The upsert must not reset progress columns.
	set := ins[strings.Index(ins, "DO UPDATE SET"):]
	for _, col := range []string{"status", "links_", "attempts", "last_error"} {
		if strings.Contains(set, col) {
			t.Errorf("recompute upsert overwrites %s", col)
		}
	}
	del := upsertAffiliatesDeleteSQL("dev_az_eligible_affiliate_asin")
	if !strings.Contains(del, "e.week_start = $1 AND e.geo_id = $2") || !strings.Contains(del, "NOT EXISTS") {
		t.Errorf("recompute delete is not scoped to the dropped pairs of the week: %s", del)
	}
}
