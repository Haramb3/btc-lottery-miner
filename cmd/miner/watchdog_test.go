package main

import (
	"testing"
	"time"
)

func TestQuietState(t *testing.T) {
	var q quietState
	steps := []struct {
		since            time.Duration
		quiet, recovered bool
	}{
		{time.Minute, false, false},
		{quietAfter, true, false},
		{quietAfter * 2, false, false},
		{time.Second, false, true},
		{time.Second, false, false},
	}
	for i, s := range steps {
		if a, b := q.check(s.since); a != s.quiet || b != s.recovered {
			t.Fatalf("step %d: got %v %v", i, a, b)
		}
	}
}
