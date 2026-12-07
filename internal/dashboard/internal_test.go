package dashboard

import (
	"testing"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
)

func TestFormatCount(t *testing.T) {
	cases := map[int]string{
		0: "0", 7: "7", 999: "999", 1000: "1,000", 12345: "12,345",
		1234567: "1,234,567", -1234: "-1,234",
	}
	for input, want := range cases {
		if got := formatCount(input); got != want {
			t.Errorf("formatCount(%d) = %q, want %q", input, got, want)
		}
	}
}

func TestFormatDuration(t *testing.T) {
	cases := []struct {
		seconds float64
		want    string
	}{
		{0, "0 s"},
		{-1, "0 s"},
		{0.004, "4 ms"},
		{0.75, "750 ms"},
		{0.9996, "1.00 s"}, // never "1000 ms"
		{1.234, "1.23 s"},
		{12.34, "12.3 s"},
		{59.94, "59.9 s"},
		{60, "1m 00s"},
		{312.4, "5m 12s"},
		{3599.6, "1h 00m"}, // never "60m 00s"
		{3780, "1h 03m"},
		{39600, "11h 00m"},
	}
	for _, c := range cases {
		if got := formatDuration(c.seconds); got != c.want {
			t.Errorf("formatDuration(%v) = %q, want %q", c.seconds, got, c.want)
		}
	}
}

func TestFormatRatio(t *testing.T) {
	if got := formatRatio(1, 3); got != "33.3%" {
		t.Errorf("formatRatio(1, 3) = %q", got)
	}
	if got := formatRatio(0, 0); got != "–" {
		t.Errorf("formatRatio(0, 0) = %q, want a dash: there is nothing to take a share of", got)
	}
}

// A share that is not nothing must not be printed as nothing, and a share
// that is not everything must not be printed as everything.
func TestFormatPercentNeverRoundsToNothingOrEverything(t *testing.T) {
	cases := []struct {
		share float64
		want  string
	}{
		{0, "0.0%"},
		{0.0001, "<0.1%"}, // one flaky run in ten thousand
		{0.0005, "0.1%"},
		{0.333, "33.3%"},
		{0.9994, "99.9%"},
		{0.9999, ">99.9%"}, // one miss in ten thousand
		{1, "100.0%"},
	}
	for _, c := range cases {
		if got := formatPercent(c.share); got != c.want {
			t.Errorf("formatPercent(%v) = %q, want %q", c.share, got, c.want)
		}
	}
}

// The figures that say "nothing" are dimmed on the pages. Every way a zero
// is written has to be recognised, and nothing else.
func TestIsQuiet(t *testing.T) {
	quiet := []string{
		formatCount(0),
		formatPercent(0),
		formatRatio(0, 5),
		formatRatio(0, 0), // the dash for "nothing to take a share of"
		formatDuration(0),
	}
	for _, text := range quiet {
		if !isQuiet(text) {
			t.Errorf("isQuiet(%q) = false, want true", text)
		}
	}
	loud := []string{
		formatCount(1), formatCount(10), formatCount(1000),
		formatPercent(0.0001), formatPercent(1),
		formatDuration(0.0004), // "0 ms": too short to print, but not nothing
		formatDuration(1),
		"off", "miss", "",
	}
	for _, text := range loud {
		if isQuiet(text) {
			t.Errorf("isQuiet(%q) = true, want false", text)
		}
	}
}

func TestFormatAgo(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		before time.Duration
		want   string
	}{
		{-5 * time.Second, "just now"}, // a clock that is slightly ahead
		{12 * time.Second, "12 s ago"},
		{5 * time.Minute, "5 min ago"},
		{3 * time.Hour, "3 h ago"},
		{72 * time.Hour, "3 days ago"},
	}
	for _, c := range cases {
		if got := formatAgo(now.Add(-c.before), now); got != c.want {
			t.Errorf("formatAgo(%v before) = %q, want %q", c.before, got, c.want)
		}
	}
}

func TestShortHash(t *testing.T) {
	if got := shortHash("0123456789abcdef0123"); got != "0123456789ab" {
		t.Errorf("shortHash = %q", got)
	}
	if got := shortHash("short"); got != "short" {
		t.Errorf("shortHash of a short value = %q", got)
	}
}

// The parts of a progress bar follow each other without gaps and add up to
// the whole bar.
func TestProgressBarPartsAddUp(t *testing.T) {
	status := api.RegressionStatus{Jobs: 200, Passed: 150, Flaky: 2, Failed: 8, Errors: 0, Leased: 4, Queued: 36}
	bar := progressBar(status)

	wantKinds := []string{"pass", "flaky", "fail", "error", "running", "queued"}
	if len(bar) != len(wantKinds) {
		t.Fatalf("%d parts, want %d", len(bar), len(wantKinds))
	}
	expectedStart := 0.0
	for index, part := range bar {
		if part.Kind != wantKinds[index] {
			t.Errorf("part %d is %q, want %q", index, part.Kind, wantKinds[index])
		}
		if difference := part.Start - expectedStart; difference < -1e-9 || difference > 1e-9 {
			t.Errorf("part %q starts at %v, want %v", part.Kind, part.Start, expectedStart)
		}
		expectedStart += part.Width
	}
	if expectedStart < 99.999 || expectedStart > 100.001 {
		t.Errorf("the parts cover %v%% of the bar", expectedStart)
	}
	if bar[0].Width != 75 {
		t.Errorf("150 of 200 passed is %v%% of the bar, want 75", bar[0].Width)
	}
}

