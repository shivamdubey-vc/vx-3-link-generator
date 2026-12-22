package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/lib/pq"
)

func fastDBRetries(t *testing.T) {
	t.Helper()
	saved := dbRetryBackoff
	dbRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { dbRetryBackoff = saved })
}

func TestIsTransientDBError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"bad conn", fmt.Errorf("read: %w", driver.ErrBadConn), true},
		{"unexpected eof", io.ErrUnexpectedEOF, true},
		{"net op error", &net.OpError{Op: "dial", Err: errors.New("refused")}, true},
		{"reset text", errors.New("read tcp 1.2.3.4: connection reset by peer"), true},
		{"pq connection failure", &pq.Error{Code: "08006"}, true},
		{"pq shutting down", &pq.Error{Code: "57P01"}, true},
		{"pq starting up", &pq.Error{Code: "57P03"}, true},
		{"pq too many conns", &pq.Error{Code: "53300"}, true},
		{"pq statement timeout", &pq.Error{Code: "57014"}, false},
		{"pq undefined table", &pq.Error{Code: "42P01"}, false},
		{"pq syntax", &pq.Error{Code: "42601"}, false},
		{"no rows", sql.ErrNoRows, false},
		{"plain", errors.New("refusing table name"), false},
	}
	for _, c := range cases {
		if got := isTransientDBError(c.err); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestWithDBRetryRetriesTransientOnly(t *testing.T) {
	fastDBRetries(t)
	ctx := context.Background()

	// Transient twice, then OK: 3 calls, no error.
	calls := 0
	err := withDBRetry(ctx, "t", func() error {
		calls++
		if calls < 3 {
			return &pq.Error{Code: "57P03"}
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Errorf("transient: err=%v calls=%d, want nil/3", err, calls)
	}

	// Always transient: gives up after 3 attempts.
	calls = 0
	err = withDBRetry(ctx, "t", func() error { calls++; return driver.ErrBadConn })
	if !errors.Is(err, driver.ErrBadConn) || calls != 3 {
		t.Errorf("exhausted: err=%v calls=%d, want ErrBadConn/3", err, calls)
	}

	// Not transient: one call only.
	calls = 0
	err = withDBRetry(ctx, "t", func() error { calls++; return &pq.Error{Code: "57014"} })
	if err == nil || calls != 1 {
		t.Errorf("statement timeout: err=%v calls=%d, want error/1", err, calls)
	}

	// Cancelled run: no retry.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	calls = 0
	err = withDBRetry(cctx, "t", func() error { calls++; return driver.ErrBadConn })
	if err == nil || calls != 1 {
		t.Errorf("cancelled: err=%v calls=%d, want error/1", err, calls)
	}
}

func TestIsUndefinedTable(t *testing.T) {
	if !isUndefinedTable(fmt.Errorf("x: %w", &pq.Error{Code: "42P01"})) {
		t.Error("42P01 must be an undefined table")
	}
	if isUndefinedTable(driver.ErrBadConn) || isUndefinedTable(&pq.Error{Code: "57P03"}) {
		t.Error("a connection error must not count as a missing pointer table")
	}
}
