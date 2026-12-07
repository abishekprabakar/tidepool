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
