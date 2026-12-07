package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/api"
)

func TestParseInterleavedAcceptsFlagsBeforeAndAfterArguments(t *testing.T) {
	cases := []struct {
		args           []string
		wantPositional []string
		wantWait       bool
		wantURL        string
	}{
		{[]string{"regress.yaml"}, []string{"regress.yaml"}, false, "default"},
		{[]string{"regress.yaml", "--wait"}, []string{"regress.yaml"}, true, "default"},
		{[]string{"--wait", "regress.yaml"}, []string{"regress.yaml"}, true, "default"},
		{[]string{"--coordinator", "http://c:1", "regress.yaml", "--wait"}, []string{"regress.yaml"}, true, "http://c:1"},
		{[]string{"a.yaml", "--coordinator=http://c:2", "b.yaml"}, []string{"a.yaml", "b.yaml"}, false, "http://c:2"},
		{[]string{}, nil, false, "default"},
	}
	for _, testCase := range cases {
		flags := flag.NewFlagSet("test", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		wait := flags.Bool("wait", false, "")
		url := flags.String("coordinator", "default", "")

		positional, err := parseInterleaved(flags, testCase.args)
		if err != nil {
			t.Errorf("%v: %v", testCase.args, err)
			continue
		}
		if !reflect.DeepEqual(positional, testCase.wantPositional) || *wait != testCase.wantWait || *url != testCase.wantURL {
			t.Errorf("%v: positional=%v wait=%t coordinator=%s; want %v, %t, %s",
				testCase.args, positional, *wait, *url, testCase.wantPositional, testCase.wantWait, testCase.wantURL)
		}
	}
}

func TestParseInterleavedReportsUnknownFlags(t *testing.T) {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if _, err := parseInterleaved(flags, []string{"regress.yaml", "--no-such-flag"}); err == nil {
		t.Error("an unknown flag after the file name was accepted")
	}
}

func TestParseID(t *testing.T) {
	if id, ok := parseID([]string{"42"}); !ok || id != 42 {
		t.Errorf(`parseID("42") = %d, %t`, id, ok)
	}
	for _, bad := range [][]string{nil, {"0"}, {"-3"}, {"abc"}, {"1", "2"}} {
		if _, ok := parseID(bad); ok {
			t.Errorf("parseID(%v) was accepted", bad)
		}
	}
}

// "submit --wait" must exit with 0 only if every job passed, so that a script
// or a CI step can rely on it.
func TestExitCodeForStatus(t *testing.T) {
	cases := []struct {
		status api.RegressionStatus
		want   int
	}{
		{api.RegressionStatus{Jobs: 10, Done: 10, Passed: 10, Finished: true}, exitOK},
		{api.RegressionStatus{Jobs: 10, Done: 10, Passed: 9, Failed: 1, Finished: true}, exitFailed},
		{api.RegressionStatus{Jobs: 10, Done: 10, Passed: 9, Errors: 1, Finished: true}, exitFailed},
		{api.RegressionStatus{Jobs: 10, Done: 4, Passed: 4}, exitFailed},
	}
	for _, testCase := range cases {
		if got := exitCodeForStatus(testCase.status); got != testCase.want {
			t.Errorf("exit code for %+v: got %d, want %d", testCase.status, got, testCase.want)
		}
	}
}

func TestStatusOutputShowsBuildRetries(t *testing.T) {
	var output bytes.Buffer
	printStatus(&output, api.RegressionStatus{ID: 3, Name: "n", Priority: "nightly", Jobs: 5, Done: 5, Passed: 5, Finished: true, BuildRetries: 2, ExpiredLeases: 1})
	text := output.String()
	if !strings.Contains(text, "build retries   2") {
		t.Errorf("status output does not show the build retries:\n%s", text)
	}
	if !strings.Contains(text, "expired leases  1") {
		t.Errorf("status output does not show the expired leases:\n%s", text)
	}
}

func TestUnknownCommandIsAnError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"frobnicate"}, &stdout, &stderr)
	if code != exitError || !strings.Contains(stderr.String(), "unknown command") {
		t.Errorf("exit code %d, stderr %q", code, stderr.String())
	}
}

func TestSubmitWithoutAFileIsAUsageError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"submit", "--wait"}, &stdout, &stderr)
	if code != exitError || !strings.Contains(stderr.String(), "usage: tidepool submit") {
		t.Errorf("exit code %d, stderr %q", code, stderr.String())
	}
}

func TestStatusOutputShowsCacheAndAudit(t *testing.T) {
	var output bytes.Buffer
	printStatus(&output, api.RegressionStatus{
		ID: 3, Name: "n", Priority: "nightly", Jobs: 100, Done: 100, Passed: 100, Finished: true,
		CacheAuditPercent: 5, CacheHits: 90, CacheMisses: 4, CacheAudited: 6, AuditMatched: 5, AuditMismatched: 1,
	})
	text := output.String()
	for _, want := range []string{
		"90 hits, 4 misses, 6 hits re-run for audit, 0 bypassed",
		"5% of hits re-run: 5 matched, 1 MISMATCHED, 0 inconclusive",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("status output lacks %q:\n%s", want, text)
		}
	}
}

