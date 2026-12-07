package store_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/store"
	"github.com/abishekprabakar/tidepool/internal/store/storetest"
)

// These tests check that the queue hands jobs out by rank: premerge before
// nightly, with aging. They need Postgres, because the order is decided by
// the ORDER BY of the claim query. The arithmetic of ranks is tested without
// a database in priority_test.go.

const nightlyDelay = 10 * time.Minute

var priorityOptions = store.SubmitOptions{NightlyDelay: nightlyDelay}

func afterMinutes(minutes int) time.Time {
	return startTime.Add(time.Duration(minutes) * time.Minute)
}

// submitAt stores a regression of the given priority with `jobs` jobs at the
// given time, and returns its id.
func submitAt(t *testing.T, s *store.Store, priority string, jobs int, at time.Time, options store.SubmitOptions) int64 {
	t.Helper()
	spec := &api.RegressionSpec{
		Name:     priority + " regression",
		Priority: priority,
		Tests:    []string{"rand_alu"},
		Seeds:    api.SeedRange{First: 1, Count: jobs},
	}
	id, err := s.CreateRegression(context.Background(), spec, options, at)
	if err != nil {
		t.Fatalf("CreateRegression: %v", err)
	}
	return id
}

// drain claims jobs until the queue is empty and returns, for each claim in
// order, the regression the job belongs to.
func drain(t *testing.T, s *store.Store, now time.Time) []int64 {
	t.Helper()
	var order []int64
	for {
		lease, err := s.ClaimJob(context.Background(), "worker-a", now, leaseDuration)
		if err != nil {
			t.Fatalf("ClaimJob: %v", err)
		}
		if lease == nil {
			return order
		}
		order = append(order, lease.RegressionID)
	}
}

// describeOrder turns a claim order into text like "B B A A A" for error
// messages, given a name for each regression.
func describeOrder(order []int64, names map[int64]string) string {
	var parts []string
	for _, regressionID := range order {
		parts = append(parts, names[regressionID])
	}
	return strings.Join(parts, " ")
}

func checkOrder(t *testing.T, got []int64, names map[int64]string, want string) {
	t.Helper()
	if described := describeOrder(got, names); described != want {
		t.Errorf("jobs were handed out in the order %q, want %q", described, want)
	}
}

// Priority: a premerge regression submitted while a nightly regression is
// waiting goes first.
func TestPremergeJobsAreTakenBeforeRecentNightlyJobs(t *testing.T) {
	s := storetest.Open(t)
	nightly := submitAt(t, s, api.PriorityNightly, 3, afterMinutes(0), priorityOptions)
	premerge := submitAt(t, s, api.PriorityPremerge, 2, afterMinutes(1), priorityOptions)

	order := drain(t, s, afterMinutes(2))
	checkOrder(t, order, map[int64]string{nightly: "nightly", premerge: "premerge"},
		"premerge premerge nightly nightly nightly")
}

// Aging: a nightly regression that has waited longer than the delay is no
// longer overtaken by a premerge regression submitted now.
func TestNightlyJobsThatWaitedLongEnoughAreTakenBeforeNewPremergeJobs(t *testing.T) {
	s := storetest.Open(t)
	nightly := submitAt(t, s, api.PriorityNightly, 3, afterMinutes(0), priorityOptions)
	premerge := submitAt(t, s, api.PriorityPremerge, 2, afterMinutes(11), priorityOptions)

	order := drain(t, s, afterMinutes(12))
	checkOrder(t, order, map[int64]string{nightly: "nightly", premerge: "premerge"},
		"nightly nightly nightly premerge premerge")
}

// Four regressions whose ranks interleave. With a delay of 10 minutes:
//
//	A nightly  queued at  0 min -> rank 10
//	B premerge queued at  5 min -> rank  5
//	C nightly  queued at  6 min -> rank 16
//	D premerge queued at 12 min -> rank 12
func TestQueueOrderFollowsRank(t *testing.T) {
	s := storetest.Open(t)
	a := submitAt(t, s, api.PriorityNightly, 2, afterMinutes(0), priorityOptions)
	b := submitAt(t, s, api.PriorityPremerge, 2, afterMinutes(5), priorityOptions)
	c := submitAt(t, s, api.PriorityNightly, 2, afterMinutes(6), priorityOptions)
	d := submitAt(t, s, api.PriorityPremerge, 2, afterMinutes(12), priorityOptions)

	order := drain(t, s, afterMinutes(13))
	checkOrder(t, order, map[int64]string{a: "A", b: "B", c: "C", d: "D"}, "B B A A D D C C")
}

// With a delay of zero there are no priorities: first queued, first served.
func TestWithoutADelayTheQueueIsFirstComeFirstServed(t *testing.T) {
	s := storetest.Open(t)
	noPriorities := store.SubmitOptions{NightlyDelay: 0}
	nightly := submitAt(t, s, api.PriorityNightly, 3, afterMinutes(0), noPriorities)
	premerge := submitAt(t, s, api.PriorityPremerge, 2, afterMinutes(1), noPriorities)

	order := drain(t, s, afterMinutes(2))
	checkOrder(t, order, map[int64]string{nightly: "nightly", premerge: "premerge"},
		"nightly nightly nightly premerge premerge")
}

