package main

import (
	"context"
	"time"
)

// pacer spaces calls on one source by a fixed interval. Each source has its own
// pacer used by exactly one goroutine, so no locking is needed. The first call
// goes out immediately.
type pacer struct {
	interval time.Duration
	next     time.Time
}

func newPacer(interval time.Duration) *pacer { return &pacer{interval: interval} }

func (p *pacer) wait(ctx context.Context) error {
	if d := time.Until(p.next); d > 0 {
		if err := sleepCtx(ctx, d); err != nil {
			return err
		}
	}
	p.next = time.Now().Add(p.interval)
	return nil
}
