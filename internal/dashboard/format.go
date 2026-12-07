package dashboard

import (
	"fmt"
	"strings"
	"time"
)

// formatCount writes a count with a comma between groups of three digits.
func formatCount(count int) string {
	text := fmt.Sprintf("%d", count)
	negative := strings.HasPrefix(text, "-")
	if negative {
		text = text[1:]
	}
	var groups []string
	for len(text) > 3 {
		groups = append([]string{text[len(text)-3:]}, groups...)
		text = text[:len(text)-3]
	}
	groups = append([]string{text}, groups...)
	joined := strings.Join(groups, ",")
	if negative {
		return "-" + joined
	}
	return joined
}

// formatDuration writes a number of seconds the way a person would say it:
// milliseconds below a second, seconds below a minute, then minutes and
// hours.
func formatDuration(seconds float64) string {
	// Each limit is where the rounded text would reach the next unit, so
	// that 0.9996 s is written "1.00 s" and not "1000 ms".
	switch {
	case seconds <= 0:
		return "0 s"
	case seconds < 0.9995:
		return fmt.Sprintf("%.0f ms", seconds*1000)
	case seconds < 9.995:
		return fmt.Sprintf("%.2f s", seconds)
	case seconds < 59.95:
		return fmt.Sprintf("%.1f s", seconds)
	}
	wholeSeconds := int(seconds + 0.5)
	if wholeSeconds < 3600 {
		return fmt.Sprintf("%dm %02ds", wholeSeconds/60, wholeSeconds%60)
	}
	wholeMinutes := (wholeSeconds + 30) / 60
	return fmt.Sprintf("%dh %02dm", wholeMinutes/60, wholeMinutes%60)
}

// formatPercent writes a share between 0 and 1 as a percentage with one
// decimal place. A share that is not nothing is never written "0.0%", and a
// share that is not everything is never written "100.0%": one flaky run in
// ten thousand is "<0.1%".
func formatPercent(share float64) string {
	text := fmt.Sprintf("%.1f%%", 100*share)
	if share > 0 && text == "0.0%" {
		return "<0.1%"
	}
	if share < 1 && text == "100.0%" {
		return ">99.9%"
	}
	return text
}

// isQuiet reports whether a formatted figure says "nothing": a zero count,
// a zero percentage, a zero duration, or the dash that stands for a value
// that does not exist. The pages print such figures dimmed, so that the
// figures that do say something stand out, and all of them go through this
// one function so that every zero on a page looks the same.
func isQuiet(text string) bool {
	switch text {
	case "0", "0.0%", "0 s", "–":
		return true
	}
	return false
}

// formatRatio writes part/whole as a percentage, or a dash if there is no
// whole to take a share of.
func formatRatio(part int, whole int) string {
	if whole == 0 {
		return "–"
	}
	return formatPercent(float64(part) / float64(whole))
}

// formatTime writes a point in time in UTC, to the second.
func formatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05") + " UTC"
}

// formatAgo says how long before now a point in time was.
func formatAgo(t time.Time, now time.Time) string {
	elapsed := now.Sub(t)
	switch {
	case elapsed < 0:
		return "just now"
	case elapsed < time.Minute:
		return fmt.Sprintf("%d s ago", int(elapsed.Seconds()))
	case elapsed < time.Hour:
		return fmt.Sprintf("%d min ago", int(elapsed.Minutes()))
	case elapsed < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(elapsed.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(elapsed.Hours()/24))
	}
}

// shortHash returns the first twelve characters of a hash, enough to tell
// two apart on screen. The full value is always available by hovering.
func shortHash(hash string) string {
	const shown = 12
	if len(hash) <= shown {
		return hash
	}
	return hash[:shown]
}