func TestStatusOutputSaysWhenTheCacheIsBypassedOrNotAudited(t *testing.T) {
	var bypassed bytes.Buffer
	printStatus(&bypassed, api.RegressionStatus{ID: 1, Jobs: 10, Done: 10, Passed: 10, Finished: true, NoCache: true, CacheBypassed: 10})
	if !strings.Contains(bypassed.String(), "bypassed for this regression (--no-cache); 10 jobs ran") {
		t.Errorf("status of a no-cache regression:\n%s", bypassed.String())
	}

	var notAudited bytes.Buffer
	printStatus(&notAudited, api.RegressionStatus{ID: 1, Jobs: 10, Done: 10, Passed: 10, Finished: true, CacheHits: 10})
	if !strings.Contains(notAudited.String(), "cache audit     off") {
		t.Errorf("status of a regression without audits:\n%s", notAudited.String())
	}
}

// An audit mismatch must not go unnoticed by a script: the exit status is
// non-zero even if every job passed.
func TestAuditMismatchMakesTheExitStatusNonZero(t *testing.T) {
	status := api.RegressionStatus{Jobs: 10, Done: 10, Passed: 10, Finished: true, CacheAudited: 2, AuditMatched: 1, AuditMismatched: 1}
	if got := exitCodeForStatus(status); got != exitFailed {
		t.Errorf("exit code with an audit mismatch: %d, want %d", got, exitFailed)
	}
}

// submitAndCapture runs "tidepool submit" against a stand-in coordinator and
// returns the regression it received.
func submitAndCapture(t *testing.T, fileContent string, extraArgs ...string) api.RegressionSpec {
	t.Helper()
	var received api.RegressionSpec
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Errorf("decode submitted regression: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"regression_id": 1, "jobs": 2}`))
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "regress.yaml")
	if err := os.WriteFile(path, []byte(fileContent), 0o644); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"submit", path, "--coordinator", server.URL}, extraArgs...)
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), args, &stdout, &stderr); code != exitOK {
		t.Fatalf("submit exited with %d: %s", code, stderr.String())
	}
	return received
}

const regressFile = `
name: flags
priority: nightly
tests: [rand_alu]
seeds: {first: 1, count: 2}
`

func TestSubmitFlagsOverrideTheFile(t *testing.T) {
	plain := submitAndCapture(t, regressFile)
	if plain.NoCache || plain.CacheAuditPercent != 0 {
		t.Errorf("without flags: no_cache=%t audit=%v, want false and 0", plain.NoCache, plain.CacheAuditPercent)
	}

	noCache := submitAndCapture(t, regressFile, "--no-cache")
	if !noCache.NoCache {
		t.Error("--no-cache did not reach the coordinator")
	}

	audited := submitAndCapture(t, regressFile, "--audit-percent", "5")
	if audited.CacheAuditPercent != 5 {
		t.Errorf("--audit-percent 5 arrived as %v", audited.CacheAuditPercent)
	}

	// The file's own setting is used when the flag is absent, and replaced
	// when it is given, also by 0.
	fileWithAudit := regressFile + "cache_audit_percent: 2\n"
	if got := submitAndCapture(t, fileWithAudit).CacheAuditPercent; got != 2 {
		t.Errorf("cache_audit_percent from the file arrived as %v, want 2", got)
	}
	if got := submitAndCapture(t, fileWithAudit, "--audit-percent", "0").CacheAuditPercent; got != 0 {
		t.Errorf("--audit-percent 0 over a file that says 2 arrived as %v, want 0", got)
	}
}

func TestJobDetailShowsTheCacheRecord(t *testing.T) {
	detail := api.JobDetail{
		Job: api.Job{ID: 7, RegressionID: 2, Test: "rand_mix", Seed: 4, State: api.JobDone, Status: "pass"},
		Attempts: []api.Attempt{{
			JobID: 7, Number: 1, WorkerID: "w1", Outcome: api.AttemptCompleted,
			Result:       &api.JobResult{Status: "pass", Cycles: 1000},
			CacheOutcome: api.CacheAudit, CacheKey: strings.Repeat("ab", 32),
			AuditOutcome: api.AuditMismatch, AuditDetail: "stored result simulated 1003 cycles, the re-run 1000",
		}},
	}
	var output bytes.Buffer
	printJobDetail(&output, detail)
	text := output.String()
	for _, want := range []string{"cache       audit", "cache key   " + strings.Repeat("ab", 32), "audit       mismatch: stored result simulated 1003 cycles"} {
		if !strings.Contains(text, want) {
			t.Errorf("job detail lacks %q:\n%s", want, text)
		}
	}
}

