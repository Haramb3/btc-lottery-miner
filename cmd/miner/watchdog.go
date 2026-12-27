package main

import (
	"context"
	"log"
	"time"
)

const quietAfter = 10 * time.Minute

// quietState decides when to alert: once when jobs stop, once when they return.
type quietState struct{ alerted bool }

func (q *quietState) check(sinceJob time.Duration) (quiet, recovered bool) {
	switch {
	case sinceJob >= quietAfter && !q.alerted:
		q.alerted = true
		return true, false
	case sinceJob < quietAfter && q.alerted:
		q.alerted = false
		return false, true
	}
	return false, false
}

func (a *app) watchdogLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	var q quietState
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		a.mu.Lock()
		since := time.Since(a.lastJobAt)
		a.mu.Unlock()
		quiet, recovered := q.check(since)
		var msg string
		if quiet {
			msg = "⚠️ <b>No new pool job for 10 minutes.</b> Check the pool and the network."
			log.Printf("[watchdog] no new pool job for %s", quietAfter)
		} else if recovered {
			msg = "✅ <b>Pool jobs are arriving again.</b>"
			log.Printf("[watchdog] pool jobs resumed")
		}
		if msg != "" && a.bot != nil {
			a.bot.Send(msg)
		}
	}
}