// Within one regression the jobs keep the order they were created in.
func TestJobsOfOneRegressionAreTakenInOrder(t *testing.T) {
	s := storetest.Open(t)
	submitAt(t, s, api.PriorityNightly, 5, afterMinutes(0), priorityOptions)

	for wantSeed := uint64(1); wantSeed <= 5; wantSeed++ {
		lease := claim(t, s, "worker-a", afterMinutes(1))
		if lease.Seed != wantSeed {
			t.Fatalf("got seed %d, want %d", lease.Seed, wantSeed)
		}
	}
}

// No starvation, against the real queue. A nightly job waits while a new
// premerge job arrives every minute and one job is taken every minute. The
// nightly job must be taken once it has waited out the delay, although
// premerge jobs never stop arriving.
func TestNightlyJobIsNotStarvedByASteadyStreamOfPremergeJobs(t *testing.T) {
	s := storetest.Open(t)
	nightly := submitAt(t, s, api.PriorityNightly, 1, afterMinutes(0), priorityOptions)

	// Two premerge jobs are already waiting, so the queue never runs dry and
	// the nightly job is not simply taken for lack of anything else.
	submitAt(t, s, api.PriorityPremerge, 2, afterMinutes(0), priorityOptions)

	takenAtMinute := -1
	for minute := 1; minute <= 40; minute++ {
		submitAt(t, s, api.PriorityPremerge, 1, afterMinutes(minute), priorityOptions)
		lease := claim(t, s, "worker-a", afterMinutes(minute))
		if lease.RegressionID == nightly {
			takenAtMinute = minute
			break
		}
	}
	if takenAtMinute == -1 {
		t.Fatal("the nightly job was not taken in 40 minutes of steady premerge arrivals")
	}
	// Ahead of it are the two premerge jobs that were waiting and those
	// queued in minutes 1 to 9: eleven jobs, one taken per minute.
	if takenAtMinute != 12 {
		t.Errorf("the nightly job was taken at minute %d, want minute 12", takenAtMinute)
	}
}

// A job that goes back in the queue because its worker died keeps its place:
// it is not sent to the back.
func TestRequeuedJobKeepsItsPlaceInTheQueue(t *testing.T) {
	s := storetest.Open(t)
	submitAt(t, s, api.PriorityNightly, 3, afterMinutes(0), priorityOptions)

	lost := claim(t, s, "worker-a", afterMinutes(1)) // seed 1; the worker dies
	expired, err := s.ExpireLeases(context.Background(), afterMinutes(2), maxAttempts)
	if err != nil || len(expired) != 1 {
		t.Fatalf("ExpireLeases: %v, %v", expired, err)
	}

	next := claim(t, s, "worker-b", afterMinutes(2))
	if next.JobID != lost.JobID {
		t.Errorf("after the requeue, seed %d was taken first, want the requeued seed %d", next.Seed, lost.Seed)
	}
}

// A job that failed and waits for its rerun also keeps its place, ahead of
// work that was submitted later with the same priority.
func TestJobWaitingForARerunGoesBeforeLaterWork(t *testing.T) {
	s := storetest.Open(t)
	withReruns := store.SubmitOptions{NightlyDelay: nightlyDelay, MaxReruns: 2}
	first := submitAt(t, s, api.PriorityPremerge, 1, afterMinutes(0), withReruns)

	lease := claim(t, s, "worker-a", afterMinutes(1))
	failure := api.JobResult{Status: harness.StatusFail, FailureKind: harness.FaultCPUTrap, FailureMessage: "%Error: trap"}
	if _, err := s.CompleteJob(context.Background(), lease.JobID, lease.Token, failure, "log", afterMinutes(2)); err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}
	later := submitAt(t, s, api.PriorityPremerge, 2, afterMinutes(3), withReruns)

	order := drain(t, s, afterMinutes(4))
	checkOrder(t, order, map[int64]string{first: "rerun", later: "later"}, "rerun later later")
}

// Many workers claiming at once still take jobs in rank order overall: no
// premerge job is left waiting while a nightly job of lower rank is taken.
func TestConcurrentClaimsRespectPriority(t *testing.T) {
	s := storetest.Open(t)
	const nightlyJobs = 30
	const premergeJobs = 10
	nightly := submitAt(t, s, api.PriorityNightly, nightlyJobs, afterMinutes(0), priorityOptions)
	premerge := submitAt(t, s, api.PriorityPremerge, premergeJobs, afterMinutes(1), priorityOptions)

	// Eight workers take one job each, at the same moment.
	const workers = 8
	results := make(chan int64, workers)
	for worker := 0; worker < workers; worker++ {
		go func(worker int) {
			lease, err := s.ClaimJob(context.Background(), fmt.Sprintf("worker-%d", worker), afterMinutes(2), leaseDuration)
			if err != nil || lease == nil {
				results <- 0
				return
			}
			results <- lease.RegressionID
		}(worker)
	}
	fromPremerge := 0
	for worker := 0; worker < workers; worker++ {
		switch <-results {
		case premerge:
			fromPremerge++
		case nightly:
		default:
			t.Error("a worker did not get a job")
		}
	}
	// With SKIP LOCKED a worker may skip past a row another worker is about
	// to take, but the eight rows taken are the eight first in line, and
	// those are all premerge jobs.
	if fromPremerge != workers {
		t.Errorf("%d of %d simultaneous claims got a premerge job, want all of them", fromPremerge, workers)
	}
}
