package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// backendRatePerSec is vx-3-backend's per-network link-creation limiter
// (internal/ratelimit/registry.go). The generator paces each source at
// (1 / rate) × RATE_MULTIPLIER, i.e. RATE_MULTIPLIER times slower than the backend.
var backendRatePerSec = map[string]float64{
	"levanta":      12,
	"archer":       5,
	"partnerboost": 5,
	"wayward":      3,
	"maverickx":    3,
	"artemis":      0.3,
	"impact":       0.25,
}

// defaultHouseAffiliate is excluded from eligibility unless ELIG_EXCLUDE_AFFILIATES
// names a different list.
const defaultHouseAffiliate = "AFF109246"

// defaultBackendRate is the backend's fallback throttle for an unknown network
// (ratelimit.Get with an unregistered key: 5 req/s).
const defaultBackendRate = 5.0

var (
	identRe    = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	linkNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

type Config struct {
	DBHost, DBPort, DBUser, DBPass, DBName, DBSSLMode string
	Prefix                                            string

	APIBaseURL    string
	AdminAPIToken string
	GeoID         string

	LinkCount int
	SubID     string

	RateMultiplier float64
	// Night window (IST): between NightStart and NightEnd (minutes since IST
	// midnight; the window may wrap past midnight) sources are paced at
	// NightMultiplier instead of RateMultiplier.
	NightMultiplier      float64
	NightStart, NightEnd int
	DirectInterval       time.Duration
	MaxRetries           int
	// SourceMaxConsecutiveFailures stops a source after this many links in a row
	// gave up after their retries (SOURCE_MAX_CONSECUTIVE_FAILURES, default 10;
	// 0 disables). Other sources are unaffected.
	SourceMaxConsecutiveFailures int

	FailuresDir string // where failed_<timestamp>.csv is written

	// Eligibility rule: the pair list comes from the weekly
	// eligible-ASIN / eligible-affiliate tables.
	MinASINUnits      int // an ASIN is eligible with MORE THAN this many units in the window
	MinAffiliateUnits int // an affiliate is eligible with AT LEAST this many units on the ASIN in the window
	WindowDays        int // length of the window (ASIN and affiliate) ending on the week's Monday (exclusive)
	// Affiliates never made eligible (ELIG_EXCLUDE_AFFILIATES). Default: the house
	// affiliate AFF109246, which holds parked cross-source duplicates, not real sales.
	ExcludeAffiliates []string
}

// loadEnvFiles loads .env without overriding variables already set in the
// environment. An explicit --env path must exist; otherwise the binary's own
// folder is tried first (cron runs with a different cwd), then the cwd.
func loadEnvFiles(explicit string) error {
	if explicit != "" {
		return godotenv.Load(explicit)
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), ".env"))
	}
	candidates = append(candidates, ".env")
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return godotenv.Load(p)
		}
	}
	return nil
}

