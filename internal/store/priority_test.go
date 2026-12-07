package store

import (
	"sort"
	"testing"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
)

// These tests need no database: RankAt is arithmetic on times. The tests in
// queue_test.go check that the SQL takes jobs in rank order.

var rankStart = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

const tenMinutes = 10 * time.Minute

func minutesAfterStart(minutes int) time.Time {
	return rankStart.Add(time.Duration(minutes) * time.Minute)
}

func TestPremergeIsRankedWhenQueuedAndNightlyLater(t *testing.T) {
	if got := RankAt(api.PriorityPremerge, rankStart, tenMinutes); !got.Equal(rankStart) {
		t.Errorf("premerge rank: %v, want the time it was queued", got)
	}
	if got := RankAt(api.PriorityNightly, rankStart, tenMinutes); !got.Equal(rankStart.Add(tenMinutes)) {
		t.Errorf("nightly rank: %v, want ten minutes after it was queued", got)
	}
}

// Priority: a premerge job submitted after a nightly job still goes first,
// as long as the nightly job has not waited out the delay.
func TestPremergeGoesAheadOfARecentNightlyJob(t *testing.T) {
	nightly := RankAt(api.PriorityNightly, minutesAfterStart(0), tenMinutes)
	premerge := RankAt(api.PriorityPremerge, minutesAfterStart(9), tenMinutes)
	if !premerge.Before(nightly) {
		t.Error("a premerge job queued 9 minutes after a nightly job is not ahead of it")
	}
}

// Aging: once a nightly job has waited longer than the delay, a premerge job
// submitted now is behind it.
func TestNightlyJobThatWaitedLongEnoughGoesAheadOfNewPremergeJobs(t *testing.T) {
	nightly := RankAt(api.PriorityNightly, minutesAfterStart(0), tenMinutes)
	premerge := RankAt(api.PriorityPremerge, minutesAfterStart(11), tenMinutes)
	if !nightly.Before(premerge) {
		t.Error("a nightly job that has waited 11 minutes is still behind a new premerge job")
	}
}

func TestSamePriorityIsFirstComeFirstServed(t *testing.T) {
	for _, priority := range []string{api.PriorityPremerge, api.PriorityNightly} {
		earlier := RankAt(priority, minutesAfterStart(0), tenMinutes)
		later := RankAt(priority, minutesAfterStart(1), tenMinutes)
		if !earlier.Before(later) {
			t.Errorf("%s: the job queued first is not ranked first", priority)
		}
	}
}

// With a delay of zero there are no priorities: rank is queue time.
func TestZeroDelayMeansNoPriorities(t *testing.T) {
	nightly := RankAt(api.PriorityNightly, minutesAfterStart(0), 0)
	premerge := RankAt(api.PriorityPremerge, minutesAfterStart(1), 0)
	if !nightly.Before(premerge) {
		t.Error("with no delay, a nightly job queued first is not ahead of a later premerge job")
	}
}

// No starvation. A nightly job is queued at minute 0 and then a premerge job
// arrives every minute, forever. Only the premerge jobs of the first ten
// minutes are ahead of the nightly job; every later one is behind it.
func TestNightlyJobCannotStarveUnderASteadyPremergeStream(t *testing.T) {
	type queued struct {
		name string
		rank time.Time
	}
	jobs := []queued{{"nightly", RankAt(api.PriorityNightly, minutesAfterStart(0), tenMinutes)}}
	const premergeJobs = 60
	for minute := 1; minute <= premergeJobs; minute++ {
		jobs = append(jobs, queued{"premerge", RankAt(api.PriorityPremerge, minutesAfterStart(minute), tenMinutes)})
	}
	sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].rank.Before(jobs[j].rank) })

	ahead := 0
	for _, job := range jobs {
		if job.name == "nightly" {
			break
		}
		ahead++
	}
	// Premerge jobs of minutes 1 to 9 are ahead. The one of minute 10 has
	// exactly the nightly job's rank; the stable sort keeps the nightly job,
	// which was queued first, in front of it, as the queue's tie-break on
	// the job id does.
	if ahead != 9 {
		t.Errorf("%d premerge jobs are ahead of the nightly job, want 9 of %d", ahead, premergeJobs)
	}
}
