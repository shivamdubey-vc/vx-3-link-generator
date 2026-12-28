package main

import (
	"database/sql"
	"encoding/base64"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// atRate is the interval for a backend rate (req/s) slowed 5x.
func atRate(r float64) time.Duration { return time.Duration(float64(time.Second) / r * 5) }

func TestComputeInterval(t *testing.T) {
	cases := []struct {
		source string
		want   time.Duration
	}{
		{"levanta", atRate(12)}, // ~417ms
		{"archer", time.Second},
		{"partnerboost", time.Second},
		{"wayward", atRate(3)},
		{"maverickx", atRate(3)},
		{"artemis", atRate(0.3)}, // ~16.7s
		{"impact", 20 * time.Second},
		{"direct", 1500 * time.Millisecond}, // DIRECT_INTERVAL_MS, not multiplied
		{"unknown", time.Second},            // backend default 5/s × 5
	}
	for _, tc := range cases {
		if got := computeInterval(tc.source, 5, 1500*time.Millisecond); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.source, got, tc.want)
		}
	}
	// The multiplier scales linearly: backend 1000ms -> 5000ms at ×5.
	if got := computeInterval("archer", 25, time.Second); got != 5*time.Second {
		t.Errorf("archer ×25: got %v, want 5s", got)
	}
}

func TestIntervalOverride(t *testing.T) {
	t.Setenv("LEVANTA_INTERVAL_MS", "2500")
	t.Setenv("DIRECT_INTERVAL_MS", "") // direct never reads <SOURCE>_INTERVAL_MS
	cfg := &Config{RateMultiplier: 5, DirectInterval: 700 * time.Millisecond}
	if got, _ := cfg.intervalFor("levanta"); got != constSched(2500*time.Millisecond) {
		t.Errorf("levanta override: got %v", got)
	}
	if got, _ := cfg.intervalFor("direct"); got.Day != 700*time.Millisecond || got.Night != 700*time.Millisecond {
		t.Errorf("direct: got %v", got)
	}
	t.Setenv("ARCHER_INTERVAL_MS", "abc")
	if _, err := cfg.intervalFor("archer"); err == nil {
		t.Error("bad override must error")
	}
}