// A flaky job failed and then passed when run again. It is reported, but it
// does not stop a merge: the exit status stays zero.
func TestFlakyJobsDoNotMakeTheExitStatusNonZero(t *testing.T) {
	flakyOnly := api.RegressionStatus{Jobs: 10, Done: 10, Passed: 9, Flaky: 1, Finished: true}
	if got := exitCodeForStatus(flakyOnly); got != exitOK {
		t.Errorf("exit code with 9 passed and 1 flaky: %d, want %d", got, exitOK)
	}
	flakyAndFailed := api.RegressionStatus{Jobs: 10, Done: 10, Passed: 8, Flaky: 1, Failed: 1, Finished: true}
	if got := exitCodeForStatus(flakyAndFailed); got != exitFailed {
		t.Errorf("exit code with a real failure next to a flaky job: %d, want %d", got, exitFailed)
	}
}

func TestStatusOutputShowsFlakyJobsAndReruns(t *testing.T) {
	var output bytes.Buffer
	printStatus(&output, api.RegressionStatus{
		ID: 3, Name: "n", Priority: "nightly", Jobs: 20, Done: 20, Passed: 16, Failed: 2, Flaky: 2, Finished: true,
		MaxReruns: 2, Reruns: 6,
	})
	text := output.String()
	for _, want := range []string{"16 passed, 2 failed, 2 flaky, 0 errors", "reruns          6 (a failing job is run again up to 2 times"} {
		if !strings.Contains(text, want) {
			t.Errorf("status output lacks %q:\n%s", want, text)
		}
	}

	var off bytes.Buffer
	printStatus(&off, api.RegressionStatus{ID: 3, Jobs: 1, Done: 1, Passed: 1, Finished: true})
	if !strings.Contains(off.String(), "reruns          off") {
		t.Errorf("status of a regression without reruns:\n%s", off.String())
	}
}

func TestTriageOutputShowsEachGroupWithAnExample(t *testing.T) {
	groups := []api.FailureGroup{
		{
			Signature: "dea5e0c3ca848178", FailureKind: "cpu_trap",
			NormalizedMessage: "%Error: [soc_tb] CPU trap at cycle <n> pc=<hex> insn=<hex>",
			Jobs:              5, Failed: 4, Flaky: 1, Tests: []string{"rand_alu", "rand_mix"},
			ExampleJobID: 204, ExampleTest: "rand_mix", ExampleSeed: 1,
		},
		{
			Signature: "0123456789abcdef", FailureKind: "build_failed",
			NormalizedMessage: "%Error: [harness] model build failed",
			Jobs:              1, Errors: 1, Tests: []string{"sha_multi"},
			ExampleJobID: 210, ExampleTest: "sha_multi", ExampleSeed: 3,
		},
	}
	var output bytes.Buffer
	printFailureGroups(&output, 7, groups)
	text := output.String()
	for _, want := range []string{
		"regression 7: 6 jobs did not pass cleanly, for 2 distinct reasons",
		"dea5e0c3ca848178  cpu_trap  5 jobs (4 failed, 1 flaky)",
		"%Error: [soc_tb] CPU trap at cycle <n> pc=<hex> insn=<hex>",
		"tests:   rand_alu, rand_mix",
		"example: job 204, rand_mix seed 1; see its log with: tidepool log 204",
		"0123456789abcdef  build_failed  1 job (1 error)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("triage output lacks %q:\n%s", want, text)
		}
	}

	var empty bytes.Buffer
	printFailureGroups(&empty, 7, nil)
	if !strings.Contains(empty.String(), "no failures") {
		t.Errorf("triage output for a clean regression: %q", empty.String())
	}
}

func TestTestsOutputShowsTheFlakinessRate(t *testing.T) {
	var output bytes.Buffer
	printTestStats(&output, []api.TestStats{
		{Test: "rand_alu", Runs: 40, Passed: 37, Failed: 2, Flaky: 1, FlakyRate: 0.025, CacheHits: 60},
		{Test: "sha_multi", Runs: 25, Passed: 25},
	})
	lines := strings.Split(output.String(), "\n")
	if len(lines) < 3 {
		t.Fatalf("output too short:\n%s", output.String())
	}
	if fields := strings.Fields(lines[1]); len(fields) != 8 || fields[0] != "rand_alu" || fields[1] != "40" || fields[4] != "1" || fields[5] != "2.5%" || fields[7] != "60" {
		t.Errorf("row of rand_alu: %q", lines[1])
	}
	if fields := strings.Fields(lines[2]); len(fields) != 8 || fields[5] != "0.0%" {
		t.Errorf("row of sha_multi: %q", lines[2])
	}
	if !strings.Contains(output.String(), "flaky rate = flaky / runs") {
		t.Error("the output does not say how the rate is defined")
	}
}
