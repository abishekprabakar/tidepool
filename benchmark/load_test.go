package main

import "testing"

// Two samples as macOS top prints them with "-l 2 -n 3 -o cpu -stats
// command,cpu". The first sample covers the time since boot and is ignored.
const topOutput = `Processes: 648 total, 3 running, 645 sleeping, 5307 threads
2026/12/07 02:03:14
Load Avg: 4.07, 5.81, 5.24
CPU usage: 6.10% user, 11.20% sys, 82.70% idle
SharedLibs: 321M resident, 65M data, 44M linkedit.

COMMAND          %CPU
kernel_task      0.0
bluetoothd       0.0
launchd          0.0
Processes: 648 total, 3 running, 645 sleeping, 5307 threads
2026/12/07 02:03:16
Load Avg: 4.07, 5.81, 5.24
CPU usage: 13.19% user, 3.25% sys, 83.55% idle
SharedLibs: 321M resident, 65M data, 44M linkedit.

COMMAND          %CPU
top              99.0
Google Chrome He 95.7
kernel_task      11.8
`

func TestParseTopReadsTheLastSample(t *testing.T) {
	load := parseTop(topOutput)
	if !load.Known {
		t.Fatal("the load was not read")
	}
	if load.IdlePercent != 83.55 {
		t.Errorf("idle = %v, want 83.55, from the second sample", load.IdlePercent)
	}
	// top itself is skipped, and a name with spaces is kept whole.
	if load.BusiestProcess != "Google Chrome He" || load.BusiestPercent != 95.7 {
		t.Errorf("busiest process = %q at %v, want Google Chrome He at 95.7", load.BusiestProcess, load.BusiestPercent)
	}
}

func TestParseTopOfSomethingElseIsNotKnown(t *testing.T) {
	for _, output := range []string{"", "top: command not found", "CPU usage: no numbers here"} {
		if load := parseTop(output); load.Known {
			t.Errorf("parseTop(%q) = %+v, want not known", output, load)
		}
	}
}

func TestLoadDescription(t *testing.T) {
	if got := (Load{}).describe(); got != "not recorded" {
		t.Errorf("unknown load = %q", got)
	}
	load := Load{Known: true, IdlePercent: 83.55, BusiestProcess: "BTLEServer", BusiestPercent: 95.7, MemoryFreePercent: 38}
	want := "84% of the processors idle, busiest process `BTLEServer` at 96% of one core, 38% of memory free"
	if got := load.describe(); got != want {
		t.Errorf("describe = %q, want %q", got, want)
	}
}
