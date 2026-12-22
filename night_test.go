package main

import (
	"context"
	"testing"
	"time"
)

// ist builds a time on the IST clock.
func ist(h, m int) time.Time { return time.Date(2026, 12, 22, h, m, 0, 0, istZone) }

func TestInNight(t *testing.T) {
	wrap := []struct {
		h, m int
		want bool
	}{
		{22, 59, false}, {23, 0, true}, {0, 0, true}, {3, 0, true}, {6, 59, true}, {7, 0, false}, {12, 0, false},
	}
	for _, tc := range wrap {
		if got := inNight(ist(tc.h, tc.m), 23*60, 7*60); got != tc.want {
			t.Errorf("23:00-07:00 at %02d:%02d: got %v", tc.h, tc.m, got)
		}
	}
	// A UTC time is judged on the IST clock: 17:30 UTC = 23:00 IST.
	if !inNight(time.Date(2026, 12, 22, 17, 30, 0, 0, time.UTC), 23*60, 7*60) {
		t.Error("17:30 UTC must be night (23:00 IST)")
	}
	plain := []struct {
		h    int
		want bool
	}{{0, false}, {1, true}, {4, true}, {5, false}}
	for _, tc := range plain {
		if got := inNight(ist(tc.h, 0), 60, 5*60); got != tc.want {
			t.Errorf("01:00-05:00 at %02d:00: got %v", tc.h, got)
		}
	}
	if inNight(ist(3, 0), 120, 120) {
		t.Error("start == end is an empty window")
	}
}

func TestIntervalForDayAndNight(t *testing.T) {
	t.Setenv("WAYWARD_INTERVAL_MS", "")
	t.Setenv("ARCHER_INTERVAL_MS", "900")
	cfg := &Config{RateMultiplier: 5, NightMultiplier: 2, NightStart: 23 * 60, NightEnd: 7 * 60, DirectInterval: time.Second}

	s, err := cfg.intervalFor("wayward")
	if err != nil {
		t.Fatal(err)
	}
	if d, night := s.at(ist(12, 0)); night || d != atRate(3) {
		t.Errorf("wayward day: got %v night=%v, want %v", d, night, atRate(3))
	}
	want := computeInterval("wayward", 2, 0) // backend 3/s, ×2 = ~667ms
	if d, night := s.at(ist(2, 0)); !night || d != want {
		t.Errorf("wayward night: got %v night=%v, want %v", d, night, want)
	}

	for _, src := range []string{"archer", "direct"} {
		s, _ := cfg.intervalFor(src)
		d1, _ := s.at(ist(12, 0))
		d2, _ := s.at(ist(2, 0))
		if d1 != d2 {
			t.Errorf("%s must be constant day and night: %v vs %v", src, d1, d2)
		}
	}
}

func TestPacerSwitchesAtBoundary(t *testing.T) {
	clock := ist(22, 59)
	p := newSchedPacer("wayward", intervalSched{Day: 5 * time.Second, Night: 2 * time.Second, NightStart: 23 * 60, NightEnd: 7 * 60})
	p.now = func() time.Time { return clock }
	ctx := context.Background()

	if err := p.wait(ctx); err != nil { // 22:59 -> day pause
		t.Fatal(err)
	}
	if got := p.next.Sub(clock); got != 5*time.Second {
		t.Errorf("day pause: got %v", got)
	}
	clock = ist(23, 0) // past next: no sleep
	if err := p.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if got := p.next.Sub(clock); got != 2*time.Second || !p.night {
		t.Errorf("night pause: got %v night=%v", got, p.night)
	}
	clock = ist(7, 0).Add(24 * time.Hour)
	if err := p.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if got := p.next.Sub(clock); got != 5*time.Second || p.night {
		t.Errorf("back to day: got %v night=%v", got, p.night)
	}
}

func TestNightConfig(t *testing.T) {
	for k, v := range map[string]string{
		"DB_HOST": "h", "DB_PORT": "5432", "DB_USER": "u", "DB_PASS": "p", "DB_NAME": "d", "DB_TABLE_PREFIX": "dev_az_",
		"API_BASE_URL": "http://x", "ADMIN_API_TOKEN": "t",
		"NIGHT_RATE_MULTIPLIER": "", "NIGHT_START": "", "NIGHT_END": "",
	} {
		t.Setenv(k, v)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NightMultiplier != 2 || cfg.NightStart != 23*60 || cfg.NightEnd != 7*60 {
		t.Errorf("defaults: got %g %d %d", cfg.NightMultiplier, cfg.NightStart, cfg.NightEnd)
	}

	t.Setenv("NIGHT_START", "25:00")
	if _, err := loadConfig(); err == nil {
		t.Error("bad NIGHT_START must error")
	}
	t.Setenv("NIGHT_START", "23:00")
	t.Setenv("NIGHT_RATE_MULTIPLIER", "-1")
	if _, err := loadConfig(); err == nil {
		t.Error("negative NIGHT_RATE_MULTIPLIER must error")
	}
}