// loadConfig reads the env. The pairs come from the eligibility tables, so no
// affiliate or ASIN list is configured.
func loadConfig() (*Config, error) {
	required := []string{
		"DB_HOST", "DB_PORT", "DB_USER", "DB_PASS", "DB_NAME", "DB_TABLE_PREFIX",
		"API_BASE_URL", "ADMIN_API_TOKEN",
	}
	var missing []string
	for _, k := range required {
		if strings.TrimSpace(os.Getenv(k)) == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing env vars: %s", strings.Join(missing, ", "))
	}

	env := func(k string) string { return strings.TrimSpace(os.Getenv(k)) }
	cfg := &Config{
		DBHost: env("DB_HOST"), DBPort: env("DB_PORT"), DBUser: env("DB_USER"),
		DBPass: os.Getenv("DB_PASS"), DBName: env("DB_NAME"), DBSSLMode: env("DB_SSLMODE"),
		Prefix:        env("DB_TABLE_PREFIX"),
		APIBaseURL:    strings.TrimRight(env("API_BASE_URL"), "/"),
		AdminAPIToken: env("ADMIN_API_TOKEN"),
		GeoID:         strings.ToUpper(env("GEO_ID")),
		SubID:         env("SUB_ID"),
		FailuresDir:   env("FAILURES_DIR"),
	}
	if cfg.GeoID == "" {
		cfg.GeoID = "US"
	}
	if cfg.FailuresDir == "" {
		cfg.FailuresDir = "."
	}
	if cfg.DBSSLMode == "" {
		cfg.DBSSLMode = defaultSSLMode(cfg.DBHost)
	}

	var err error
	if cfg.LinkCount, err = envInt("LINK_COUNT", 288); err != nil {
		return nil, err
	}
	if cfg.MaxRetries, err = envInt("MAX_RETRIES", 3); err != nil {
		return nil, err
	}
	if cfg.SourceMaxConsecutiveFailures, err = envInt("SOURCE_MAX_CONSECUTIVE_FAILURES", 10); err != nil {
		return nil, err
	}
	if cfg.RateMultiplier, err = envFloat("RATE_MULTIPLIER", 5); err != nil {
		return nil, err
	}
	if cfg.NightMultiplier, err = envFloat("NIGHT_RATE_MULTIPLIER", 2); err != nil {
		return nil, err
	}
	if cfg.NightMultiplier == 0 {
		cfg.NightMultiplier = 2
	}
	if cfg.NightStart, err = envClock("NIGHT_START", "23:00"); err != nil {
		return nil, err
	}
	if cfg.NightEnd, err = envClock("NIGHT_END", "07:00"); err != nil {
		return nil, err
	}
	directMS, err := envInt("DIRECT_INTERVAL_MS", 1000)
	if err != nil {
		return nil, err
	}
	cfg.DirectInterval = time.Duration(directMS) * time.Millisecond
	if cfg.MinASINUnits, err = envInt("ELIG_MIN_ASIN_UNITS", 50); err != nil {
		return nil, err
	}
	if cfg.MinAffiliateUnits, err = envInt("ELIG_MIN_AFFILIATE_UNITS", 50); err != nil {
		return nil, err
	}
	if cfg.WindowDays, err = envInt("ELIG_WINDOW_DAYS", 90); err != nil {
		return nil, err
	}
	cfg.ExcludeAffiliates = splitList(defaultHouseAffiliate, false)
	if v, ok := os.LookupEnv("ELIG_EXCLUDE_AFFILIATES"); ok && strings.TrimSpace(v) != "" {
		// The house affiliate stays excluded in prod whatever the override says.
		cfg.ExcludeAffiliates = splitList(defaultHouseAffiliate+","+v, false)
	}

	switch {
	case cfg.MinASINUnits < 0:
		return nil, fmt.Errorf("ELIG_MIN_ASIN_UNITS must be >= 0")
	case cfg.MinAffiliateUnits < 0:
		return nil, fmt.Errorf("ELIG_MIN_AFFILIATE_UNITS must be >= 0")
	case cfg.WindowDays < 1:
		return nil, fmt.Errorf("ELIG_WINDOW_DAYS must be >= 1")
	case cfg.LinkCount < 1:
		return nil, fmt.Errorf("LINK_COUNT must be >= 1")
	case cfg.MaxRetries < 0:
		return nil, fmt.Errorf("MAX_RETRIES must be >= 0")
	case cfg.SourceMaxConsecutiveFailures < 0:
		return nil, fmt.Errorf("SOURCE_MAX_CONSECUTIVE_FAILURES must be >= 0")
	case cfg.RateMultiplier <= 0:
		return nil, fmt.Errorf("RATE_MULTIPLIER must be > 0")
	case cfg.NightMultiplier < 0:
		return nil, fmt.Errorf("NIGHT_RATE_MULTIPLIER must be > 0")
	case !identRe.MatchString(cfg.Prefix):
		return nil, fmt.Errorf("DB_TABLE_PREFIX may only contain letters, digits and '_'")
	}
	return cfg, nil
}

