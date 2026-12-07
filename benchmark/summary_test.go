package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplaceSummaryChangesOnlyWhatIsBetweenTheMarkers(t *testing.T) {
	document := "# Title\n\nbefore\n\n" + summaryBegin + "\nold table\n" + summaryEnd + "\n\nafter\n"
	updated, err := replaceSummary(document, "new table\n")
	if err != nil {
		t.Fatal(err)
	}
	want := "# Title\n\nbefore\n\n" + summaryBegin + "\nnew table\n" + summaryEnd + "\n\nafter\n"
	if updated != want {
		t.Errorf("replaceSummary:\n got  %q\n want %q", updated, want)
	}

	// Doing it again changes nothing.
	again, err := replaceSummary(updated, "new table\n")
	if err != nil || again != updated {
		t.Errorf("a second replacement changed the document: %q, %v", again, err)
	}

	between, err := currentSummary(updated)
	if err != nil || between != "new table\n" {
		t.Errorf("currentSummary = %q, %v", between, err)
	}
}

// A README without the markers, or with them twice or in the wrong order, is
// left alone: there is no place in it that was chosen for the table.
func TestReplaceSummaryRefusesADocumentWithoutOnePairOfMarkers(t *testing.T) {
	documents := []string{
		"no markers at all\n",
		summaryBegin + "\nonly the first\n",
		"only the second\n" + summaryEnd + "\n",
		summaryEnd + "\nthe wrong way round\n" + summaryBegin + "\n",
		summaryBegin + "\n" + summaryEnd + "\n" + summaryBegin + "\n" + summaryEnd + "\n",
	}
	for _, document := range documents {
		if _, err := replaceSummary(document, "table\n"); err == nil {
			t.Errorf("replaceSummary accepted %q", document)
		}
	}
}

func TestUpdateReadmeRewritesTheFileInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "README.md")
	original := "intro\n" + summaryBegin + "\n" + summaryEnd + "\nrest\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := updateReadme(path, "table\n"); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "intro\n" + summaryBegin + "\ntable\n" + summaryEnd + "\nrest\n"; string(content) != want {
		t.Errorf("the README is %q, want %q", content, want)
	}

	// A README without markers is an error and is not touched.
	plain := filepath.Join(t.TempDir(), "README.md")
	if err := os.WriteFile(plain, []byte("no markers\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := updateReadme(plain, "table\n"); err == nil {
		t.Error("updateReadme accepted a README without markers")
	}
	content, _ = os.ReadFile(plain)
	if string(content) != "no markers\n" {
		t.Errorf("the README without markers was changed to %q", content)
	}
}

func TestReadmeSummaryWithoutAMeasurementSaysSo(t *testing.T) {
	summary := readmeSummary(BaselineFile{}, false, nil)
	if !strings.Contains(summary, "has not been measured") {
		t.Errorf("summary without results = %q", summary)
	}
}

// The numbers in the README are the ones in benchmark/results/. If this test
// fails, the results changed and the README did not: "make benchmark-report"
// rewrites both it and RESULTS.md.
func TestTheReadmeShowsTheResultsInTheRepository(t *testing.T) {
	var baseline BaselineFile
	haveBaseline, err := readJSON(filepath.Join("results", "baseline.json"), &baseline)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join("results", "tidepool-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	var repetitions []TidepoolFile
	for _, path := range paths {
		var file TidepoolFile
		if _, err := readJSON(path, &file); err != nil {
			t.Fatal(err)
		}
		repetitions = append(repetitions, file)
	}
	want := readmeSummary(baseline, haveBaseline, repetitions)

	readme, err := os.ReadFile(filepath.Join("..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := currentSummary(string(readme))
	if err != nil {
		t.Fatalf("README.md: %v", err)
	}
	if got != want {
		t.Errorf("the benchmark table in README.md is not what the results give; run \"make benchmark-report\"\n got:\n%s\n want:\n%s", got, want)
	}
}
