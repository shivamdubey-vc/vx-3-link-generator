package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

const authFailBody = `{"error":"Link generation service authentication failed. Please try again later."}`

func TestVendorAuthFailed(t *testing.T) {
	cases := []struct {
		status int
		msg    string
		want   bool
	}{
		{500, "Link generation service authentication failed. Please try again later.", true},
		{503, "Link generation service authentication failed. Please try again later.", true},
		{429, "Too many authentication attempts", true},
		{400, "Too many authentication attempts", false}, // not a 5xx/429
		{500, "boom", false},
	}
	for _, tc := range cases {
		if got := vendorAuthFailed(tc.status, tc.msg); got != tc.want {
			t.Errorf("vendorAuthFailed(%d, %q) = %v, want %v", tc.status, tc.msg, got, tc.want)
		}
	}
}

// A vendor-auth 500 is not retried: one call, then sourceError.
func TestVendorAuthFailureIsNotRetried(t *testing.T) {
	fastRetries(t)
	fb := &fakeBackend{
		linkStatus: func(string, string, int) int { return http.StatusInternalServerError },
		linkBody:   func(string) string { return authFailBody },
	}
	srv := newFakeBackend(t, fb)
	cfg := testConfig(srv.URL, 0)
	cfg.MaxRetries = 3
	p := testPair("AFF1", "A", "archer", 1)
	if err := execute(context.Background(), cfg, nil, []*pair{p}, map[string]userRow{"AFF1": {UserID: "u1"}}, nil); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if n := fb.linkCalls["A|"+nm("AFF1", "A", 1, 1)]; n != 1 {
		t.Errorf("attempts = %d, want 1 (no retry on vendor auth failure)", n)
	}
	if p.Failed != 0 || p.NotRun != 1 {
		t.Errorf("failed=%d not_run=%d, want 0/1", p.Failed, p.NotRun)
	}
}

// The source stops on its first vendor-auth failure; its links are all not_run
// and another source keeps creating.
func TestVendorAuthFailureStopsOnlyThatSource(t *testing.T) {
	fastRetries(t)
	fb := &fakeBackend{
		linkStatus: func(asin, _ string, _ int) int {
			if strings.HasPrefix(asin, "AR") {
				return http.StatusInternalServerError
			}
			return http.StatusOK
		},
		linkBody: func(asin string) string {
			if strings.HasPrefix(asin, "AR") {
				return authFailBody
			}
			return `{}`
		},
	}
	srv := newFakeBackend(t, fb)
	ar1 := testPair("AFF1", "AR1", "archer", 5)
	ar2 := testPair("AFF2", "AR2", "archer", 5)
	lv := testPair("AFF1", "LV", "levanta", 5)
	users := map[string]userRow{"AFF1": {UserID: "u1"}, "AFF2": {UserID: "u2"}}

	if err := execute(context.Background(), testConfig(srv.URL, 10), nil, []*pair{ar1, ar2, lv}, users, nil); err != nil {
		t.Fatalf("execute: %v", err)
	}
	calls := 0
	for k, n := range fb.linkCalls {
		if strings.HasPrefix(k, "AR") {
			calls += n
		}
	}
	if calls != 1 {
		t.Errorf("archer calls = %d, want 1", calls)
	}
	for _, p := range []*pair{ar1, ar2} {
		if p.Failed != 0 || p.Created != 0 || p.NotRun != 5 {
			t.Errorf("%s: failed=%d created=%d not_run=%d, want 0/0/5", p.ASIN, p.Failed, p.Created, p.NotRun)
		}
		if !strings.Contains(p.Reason, "vendor auth failed") {
			t.Errorf("%s reason = %q", p.ASIN, p.Reason)
		}
		if got := pairStatus(p); got != statusNotRun {
			t.Errorf("%s status = %s, want %s", p.ASIN, got, statusNotRun)
		}
	}
	if lv.Created != 5 {
		t.Errorf("levanta created = %d, want 5", lv.Created)
	}
}
