package main

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Load is what else the machine was doing just before a measurement
// started. A benchmark on a laptop shares the machine with whatever else is
// running, and the report says what that was instead of assuming nothing.
type Load struct {
	// Known is false where the load could not be read (only macOS is
	// supported), and the other fields are then empty.
	Known bool `json:"known"`
	// IdlePercent is the share of all processors that was idle, over the
	// sample.
	IdlePercent float64 `json:"idle_percent"`
	// BusiestProcess used the most processor time in the sample:
	// BusiestPercent of one core.
	BusiestProcess string  `json:"busiest_process,omitempty"`
	BusiestPercent float64 `json:"busiest_percent,omitempty"`
	// MemoryFreePercent is what the system reports as free memory, where it
	// does (0 if not known).
	MemoryFreePercent float64 `json:"memory_free_percent,omitempty"`
}

// How long the processors are watched, and how long before that the machine
// is left alone: the sample is taken right after the containers were started
// or this program was compiled, and that work should not be counted as
// somebody else's.
const (
	loadSampleSeconds = 5
	loadSettleSeconds = 5
)

// measureLoad samples the machine. It never fails: a machine whose load
// cannot be read gives a Load with Known false.
func measureLoad() Load {
	if runtime.GOOS != "darwin" {
		return Load{}
	}
	time.Sleep(loadSettleSeconds * time.Second)
	// Two samples: the first one top prints covers the time since boot, the
	// second covers the interval between them.
	output := commandOutput("top", "-l", "2", "-s", strconv.Itoa(loadSampleSeconds), "-n", "3", "-o", "cpu", "-stats", "command,cpu")
	load := parseTop(output)
	if !load.Known {
		return load
	}
	pressure := commandOutput("memory_pressure")
	for _, line := range strings.Split(pressure, "\n") {
		const prefix = "System-wide memory free percentage:"
		if strings.HasPrefix(line, prefix) {
			text := strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(line, prefix)), "%")
			if value, err := strconv.ParseFloat(text, 64); err == nil {
				load.MemoryFreePercent = value
			}
		}
	}
	return load
}

// parseTop reads the last sample in the output of macOS top: the idle share
// from its "CPU usage" line and the first process of its table that is not
// top itself.
func parseTop(output string) Load {
	lines := strings.Split(output, "\n")
	lastUsage := -1
	for index, line := range lines {
		if strings.HasPrefix(line, "CPU usage:") {
			lastUsage = index
		}
	}
	if lastUsage < 0 {
		return Load{}
	}

	load := Load{}
	// "CPU usage: 13.19% user, 3.25% sys, 83.55% idle"
	for _, part := range strings.Split(strings.TrimPrefix(lines[lastUsage], "CPU usage:"), ",") {
		fields := strings.Fields(part)
		if len(fields) == 2 && fields[1] == "idle" {
			value, err := strconv.ParseFloat(strings.TrimSuffix(fields[0], "%"), 64)
			if err != nil {
				return Load{}
			}
			load.IdlePercent = value
			load.Known = true
		}
	}
	if !load.Known {
		return Load{}
	}

	// The process table follows a "COMMAND %CPU" header, busiest first. A
	// command name can contain spaces; the last field is the percentage.
	inTable := false
	for _, line := range lines[lastUsage:] {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "COMMAND" {
			inTable = true
			continue
		}
		if !inTable || len(fields) < 2 {
			continue
		}
		name := strings.Join(fields[:len(fields)-1], " ")
		percent, err := strconv.ParseFloat(fields[len(fields)-1], 64)
		if err != nil || name == "top" {
			continue
		}
		load.BusiestProcess = name
		load.BusiestPercent = percent
		break
	}
	return load
}

// describe writes a load as part of a sentence.
func (l Load) describe() string {
	if !l.Known {
		return "not recorded"
	}
	text := fmt.Sprintf("%.0f%% of the processors idle", l.IdlePercent)
	if l.BusiestProcess != "" {
		text += fmt.Sprintf(", busiest process `%s` at %.0f%% of one core", l.BusiestProcess, l.BusiestPercent)
	}
	if l.MemoryFreePercent > 0 {
		text += fmt.Sprintf(", %.0f%% of memory free", l.MemoryFreePercent)
	}
	return text
}

// runLoad prints the machine's load as one line of JSON, for a script to
// hand to a later subcommand: the sequential baseline is run by the script,
// so the script has to take the sample before it starts.
func runLoad() error {
	encoded, err := json.Marshal(measureLoad())
	if err != nil {
		return err
	}
	fmt.Println(string(encoded))
	return nil
}
