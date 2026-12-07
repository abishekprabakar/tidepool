package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The README shows the main benchmark's result as a short table. That table
// is not typed into the README: the report command writes it, between these
// two markers, from the same result files as RESULTS.md. A measured number
// then has one source, and a new measurement cannot leave an old number
// standing in the README.
const (
	summaryBegin = "<!-- benchmark-summary:begin -->"
	summaryEnd   = "<!-- benchmark-summary:end -->"
)

// speedup says how many times faster a run was than the sequential one. Both
// times are rounded to what the tables print before they are divided, so the
// ratio agrees with the numbers next to it.
func speedup(baselineWall float64, wall float64) string {
	return ratio(roundToTenth(baselineWall)/roundToTenth(wall)) + " faster"
}

// readmeSummary returns the text between the markers: the table, or a note
// that the main benchmark has not been measured.
func readmeSummary(baseline BaselineFile, haveBaseline bool, repetitions []TidepoolFile) string {
	if !haveBaseline || len(baseline.Runs) == 0 || len(repetitions) == 0 {
		return "The main benchmark has not been measured yet: `make benchmark`.\n"
	}

	var baselineWalls []float64
	for _, run := range baseline.Runs {
		baselineWalls = append(baselineWalls, run.WallSeconds)
	}
	baselineWall := median(baselineWalls)

	var coldWalls, editWalls, sameWalls []float64
	for _, repetition := range repetitions {
		coldWalls = append(coldWalls, repetition.Cold.ElapsedSeconds)
		editWalls = append(editWalls, repetition.WarmAfterEdit.ElapsedSeconds)
		sameWalls = append(sameWalls, repetition.WarmUnchanged.ElapsedSeconds)
	}
	first := repetitions[0]
	workers := first.Cold.Metrics.Workers
	jobs := first.Cold.Jobs

	var text strings.Builder
	fmt.Fprintf(&text, "| One regression of %s jobs, about one second of simulation each | Wall-clock | Against (a) |\n", thousands(jobs))
	fmt.Fprintln(&text, "|---|---|---|")
	fmt.Fprintf(&text, "| (a) One job after another, no cache | %s | 1.0x |\n", seconds(baselineWall))
	fmt.Fprintf(&text, "| (b) tidepool, %d workers, empty cache | %s | %s |\n",
		workers, seconds(median(coldWalls)), speedup(baselineWall, median(coldWalls)))
	fmt.Fprintf(&text, "| (c) tidepool, %d workers, after an edit to one RTL file that %s of the jobs depend on | %s | %s |\n",
		workers, thousands(first.WarmAfterEdit.CacheMisses), seconds(median(editWalls)), speedup(baselineWall, median(editWalls)))
	fmt.Fprintf(&text, "| (d) tidepool, %d workers, nothing changed | %s | %s |\n",
		workers, seconds(median(sameWalls)), speedup(baselineWall, median(sameWalls)))
	fmt.Fprintln(&text)
	fmt.Fprintf(&text, "Measured on %s on one machine (%s, %d cores). (b), (c) and (d) are medians of %d runs;\n",
		first.Environment.MeasuredAt, first.Environment.CPU, first.Environment.Cores, len(repetitions))
	fmt.Fprintf(&text, "(a) was run %s. What the machine was doing at the time, where the time went, and\n", times(len(baseline.Runs)))
	fmt.Fprintln(&text, "why (b) is not four times faster are in [benchmark/RESULTS.md](benchmark/RESULTS.md).")
	if first.Environment.Commit != "" {
		fmt.Fprintf(&text, "The code measured was commit %s.\n", first.Environment.Commit)
	} else {
		fmt.Fprintln(&text, "The commit that was measured was not recorded.")
	}
	return text.String()
}

// replaceSummary returns the document with the text between the two markers
// replaced. The markers stay. It is an error if they are not both there, in
// order, exactly once: the README would otherwise be changed in a place
// nobody chose.
func replaceSummary(document string, summary string) (string, error) {
	if strings.Count(document, summaryBegin) != 1 || strings.Count(document, summaryEnd) != 1 {
		return "", fmt.Errorf("the markers %s and %s must each appear exactly once", summaryBegin, summaryEnd)
	}
	begin := strings.Index(document, summaryBegin)
	end := strings.Index(document, summaryEnd)
	if end < begin {
		return "", errors.New("the end marker comes before the begin marker")
	}
	return document[:begin] + summaryBegin + "\n" + summary + document[end:], nil
}

// currentSummary returns what is between the markers of a document now.
func currentSummary(document string) (string, error) {
	begin := strings.Index(document, summaryBegin)
	end := strings.Index(document, summaryEnd)
	if begin < 0 || end < begin {
		return "", errors.New("the document has no benchmark summary markers")
	}
	return strings.TrimPrefix(document[begin+len(summaryBegin):end], "\n"), nil
}

// updateReadme rewrites the summary in the README at path. The file is
// replaced in one step, so a failure leaves the old README whole.
func updateReadme(path string, summary string) error {
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	updated, err := replaceSummary(string(content), summary)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if updated == string(content) {
		return nil
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".readme-*")
	if err != nil {
		return err
	}
	_, writeErr := temp.WriteString(updated)
	closeErr := temp.Close()
	if writeErr != nil || closeErr != nil {
		os.Remove(temp.Name())
		return errors.Join(writeErr, closeErr)
	}
	if err := os.Chmod(temp.Name(), 0o644); err != nil {
		os.Remove(temp.Name())
		return err
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		os.Remove(temp.Name())
		return err
	}
	return nil
}
