package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func indexOf(seq []string, s string) int {
	for i, v := range seq {
		if v == s {
			return i
		}
	}
	return -1
}

func lastIndexOf(seq []string, prefix string) int {
	last := -1
	for i, v := range seq {
		if strings.HasPrefix(v, prefix) {
			last = i
		}
	}
	return last
}

// Inside one source the smaller affiliate is finished before the bigger one
// starts, and the bigger one is logged in only after that.
func TestSourceFinishesOneAffiliateBeforeTheNext(t *testing.T) {
	fb := &fakeBackend{}
	srv := newFakeBackend(t, fb)
	big1 := testPair("AFFB", "A1", "levanta", 3)
	big2 := testPair("AFFB", "A2", "levanta", 3)
	small := testPair("AFFS", "A1", "levanta", 2)
	users := map[string]userRow{"AFFB": {UserID: "uB"}, "AFFS": {UserID: "uS"}}

	// Listed big-first to prove execute reorders them.
	if err := execute(context.Background(), testConfig(srv.URL, 10), nil, []*pair{big1, big2, small}, users, nil); err != nil {
		t.Fatalf("execute: %v", err)
	}
	seq := fb.seq
	if got := lastIndexOf(seq, "link:AFFS|"); got < 0 || got > indexOf(seq, "login:uB") {
		t.Fatalf("AFFS's last link (%d) must come before AFFB's login: %v", got, seq)
	}
	if indexOf(seq, "login:uS") != 0 {
		t.Errorf("first call must be AFFS's login: %v", seq)
	}
	// AFFB's pairs run one after another, not interleaved.
	if lastIndexOf(seq, "link:AFFB|A1") > indexOf(seq, "link:AFFB|A2") {
		t.Errorf("AFFB/A1 must finish before AFFB/A2 starts: %v", seq)
	}
	for _, p := range []*pair{big1, big2, small} {
		if len(p.todo) != 0 || p.Created != p.Wanted {
			t.Errorf("%s/%s created=%d want %d", p.Affiliate, p.ASIN, p.Created, p.Wanted)
		}
	}
}

// An affiliate with pairs in two sources is logged in once, and its token is
// forgotten only after both sources are done with it.
func TestAffiliateLoggedInOnceAcrossSources(t *testing.T) {
	fb := &fakeBackend{}
	srv := newFakeBackend(t, fb)
	lv := testPair("AFF1", "LV", "levanta", 4)
	ar := testPair("AFF1", "AR", "archer", 2)
	users := map[string]userRow{"AFF1": {UserID: "u1"}}

	if err := execute(context.Background(), testConfig(srv.URL, 10), nil, []*pair{lv, ar}, users, nil); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if fb.logins["u1"] != 1 {
		t.Errorf("logins = %d, want 1", fb.logins["u1"])
	}

	var forgot []string
	tr := newAffTracker(map[string][]*pair{"levanta": {lv}, "archer": {ar}}, func(a string) { forgot = append(forgot, a) })
	tr.release("AFF1")
	if len(forgot) != 0 {
		t.Fatalf("forgotten after one of two sources: %v", forgot)
	}
	tr.release("AFF1")
	tr.release("AFF1") // extra release is ignored
	if len(forgot) != 1 || forgot[0] != "AFF1" {
		t.Errorf("forgot = %v, want [AFF1] once", forgot)
	}
}

// A source stopped on affiliate A marks B's pairs in that source not run, and
// still releases both affiliates.
func TestStoppedSourceReleasesLaterAffiliates(t *testing.T) {
	a := testPair("AFFA", "X", "archer", 2)
	b := testPair("AFFB", "Y", "archer", 3)
	create := func(_ context.Context, _ *pacer, p *pair, _ string) (linkOutcome, error) {
		return 0, &sourceError{"vendor auth failed: 503 Link generation service authentication failed"}
	}
	var forgot []string
	list := []*pair{a, b}
	tr := newAffTracker(map[string][]*pair{"archer": list}, func(x string) { forgot = append(forgot, x) })
	runSource(context.Background(), "archer", list, 10, create, func(error) {}, nil, nil, tr)

	if b.NotRun != 3 || !strings.Contains(b.Reason, "source stopped") {
		t.Errorf("B: not_run=%d reason=%q, want 3 and a source-stop reason", b.NotRun, b.Reason)
	}
	if len(forgot) != 2 {
		t.Errorf("forgot = %v, want both affiliates released", forgot)
	}
}

// forget keeps a refused proxy-login cached: the affiliate is not tried again.
func TestForgetKeepsRefusedLogin(t *testing.T) {
	fb := &fakeBackend{loginStatus: map[string]int{"u1": http.StatusForbidden}}
	srv := newFakeBackend(t, fb)
	ts := newTokenStore(newAPIClient(testConfig(srv.URL, 10)), map[string]userRow{"AFF1": {UserID: "u1"}})
	ctx := context.Background()
	if _, err := ts.get(ctx, "AFF1", false, ""); err == nil {
		t.Fatal("want a refused login")
	}
	ts.forget("AFF1")
	if _, err := ts.get(ctx, "AFF1", false, ""); err == nil {
		t.Fatal("want the cached refusal")
	}
	if fb.logins["u1"] != 1 {
		t.Errorf("logins = %d, want 1", fb.logins["u1"])
	}
}

// forget drops a good token, so the next use mints a fresh one.
func TestForgetDropsToken(t *testing.T) {
	fb := &fakeBackend{}
	srv := newFakeBackend(t, fb)
	ts := newTokenStore(newAPIClient(testConfig(srv.URL, 10)), map[string]userRow{"AFF1": {UserID: "u1"}})
	ctx := context.Background()
	ts.get(ctx, "AFF1", false, "")
	ts.get(ctx, "AFF1", false, "")
	ts.forget("AFF1")
	ts.get(ctx, "AFF1", false, "")
	if fb.logins["u1"] != 2 {
		t.Errorf("logins = %d, want 2", fb.logins["u1"])
	}
}