func TestSourceKey(t *testing.T) {
	for in, want := range map[string]string{
		"Archers": "archer", "ArtemisAds": "artemis", " Partner Boost ": "partnerboost",
		"Levanta": "levanta", "Direct": "direct",
	} {
		if got := sourceKey(in); got != want {
			t.Errorf("sourceKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEffectiveSource(t *testing.T) {
	chain := func(name string, ok bool) func() (string, bool) {
		return func() (string, bool) { return name, ok }
	}
	cases := []struct {
		label     string
		chainName string
		chainOK   bool
		want      string
	}{
		{"Levanta", "", false, "levanta"},             // no chain
		{"Levanta", "Wayward", true, "wayward"},       // re-routed
		{"Levanta", "Levanta", true, "levanta"},       // same
		{"Wayward", "SomethingElse", true, "wayward"}, // chain not verified
		{"Direct", "Levanta", true, "direct"},         // direct keeps its label
		{"Impact", "Wayward", true, "impact"},         // impact keeps its label
		{"Archers", "ArtemisAds", true, "artemis"},    // normalised keys
	}
	for _, tc := range cases {
		if got := effectiveSource(tc.label, chain(tc.chainName, tc.chainOK)); got != tc.want {
			t.Errorf("%s via %s: got %q, want %q", tc.label, tc.chainName, got, tc.want)
		}
	}
}

func TestLinkNames(t *testing.T) {
	if got := linkName("AFF125984", "B0006VP84Q", 1, 288, "20261222"); got != "AFF125984_B0006VP84Q_L001_20261222" {
		t.Errorf("linkName = %q", got)
	}
	if got := linkName("AFF1", "A", 288, 288, "20261222"); got != "AFF1_A_L288_20261222" {
		t.Errorf("last slot = %q", got)
	}
	if got := linkName("AFF1", "A", 1, 1200, "20261222"); got != "AFF1_A_L0001_20261222" {
		t.Errorf("width follows count: got %q", got)
	}
	if !linkNameRe.MatchString(linkName("AFF125984", "B0006VP84Q", 1, 288, "20261222")) {
		t.Error("a normal name must pass the backend's name rule")
	}

	// Slots stored in this week (date >= the week's Monday) are kept; only missing
	// slots are created, with today's date. Links from earlier weeks do not count. The backend's "<AFF>_API_" prefix and bare names both count;
	// old-format names and other pairs' names do not.
	stored := []string{
		"AFF1_API_AFF1_A_L001_20261221", // this week (Monday), backend form
		"AFF1_A_L003_20261223",          // this week, a later day, bare
		"AFF1_API_AFF1_A_L002_20261215", // last week: does not count
		"AFF1_A_L004_2026122",           // malformed date: does not count
		"AFF1_API_auto_002",             // old format: not a slot
		"AFF1_API_AFF1_B_L004_20261201", // another ASIN
		"AFF1_API_AFF2_A_L005_20261201", // another affiliate
		"aff1_a_l0006_20261222",         // case and wider padding still match slot 6
	}
	got := missingLinkNames("AFF1", "A", 6, "20261222", "20261221", stored)
	want := []string{"AFF1_A_L002_20261222", "AFF1_A_L004_20261222", "AFF1_A_L005_20261222"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("missingLinkNames = %v, want %v", got, want)
	}
}

func TestAsinBlockReason(t *testing.T) {
	pub := userRow{UserID: "u1", Role: "publisher"}
	catalog := map[string]asinRow{
		"OK":     {Status: "active", AccessType: "public"},
		"OOS":    {Status: "out_of_stock", AccessType: "public"},
		"EXP":    {Status: "expired", AccessType: "public"},
		"HIDDEN": {Status: "active", AccessType: "public", Visible: sql.NullBool{Valid: true, Bool: false}},
		"PRIV":   {Status: "active", AccessType: "private"},
		"PRIVOK": {Status: "active", AccessType: "private"},
	}
	grants := map[string]bool{"PRIVOK|u1": true}
	cases := map[string]bool{"OK": false, "OOS": false, "EXP": true, "HIDDEN": true, "PRIV": true, "PRIVOK": false, "MISSING": true}
	for asin, blocked := range cases {
		if got := asinBlockReason(catalog, grants, asin, pub) != ""; got != blocked {
			t.Errorf("%s: blocked=%v, want %v", asin, got, blocked)
		}
	}
}

func TestJWTExpiry(t *testing.T) {
	exp := time.Now().Add(48 * time.Hour).Unix()
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d,"sub":"service-account"}`, exp)))
	got, err := jwtExpiry("hdr." + payload + ".sig")
	if err != nil || got.Unix() != exp {
		t.Fatalf("jwtExpiry = %v, %v; want %d", got, err, exp)
	}
	if _, err := jwtExpiry("not-a-jwt"); err == nil {
		t.Error("malformed token must error")
	}
}

func TestSplitList(t *testing.T) {
	got := splitList(" b0a , B0A,,b0b ", true)
	if !reflect.DeepEqual(got, []string{"B0A", "B0B"}) {
		t.Errorf("splitList = %v", got)
	}
}

func TestWriteFailuresCSV(t *testing.T) {
	start := time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC)
	camp := campaignPick{CampaignID: 42, Source: "levanta"}
	pairs := []*pair{
		{Affiliate: "AFF1", ASIN: "B0SKIP", Wanted: 5, Skip: "ASIN is hidden"},
		{Affiliate: "AFF1", ASIN: "B0FAIL", Wanted: 5, Campaign: camp, Failed: 5, Reason: "HTTP 400: bad asin"},
		{Affiliate: "AFF1", ASIN: "B0PART", Wanted: 5, Campaign: camp, Created: 3, Failed: 2, Reason: "gave up after 4 attempts: HTTP 503: x"},
		{Affiliate: "AFF1", ASIN: "B0STOP", Wanted: 5, Campaign: camp, NotRun: 5, Reason: "run cancelled"},
		{Affiliate: "AFF1", ASIN: "B0OK", Wanted: 5, Campaign: camp, Created: 4, Dup: 1},
	}
	dir := t.TempDir()
	path, n, err := writeFailuresCSV(dir, pairs, start)
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 || filepath.Base(path) != "failed_20261221-020000.csv" {
		t.Fatalf("got path=%q rows=%d, want failed_20261221-020000.csv rows=4", path, n)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	recs, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(recs[0], failureHeader) {
		t.Errorf("header = %v", recs[0])
	}
	want := map[string][2]string{ // asin -> status, reason
		"B0SKIP": {"skipped", "ASIN is hidden"},
		"B0FAIL": {"failed", "HTTP 400: bad asin"},
		"B0PART": {"partial", "gave up after 4 attempts: HTTP 503: x"},
		"B0STOP": {"not_run", "run cancelled"},
	}
	for _, r := range recs[1:] {
		w, ok := want[r[1]]
		if !ok {
			t.Errorf("unexpected row %v", r)
			continue
		}
		if r[4] != w[0] || r[11] != w[1] {
			t.Errorf("%s: status=%q reason=%q, want %q %q", r[1], r[4], r[11], w[0], w[1])
		}
	}
	if recs[1][2] != "" || recs[2][2] != "42" {
		t.Errorf("campaign_id: skipped=%q failed=%q", recs[1][2], recs[2][2])
	}

	// Nothing failed: no file at all.
	empty := t.TempDir()
	if path, n, err := writeFailuresCSV(empty, pairs[4:], start); err != nil || n != 0 || path != "" {
		t.Errorf("all ok: path=%q rows=%d err=%v", path, n, err)
	}
	if entries, _ := os.ReadDir(empty); len(entries) != 0 {
		t.Errorf("all ok wrote %d files", len(entries))
	}
}
