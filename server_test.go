package main

import (
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testKey = "k3y"

// blockingRun is a runFunc that waits until released or cancelled.
type blockingRun struct {
	started chan runOpts
	release chan runResult
}

func newBlockingRun() *blockingRun {
	return &blockingRun{started: make(chan runOpts, 4), release: make(chan runResult, 4)}
}

func (b *blockingRun) fn(ctx context.Context, _ string, o runOpts) runResult {
	b.started <- o
	select {
	case r := <-b.release:
		return r
	case <-ctx.Done():
		return runResult{Code: 1}
	}
}

func do(t *testing.T, h http.Handler, method, path, key, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set(cronKeyHeader, key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return rec, m
}

// waitState polls /status until state matches.
func waitState(t *testing.T, h http.Handler, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, m := do(t, h, "GET", "/api/v1/links/status", testKey, "")
		if m["state"] == want {
			return m
		}
		if time.Now().After(deadline) {
			t.Fatalf("state = %v, want %s", m["state"], want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestServerAuth(t *testing.T) {
	s := newServer(context.Background(), testKey, newBlockingRun().fn)
	h := s.handler()
	for _, key := range []string{"", "wrong"} {
		for _, ep := range [][2]string{{"POST", "/api/v1/links/run"}, {"GET", "/api/v1/links/status"}, {"POST", "/api/v1/links/stop"}} {
			if rec, _ := do(t, h, ep[0], ep[1], key, ""); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s key=%q: %d, want 401", ep[0], ep[1], key, rec.Code)
			}
		}
	}
	if rec, m := do(t, h, "GET", "/api/v1/health", "", ""); rec.Code != http.StatusOK || m["status"] != "healthy" {
		t.Errorf("health: %d %q", rec.Code, rec.Body.String())
	}
	if rec, m := do(t, h, "GET", "/api/v1/links/status", testKey, ""); rec.Code != http.StatusOK || m["state"] != "idle" {
		t.Errorf("status before any run: %d %v", rec.Code, m)
	}
}

func TestServeRefusesEmptyKey(t *testing.T) {
	t.Setenv("LINKGEN_CRON_KEY", " ")
	if err := serve(context.Background()); err == nil || !strings.Contains(err.Error(), "LINKGEN_CRON_KEY") {
		t.Errorf("serve with empty key: %v", err)
	}
}

func TestServerRunConflictAndDone(t *testing.T) {
	b := newBlockingRun()
	s := newServer(context.Background(), testKey, b.fn)
	h := s.handler()

	rec, m := do(t, h, "POST", "/api/v1/links/run", testKey, "")
	if rec.Code != http.StatusAccepted || m["status"] != "started" || !strings.HasPrefix(m["run_id"].(string), "linkgen-") {
		t.Fatalf("first run: %d %v", rec.Code, m)
	}
	<-b.started
	if rec, m := do(t, h, "POST", "/api/v1/links/run", testKey, ""); rec.Code != http.StatusConflict || m["status"] != "running" {
		t.Errorf("second run: %d %v, want 409 running", rec.Code, m)
	}
	b.release <- runResult{Code: 1, Totals: &totals{Created: 7}}
	m = waitState(t, h, "done")
	res := m["result"].(map[string]any)
	if res["exit_code"].(float64) != 1 || res["totals"].(map[string]any)["created"].(float64) != 7 {
		t.Errorf("result = %v", res)
	}
	// A finished run frees the slot.
	if rec, _ := do(t, h, "POST", "/api/v1/links/run", testKey, ""); rec.Code != http.StatusAccepted {
		t.Errorf("run after done: %d", rec.Code)
	}
	<-b.started
	b.release <- runResult{Code: 2, Error: "config: boom"}
	waitState(t, h, "failed")
}

func TestServerStop(t *testing.T) {
	b := newBlockingRun()
	s := newServer(context.Background(), testKey, b.fn)
	h := s.handler()
	if rec, _ := do(t, h, "POST", "/api/v1/links/stop", testKey, ""); rec.Code != http.StatusConflict {
		t.Errorf("stop when idle: %d, want 409", rec.Code)
	}
	do(t, h, "POST", "/api/v1/links/run", testKey, "")
	<-b.started
	if rec, m := do(t, h, "POST", "/api/v1/links/stop", testKey, ""); rec.Code != http.StatusAccepted || m["status"] != "stopping" {
		t.Errorf("stop: %d %v", rec.Code, m)
	}
	waitState(t, h, "stopped")
}

func TestServerPanicIsFailedRun(t *testing.T) {
	s := newServer(context.Background(), testKey, func(context.Context, string, runOpts) runResult { panic("bad") })
	h := s.handler()
	do(t, h, "POST", "/api/v1/links/run", testKey, "")
	m := waitState(t, h, "failed")
	if !strings.Contains(m["result"].(map[string]any)["error"].(string), "run panicked: bad") {
		t.Errorf("result = %v", m["result"])
	}
}

func TestServerShutdownWaitsForRun(t *testing.T) {
	base, cancel := context.WithCancel(context.Background())
	b := newBlockingRun()
	s := newServer(base, testKey, b.fn)
	h := s.handler()
	do(t, h, "POST", "/api/v1/links/run", testKey, "")
	<-b.started
	cancel()
	done := make(chan struct{})
	go func() { s.shutdownRun(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdownRun did not return")
	}
	waitState(t, h, "stopped")
	if rec, _ := do(t, h, "POST", "/api/v1/links/run", testKey, ""); rec.Code != http.StatusConflict {
		t.Errorf("run after shutdown: %d, want 409", rec.Code)
	}
}

func TestParseRunOpts(t *testing.T) {
	cases := []struct {
		name, url, body string
		want            runOpts
		wantErr         bool
	}{
		{"defaults = CLI", "/run", "", defaultRunOpts(), false},
		{"query", "/run?dry_run=true&create_links=false&as_of=2026-12-22", "",
			runOpts{DryRun: true, RefreshASINs: true, RefreshAffiliates: true, AsOf: "2026-12-22"}, false},
		{"body", "/run", `{"recompute":true,"refresh_asins":false}`,
			runOpts{Recompute: true, RefreshAffiliates: true, CreateLinks: true}, false},
		{"query wins over body", "/run?dry_run=false", `{"dry_run":true}`, defaultRunOpts(), false},
		{"bad bool", "/run?dry_run=maybe", "", runOpts{}, true},
		{"bad date", "/run?as_of=22-12-2026", "", runOpts{}, true},
		{"unknown field", "/run", `{"link_count":2}`, runOpts{}, true},
	}
	for _, c := range cases {
		got, err := parseRunOpts(httptest.NewRequest("POST", c.url, strings.NewReader(c.body)))
		if c.wantErr {
			if err == nil {
				t.Errorf("%s: want error", c.name)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: got %+v err=%v, want %+v", c.name, got, err, c.want)
		}
	}
	if d := defaultRunOpts(); d.DryRun || !d.RefreshASINs || !d.RefreshAffiliates || !d.CreateLinks || d.Recompute {
		t.Errorf("defaultRunOpts = %+v, does not match the CLI flag defaults", d)
	}
}

func TestRunFlagSelectsOneOffRun(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{nil, false},
		{[]string{"--env=/x/.env"}, false},
		{[]string{"--dry-run"}, true},
		{[]string{"--create-links=false"}, true},
		{[]string{"--as-of=2026-12-21"}, true},
		{[]string{"--eligibility"}, true},
	}
	for _, c := range cases {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.String("env", "", "")
		for name := range runFlags {
			if name == "as-of" {
				fs.String(name, "", "")
			} else {
				fs.Bool(name, false, "")
			}
		}
		if err := fs.Parse(c.args); err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		if got := runFlagSet(fs); got != c.want {
			t.Errorf("%v: runFlagSet = %v, want %v", c.args, got, c.want)
		}
	}
}
