package store

import (
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
)

// SubmitOptions are the coordinator's settings that are fixed for a
// regression at the moment it is submitted.
type SubmitOptions struct {
	// NightlyDelay is how much later than a premerge job a nightly job is
	// ranked. Zero means no priorities: jobs are taken in the order they
	// were queued.
	NightlyDelay time.Duration
	// MaxReruns is how many times a failing job is run again before its
	// failure is final.
	MaxReruns int
}

// RankAt returns a job's place in the queue as a point in time. Workers take
// the queued job with the earliest rank.
//
// A premerge job is ranked at the time it was queued. A nightly job is
// ranked nightlyDelay later than it was queued. Two things follow:
//
//   - Priority: a premerge job goes ahead of every nightly job queued less
//     than nightlyDelay before it. Someone is waiting for a premerge result;
//     nobody is waiting for a nightly one.
//   - Aging: a nightly job that has waited longer than nightlyDelay has an
//     earlier rank than any premerge job submitted now. However many
//     premerge jobs keep arriving, a nightly job waits at most nightlyDelay
//     plus the work that was ahead of it, so it cannot starve.
//
// The rank is computed once, when the job is queued, and never updated.
// Waiting improves a job's place only relative to jobs that arrive later,
// which is all that aging needs.
func RankAt(priority string, queuedAt time.Time, nightlyDelay time.Duration) time.Time {
	if priority == api.PriorityNightly {
		return queuedAt.Add(nightlyDelay)
	}
	return queuedAt
}
