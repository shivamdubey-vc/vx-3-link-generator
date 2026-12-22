package main

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func day(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestWeekStart(t *testing.T) {
	// 2026-12-21 is a Monday.
	for in, want := range map[string]string{
		"2026-12-21": "2026-12-21", // Monday stays
		"2026-12-22": "2026-12-21", // Tuesday
		"2026-12-27": "2026-12-21", // Sunday belongs to the week that started Monday
		"2026-12-28": "2026-12-28", // next Monday
		"2027-01-01": "2026-12-28", // across a year boundary
	} {
		if got := weekStart(day(in)).Format("2006-01-02"); got != want {
			t.Errorf("weekStart(%s) = %s, want %s", in, got, want)
		}
	}
	// A late-evening time in a zone ahead of UTC is still judged in UTC.
	ist := time.FixedZone("IST", 5*3600+1800)
	if got := weekStart(time.Date(2026, 12, 21, 3, 0, 0, 0, ist)).Format("2006-01-02"); got != "2026-12-14" {
		t.Errorf("Mon 03:00 IST is Sun in UTC: got %s, want 2026-12-14", got)
	}
}

func TestParseAsOf(t *testing.T) {
	now := day("2026-12-23")
	if got, _ := parseAsOf("", now); got.Format("2006-01-02") != "2026-12-21" {
		t.Errorf("default: got %s", got.Format("2006-01-02"))
	}
	if got, _ := parseAsOf("2026-11-05", now); got.Format("2006-01-02") != "2026-11-02" {
		t.Errorf("snap to Monday: got %s", got.Format("2006-01-02"))
	}
	if _, err := parseAsOf("21-12-2026", now); err == nil {
		t.Error("bad date must error")
	}
}

// The rule: an ASIN needs MORE THAN the minimum, an affiliate AT LEAST the minimum.
func TestEligibilitySQLThresholds(t *testing.T) {
	a := eligibleASINSQL("dev_az_attribution_reports_static_1")
	for _, want := range []string{"HAVING SUM(units_sold) > $4", "date >= $2::date AND date < $3::date", "UPPER(geo_id) = $1", "FROM dev_az_attribution_reports_static_1"} {
		if !strings.Contains(a, want) {
			t.Errorf("asin SQL missing %q", want)
		}
	}
	if strings.Contains(a, ">= $4") {
		t.Error("asin threshold must be strictly greater than")
	}
	f := eligibleAffiliateSQL("dev_az_attribution_reports_static_2")
	for _, want := range []string{"HAVING SUM(units_sold) >= $3", "asin = ANY($1)", "UPPER(geo_id) = $2", "NOT (BTRIM(affiliate_id) = ANY($4))"} {
		if !strings.Contains(f, want) {
			t.Errorf("affiliate SQL missing %q", want)
		}
	}
	// The affiliate is grouped on its trimmed value, so "AFF1" and "AFF1 " are one
	// row (one primary key in eligible_affiliate_asin, units summed together).
	if !strings.Contains(f, "GROUP BY asin, BTRIM(affiliate_id)") || !strings.Contains(f, "SELECT asin, BTRIM(affiliate_id)") {
		t.Error("affiliate SQL must select and group on BTRIM(affiliate_id)")
	}
	// All-time: the affiliate query must carry no date bound.
	if strings.Contains(f, "date") {
		t.Error("affiliate SQL must not be date-bounded (all-time rule)")
	}
}

func TestUniqueSides(t *testing.T) {
	affs, asins := uniqueSides([]pairKey{{"AFF2", "B"}, {"AFF1", "B"}, {"AFF2", "A"}})
	if !reflect.DeepEqual(affs, []string{"AFF2", "AFF1"}) || !reflect.DeepEqual(asins, []string{"B", "A"}) {
		t.Errorf("uniqueSides = %v %v", affs, asins)
	}
}

func setBaseEnv(t *testing.T) {
	for k, v := range map[string]string{
		"DB_HOST": "localhost", "DB_PORT": "5432", "DB_USER": "u", "DB_PASS": "p", "DB_NAME": "d",
		"DB_TABLE_PREFIX": "dev_az_", "API_BASE_URL": "http://x", "ADMIN_API_TOKEN": "t",
		"GEO_ID":              "us",
		"ELIG_MIN_ASIN_UNITS": "", "ELIG_MIN_AFFILIATE_UNITS": "", "ELIG_WINDOW_DAYS": "", "ELIG_EXCLUDE_AFFILIATES": "",
	} {
		t.Setenv(k, v)
	}
}

func TestLoadConfigNeedsNoLists(t *testing.T) {
	setBaseEnv(t)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.MinASINUnits != 50 || cfg.MinAffiliateUnits != 10 || cfg.WindowDays != 90 {
		t.Errorf("defaults = %d/%d/%d, want 50/10/90", cfg.MinASINUnits, cfg.MinAffiliateUnits, cfg.WindowDays)
	}
	if len(cfg.ExcludeAffiliates) != 1 || cfg.ExcludeAffiliates[0] != "AFF109246" {
		t.Errorf("default exclude = %v, want [AFF109246]", cfg.ExcludeAffiliates)
	}
	if got := dropExcluded([]pairUnits{{pairKey: pairKey{"AFF109246", "A"}, Units: 20}, {pairKey: pairKey{"AFF1", "A"}, Units: 12}}, cfg.ExcludeAffiliates); len(got) != 1 || got[0].Affiliate != "AFF1" {
		t.Errorf("dropExcluded = %v", got)
	}
	if cfg.GeoID != "US" {
		t.Errorf("geo = %q", cfg.GeoID)
	}
	t.Setenv("ELIG_WINDOW_DAYS", "0")
	if _, err := loadConfig(); err == nil {
		t.Error("ELIG_WINDOW_DAYS=0 must error")
	}
}

func TestGeoIDDefaultsToUS(t *testing.T) {
	setBaseEnv(t)
	t.Setenv("GEO_ID", "")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.GeoID != "US" {
		t.Errorf("GeoID = %q, want US", cfg.GeoID)
	}
}

func TestProdAlwaysExcludesHouseAffiliate(t *testing.T) {
	setBaseEnv(t)
	t.Setenv("ELIG_EXCLUDE_AFFILIATES", "AFF1")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if !reflect.DeepEqual(cfg.ExcludeAffiliates, []string{"AFF109246", "AFF1"}) {
		t.Errorf("exclude = %v, want [AFF109246 AFF1]", cfg.ExcludeAffiliates)
	}
}