func TestProgressBarOfARegressionWithoutJobs(t *testing.T) {
	for _, part := range progressBar(api.RegressionStatus{}) {
		if part.Width != 0 || part.Start != 0 {
			t.Errorf("part %q has width %v at %v", part.Kind, part.Width, part.Start)
		}
	}
}

func TestHitRate(t *testing.T) {
	// An audited job found a result in the cache: it counts as a hit.
	status := api.RegressionStatus{CacheHits: 6, CacheAudited: 2, CacheMisses: 2, CacheBypassed: 50}
	if got := hitRate(status); got != "80.0%" {
		t.Errorf("hitRate = %q, want 80.0%%", got)
	}
	// A regression that bypasses the cache has no rate, not a rate of zero.
	if got := hitRate(api.RegressionStatus{CacheBypassed: 10}); got != "–" {
		t.Errorf("hitRate without lookups = %q", got)
	}
}

func TestRegressionKind(t *testing.T) {
	cases := []struct {
		status api.RegressionStatus
		want   string
	}{
		{api.RegressionStatus{Finished: false, Failed: 3}, kindRunning},
		{api.RegressionStatus{Finished: true, Passed: 10}, kindPass},
		{api.RegressionStatus{Finished: true, Passed: 9, Flaky: 1}, kindFlaky},
		{api.RegressionStatus{Finished: true, Flaky: 1, Errors: 1}, kindError},
		{api.RegressionStatus{Finished: true, Flaky: 1, Errors: 1, Failed: 1}, kindFail},
	}
	for _, c := range cases {
		if got := regressionKind(c.status); got != c.want {
			t.Errorf("regressionKind(%+v) = %q, want %q", c.status, got, c.want)
		}
	}
}

func TestJobListURL(t *testing.T) {
	cases := []struct {
		show, signature string
		offset          int
		want            string
	}{
		{"", "", 0, "/regressions/7"},
		{"fail", "", 0, "/regressions/7?show=fail"},
		{"", "dea5e0c3ca848178", 50, "/regressions/7?offset=50&signature=dea5e0c3ca848178"},
		{"a b&c", "", 0, "/regressions/7?show=a+b%26c"}, // whatever is asked for is encoded
	}
	for _, c := range cases {
		if got := jobListURL("/regressions/7", c.show, c.signature, c.offset); got != c.want {
			t.Errorf("jobListURL(%q, %q, %d) = %q, want %q", c.show, c.signature, c.offset, got, c.want)
		}
	}
	if got := liveURL("/regressions/7", "", "", 0); got != "/regressions/7?fragment=1" {
		t.Errorf("liveURL = %q", got)
	}
	if got := liveURL("/regressions/7", "fail", "", 0); got != "/regressions/7?show=fail&fragment=1" {
		t.Errorf("liveURL with a filter = %q", got)
	}
}

func TestPaginate(t *testing.T) {
	first := paginate("/regressions/7", "", "", 0, 50, 120)
	if first.First != 1 || first.Last != 50 || first.Total != 120 {
		t.Errorf("first page: %+v", first)
	}
	if first.PreviousURL != "" || first.NextURL != "/regressions/7?offset=50#jobs" {
		t.Errorf("first page links: %+v", first)
	}

	last := paginate("/regressions/7", "fail", "", 100, 20, 120)
	if last.First != 101 || last.Last != 120 {
		t.Errorf("last page: %+v", last)
	}
	if last.NextURL != "" || last.PreviousURL != "/regressions/7?offset=50&show=fail#jobs" {
		t.Errorf("last page links: %+v", last)
	}

	// An offset that is not a multiple of the page size still goes back to
	// the start and not before it.
	odd := paginate("/regressions/7", "", "", 20, 50, 120)
	if odd.PreviousURL != "/regressions/7#jobs" {
		t.Errorf("previous of offset 20 = %q", odd.PreviousURL)
	}
}

func TestSplitLog(t *testing.T) {
	lines := splitLog("[harness] started\r\n[soc_tb] reset\n%Error: [soc_tb] CPU trap\n\n[soc_tb] FAIL\n")
	want := []logLine{
		{Number: 1, Text: "[harness] started", Kind: "harness"},
		{Number: 2, Text: "[soc_tb] reset"},
		{Number: 3, Text: "%Error: [soc_tb] CPU trap", Kind: "error"},
		{Number: 4, Text: ""},
		{Number: 5, Text: "[soc_tb] FAIL"},
	}
	if len(lines) != len(want) {
		t.Fatalf("%d lines, want %d: %+v", len(lines), len(want), lines)
	}
	for index := range want {
		if lines[index] != want[index] {
			t.Errorf("line %d = %+v, want %+v", index+1, lines[index], want[index])
		}
	}
	if got := splitLog(""); got != nil {
		t.Errorf("an empty log has lines: %+v", got)
	}
}

func TestGroupRowsKeepsTheLargestGroups(t *testing.T) {
	var groups []api.FailureGroup
	for index := 0; index < groupsListed+3; index++ {
		groups = append(groups, api.FailureGroup{Signature: "sig", Jobs: 40 - index})
	}
	rows, more := groupRows("/regressions/7", groups)
	if len(rows) != groupsListed || more != 3 {
		t.Fatalf("%d rows and %d more, want %d and 3", len(rows), more, groupsListed)
	}
	if rows[0].Share != 100 {
		t.Errorf("the largest group's bar is %v%% long, want 100", rows[0].Share)
	}
	if rows[1].Share >= 100 || rows[1].Share <= 0 {
		t.Errorf("the second group's bar is %v%% long", rows[1].Share)
	}

	none, more := groupRows("/regressions/7", nil)
	if len(none) != 0 || more != 0 {
		t.Errorf("no groups gave %d rows and %d more", len(none), more)
	}
}
