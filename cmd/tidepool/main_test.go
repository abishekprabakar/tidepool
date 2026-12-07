package main

import (
	"bytes"
	"context"
	"flag"
	"io"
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
