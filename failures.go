package main

import (
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

var failureHeader = []string{
	"affiliate", "asin", "campaign_id", "source", "status",
	"wanted", "existing", "created", "dup", "failed", "not_run", "reason",
}

// failureStatus classifies a pair for the failures report; "" means the pair
// succeeded (every link created or already present) and is left out.
func failureStatus(p *pair) string {
	switch {
	case p.Skip != "":
		return "skipped"
	case p.Failed > 0 && p.Created+p.Dup > 0:
		return "partial"
	case p.Failed > 0:
		return "failed"
	case p.NotRun > 0:
		return "not_run"
	}
	return ""
}

// writeFailuresCSV writes one row per skipped, failed or not-run pair to
// dir/failed_<YYYYMMDD-HHMMSS>.csv. With no such pair it writes nothing and
// returns path "" and rows 0.
func writeFailuresCSV(dir string, pairs []*pair, start time.Time) (string, int, error) {
	var rows [][]string
	for _, p := range pairs {
		status := failureStatus(p)
		if status == "" {
			continue
		}
		reason, campaign := p.Reason, ""
		if p.Skip != "" {
			reason = p.Skip
		}
		if p.Campaign.CampaignID != 0 {
			campaign = strconv.Itoa(p.Campaign.CampaignID)
		}
		rows = append(rows, []string{
			p.Affiliate, p.ASIN, campaign, p.Campaign.Source, status,
			strconv.Itoa(p.Wanted), strconv.Itoa(p.Existing), strconv.Itoa(p.Created),
			strconv.Itoa(p.Dup), strconv.Itoa(p.Failed), strconv.Itoa(p.NotRun), reason,
		})
	}
	if len(rows) == 0 {
		return "", 0, nil
	}

	path := filepath.Join(dir, "failed_"+start.Format("20060102-150405")+".csv")
	f, err := os.Create(path)
	if err != nil {
		return "", 0, err
	}
	w := csv.NewWriter(f)
	w.Write(failureHeader)
	w.WriteAll(rows) // flushes
	if err := w.Error(); err != nil {
		f.Close()
		return "", 0, fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return "", 0, fmt.Errorf("close %s: %w", path, err)
	}
	return path, len(rows), nil
}

// reportFailures writes the failures CSV and logs where it went. A write error
// is a WARN only: the report never changes the run's exit code.
func reportFailures(dir string, pairs []*pair, start time.Time) {
	path, n, err := writeFailuresCSV(dir, pairs, start)
	switch {
	case err != nil:
		logf("WARN", "failures report not written: %v", err)
	case n == 0:
		logf("INFO", "failures none")
	default:
		logf("INFO", "failures file=%s rows=%d", path, n)
	}
}
