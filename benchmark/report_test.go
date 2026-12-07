package main

import (
	"strings"
	"testing"
)

func TestRatioRoundsALargeRatioToTheNearestTen(t *testing.T) {
	cases := map[float64]string{
		3.44:   "3.4x",
		6.686:  "6.7x",
		99.94:  "99.9x",
		558.4:  "about 560x",
		1204.0: "about 1200x",
	}
	for value, want := range cases {
		if got := ratio(value); got != want {
			t.Errorf("ratio(%v) = %q, want %q", value, got, want)
		}
	}
}

func TestSecondsAddsMinutesToALongDuration(t *testing.T) {
	if got := seconds(3.6); got != "3.6 s" {
		t.Errorf("seconds(3.6) = %q", got)
	}
	if got := seconds(2012.372); got != "2012.4 s (33.5 min)" {
		t.Errorf("seconds(2012.372) = %q", got)
	}
}

func TestMachineDescriptionSaysWhenThePowerSourceIsNotKnown(t *testing.T) {
	machine := Environment{CPU: "Apple M5", Cores: 10, MemoryGB: "16", OS: "macOS 26.5.1", Docker: "Docker 29.7.2", GoVersion: "go1.27.2"}
	want := "Apple M5, 10 cores, 16 GB of memory, macOS 26.5.1, power source not recorded. Docker 29.7.2. go1.27.2."
	if got := machine.describe(); got != want {
		t.Errorf("describe = %q, want %q", got, want)
	}

	machine.CoreKinds = "4 super and 6 efficiency"
	machine.Power = "mains"
	want = "Apple M5, 10 cores (4 super and 6 efficiency), 16 GB of memory, macOS 26.5.1, on mains power. Docker 29.7.2. go1.27.2."
	if got := machine.describe(); got != want {
		t.Errorf("describe = %q, want %q", got, want)
	}

	// The code that was measured is named when it was recorded.
	machine.Commit = "0123456789ab"
	if got := machine.describe(); got != want+" tidepool at commit 0123456789ab." {
		t.Errorf("describe with a commit = %q", got)
	}
}

// The commit of this checkout can be read, and the benchmark's own result
// files do not count as changes to it.
func TestMeasuredCommitNamesTheCheckout(t *testing.T) {
	commit := measuredCommit()
	if commit == "" {
		t.Skip("not in a git checkout")
	}
	hash, _, _ := strings.Cut(commit, " ")
	if len(hash) != 12 {
		t.Errorf("measuredCommit = %q, want a 12-character commit id first", commit)
	}
}

// The run shown in a column of the breakdown is the one with the median
// wall-clock, not the first one.
func TestMedianRunIsTheRunWithTheMedianWallClock(t *testing.T) {
	config := configuration{runs: []TidepoolRun{
		{ElapsedSeconds: 4.1, Jobs: 1},
		{ElapsedSeconds: 3.6, Jobs: 2},
		{ElapsedSeconds: 3.5, Jobs: 3},
	}}
	if got := medianRun(config); got.Jobs != 2 {
		t.Errorf("median run is the one of %.1f s, want the one of 3.6 s", got.ElapsedSeconds)
	}
	// With two runs, the lower one.
	config.runs = config.runs[:2]
	if got := medianRun(config); got.Jobs != 2 {
		t.Errorf("median run of two is the one of %.1f s, want the one of 3.6 s", got.ElapsedSeconds)
	}
}
