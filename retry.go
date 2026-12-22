package main

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strings"
	"time"

	"github.com/lib/pq"
)

// dbRetryBackoff is the wait before each retry of a DB step: 3 attempts in total.
// A var so tests can shorten it.
var dbRetryBackoff = []time.Duration{2 * time.Second, 8 * time.Second}

// withDBRetry runs fn and re-runs it after a TRANSIENT database error (a dropped
// connection, a server restart, connection slots full). Every other error is
// returned at once: a missing table, a bad query or a statement timeout will
// not change on a retry, and a timed-out eligibility query is expensive to repeat.
// fn must be safe to re-run: every caller is a read, or a write that replaces its
// rows in one transaction.
func withDBRetry(ctx context.Context, label string, fn func() error) error {
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil || ctx.Err() != nil || !isTransientDBError(err) || attempt >= len(dbRetryBackoff) {
			return err
		}
		wait := dbRetryBackoff[attempt]
		logf("WARN", "db %s attempt=%d/%d err=%v retry_in=%s", label, attempt+1, len(dbRetryBackoff)+1, err, wait)
		if err := sleepCtx(ctx, wait); err != nil {
			return err
		}
	}
}

// isTransientDBError reports whether err is a connection-level or server-lifecycle
// failure that a fresh attempt can get past.
func isTransientDBError(err error) bool {
	if err == nil {
		return false
	}
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		code := string(pqErr.Code)
		switch {
		case strings.HasPrefix(code, "08"): // connection exception
			return true
		case code == "57P01", code == "57P02", code == "57P03": // admin/crash shutdown, cannot connect now
			return true
		case code == "53300": // too many connections
			return true
		case code == "40001", code == "40P01": // serialization failure, deadlock
			return true
		}
		return false // any other server error (incl. 57014 statement timeout) is not transient
	}
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"connection reset", "broken pipe", "connection refused", "i/o timeout", "bad connection"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}