// splitList splits a comma-separated env value, trimming blanks and dropping
// repeats (first occurrence wins). ASINs are upper-cased.
func splitList(s string, upper bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if upper {
			p = strings.ToUpper(p)
		}
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// defaultSSLMode mirrors vx-3-backend: local hosts connect without TLS, every
// remote host requires it. DB_SSLMODE overrides.
func defaultSSLMode(host string) string {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return "disable"
	}
	return "require"
}

func envInt(k string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %q", k, v)
	}
	return n, nil
}

func envFloat(k string, def float64) (float64, error) {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be a number: %q", k, v)
	}
	return f, nil
}

// envClock reads an HH:MM (24h) env value as minutes since midnight.
func envClock(k, def string) (int, error) {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		v = def
	}
	t, err := time.Parse("15:04", v)
	if err != nil {
		return 0, fmt.Errorf("%s must be HH:MM (24h): %q", k, v)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// clockString renders minutes since midnight as HH:MM.
func clockString(m int) string { return fmt.Sprintf("%02d:%02d", m/60, m%60) }

// sourceKey normalises a campaign/source label to the backend's network key
// (linkSourceKey in vx-3-backend generate_link_source.go).
func sourceKey(s string) string {
	k := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	switch k {
	case "archers":
		return "archer"
	case "artemisads":
		return "artemis"
	}
	return k
}

// istZone is India Standard Time. A fixed offset (IST has no DST), so the night
// window does not depend on tzdata being installed on the host.
var istZone = time.FixedZone("IST", 5*3600+30*60)

// intervalSched is one source's pause between two link calls: Day outside the
// IST night window, Night inside it. A constant pause has Day == Night.
type intervalSched struct {
	Day, Night           time.Duration
	NightStart, NightEnd int // minutes since IST midnight
}

func constSched(d time.Duration) intervalSched { return intervalSched{Day: d, Night: d} }

// at returns the pause for a call made at now, and whether now is in the night window.
func (s intervalSched) at(now time.Time) (time.Duration, bool) {
	if s.Day == s.Night {
		return s.Day, false
	}
	if inNight(now, s.NightStart, s.NightEnd) {
		return s.Night, true
	}
	return s.Day, false
}

func (s intervalSched) String() string {
	if s.Day == s.Night {
		return s.Day.String()
	}
	return "day:" + s.Day.String() + " night:" + s.Night.String()
}

// inNight reports whether now (any zone) falls in [start, end) on the IST
// clock. start > end means the window wraps past midnight; start == end is empty.
func inNight(now time.Time, start, end int) bool {
	t := now.In(istZone)
	m := t.Hour()*60 + t.Minute()
	if start <= end {
		return m >= start && m < end
	}
	return m >= start || m < end
}

// intervalFor returns the pause schedule between two link calls on one source:
// <SOURCE>_INTERVAL_MS if set (day and night), DIRECT_INTERVAL_MS for direct
// (the backend does not throttle it), else the backend interval × RATE_MULTIPLIER
// by day and × NIGHT_RATE_MULTIPLIER in the IST night window.
func (c *Config) intervalFor(source string) (intervalSched, error) {
	key := strings.ToUpper(source) + "_INTERVAL_MS"
	if source != "direct" {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			ms, err := strconv.Atoi(v)
			if err != nil || ms < 0 {
				return intervalSched{}, fmt.Errorf("%s must be a non-negative integer: %q", key, v)
			}
			return constSched(time.Duration(ms) * time.Millisecond), nil
		}
	}
	day := computeInterval(source, c.RateMultiplier, c.DirectInterval)
	night := day
	if c.NightMultiplier > 0 {
		night = computeInterval(source, c.NightMultiplier, c.DirectInterval)
	}
	return intervalSched{Day: day, Night: night, NightStart: c.NightStart, NightEnd: c.NightEnd}, nil
}

func computeInterval(source string, multiplier float64, direct time.Duration) time.Duration {
	if source == "direct" {
		return direct
	}
	rate, ok := backendRatePerSec[source]
	if !ok {
		rate = defaultBackendRate
	}
	return time.Duration(float64(time.Second) / rate * multiplier)
}
