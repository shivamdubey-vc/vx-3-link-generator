package main

import (
	"context"
	"time"
)

// pacer spaces calls on one source. The pause after a call is chosen when that
// call goes out (sched.at(now)), so a long run moves between the day and the IST
// night pace on its own. Each source has its own pacer used by exactly one
// goroutine, so no locking is needed. The first call goes out immediately.
type pacer struct {
	sched  intervalSched
	source string // for the interval_switch log line; empty = no log
	next   time.Time
	night  bool
	used   bool
	now    func() time.Time // injectable for tests
}

// newPacer returns a pacer with a constant pause.
func newPacer(interval time.Duration) *pacer { return newSchedPacer("", constSched(interval)) }

func newSchedPacer(source string, s intervalSched) *pacer {
	return &pacer{sched: s, source: source, now: time.Now}
}

func (p *pacer) wait(ctx context.Context) error {
	if d := p.next.Sub(p.now()); d > 0 {
		if err := sleepCtx(ctx, d); err != nil {
			return err
		}
	}
	now := p.now()
	d, night := p.sched.at(now)
	if p.used && night != p.night && p.source != "" {
		to := "day"
		if night {
			to = "night"
		}
		logf("INFO", "source=%s interval_switch to=%s interval=%s", p.source, to, d)
	}
	p.night, p.used = night, true
	p.next = now.Add(d)
	return nil
}
