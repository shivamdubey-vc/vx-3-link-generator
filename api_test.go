package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// A fake backend: proxy-login mints t1 then t2; generate-link answers per ASIN.
func TestCreateLinkFlow(t *testing.T) {
	saved := retryBackoff
	retryBackoff = []time.Duration{time.Millisecond}
	defer func() { retryBackoff = saved }()

	var mu sync.Mutex
	mints := 0
	calls := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/proxy-login":
			if r.Header.Get("Authorization") != "Bearer admin" {
				w.WriteHeader(401)
				return
			}
			mints++
			json.NewEncoder(w).Encode(map[string]string{"token": map[int]string{1: "t1", 2: "t2"}[mints]})
		case "/generate-link":
			var req linkRequest
			json.NewDecoder(r.Body).Decode(&req)
			if req.LinkType != "system" || r.URL.Query().Get("geo_id") != "US" {
				w.WriteHeader(400)
				return
			}
			calls[req.ASIN]++
			tok := r.Header.Get("Authorization")
			switch req.ASIN {
			case "EXPIRED": // t1 expired -> 401, then busy once, then OK
				if tok == "Bearer t1" {
					w.WriteHeader(401)
				} else if calls[req.ASIN] == 2 {
					w.WriteHeader(503)
				} else {
					w.WriteHeader(200)
				}
			case "DUP":
				w.WriteHeader(409)
			case "GONE":
				w.WriteHeader(404)
				w.Write([]byte(`{"error":"Product is unavailable"}`))
			}
		}
	}))
	defer srv.Close()

	api := &APIClient{base: srv.URL, adminToken: "admin", geoID: "US", maxRetries: 1, http: srv.Client()}
	ts := newTokenStore(api, map[string]userRow{"AFF1": {UserID: "u1"}})
	p := newPacer(0)
	ctx := context.Background()
	req := func(asin string) linkRequest {
		return linkRequest{ASIN: asin, LinkName: "n_001", AffiliateID: "AFF1", Geo: "US", LinkType: "system"}
	}

	if out, err := api.createLink(ctx, ts, p, req("EXPIRED")); err != nil || out != outcomeCreated {
		t.Fatalf("EXPIRED: out=%v err=%v", out, err)
	}
	if mints != 2 {
		t.Errorf("want one re-mint after 401, mints=%d", mints)
	}
	if out, err := api.createLink(ctx, ts, p, req("DUP")); err != nil || out != outcomeDuplicate {
		t.Fatalf("DUP: out=%v err=%v", out, err)
	}
	var pe *pairError
	if _, err := api.createLink(ctx, ts, p, req("GONE")); !errors.As(err, &pe) {
		t.Fatalf("GONE: want pairError, got %v", err)
	}

	// A rejected admin token is fatal.
	bad := &APIClient{base: srv.URL, adminToken: "nope", geoID: "US", maxRetries: 1, http: srv.Client()}
	ts2 := newTokenStore(bad, map[string]userRow{"AFF1": {UserID: "u1"}})
	if _, err := bad.createLink(ctx, ts2, p, req("DUP")); !errors.Is(err, errAdminAuth) {
		t.Fatalf("bad admin: want errAdminAuth, got %v", err)
	}
}

func TestPacerSpacesCalls(t *testing.T) {
	p := newPacer(30 * time.Millisecond)
	start := time.Now()
	for i := 0; i < 3; i++ {
		if err := p.wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d < 60*time.Millisecond {
		t.Errorf("3 calls at 30ms spacing took %v, want >= 60ms", d)
	}
}
