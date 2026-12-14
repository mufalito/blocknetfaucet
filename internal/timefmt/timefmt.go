package timefmt

import "fmt"

// Humanize formats an elapsed duration in seconds as "just now", "5m ago",
// "2h 5m ago", or "1d 3h ago".
func Humanize(seconds int64) string {
	if seconds < 0 {
		seconds = 0
	}
	if seconds < 60 {
		return "just now"
	}
	if seconds < 3600 {
		return fmt.Sprintf("%dm ago", seconds/60)
	}
	if seconds < 86400 {
		return fmt.Sprintf("%dh %dm ago", seconds/3600, (seconds%3600)/60)
	}
	return fmt.Sprintf("%dd %dh ago", seconds/86400, (seconds%86400)/3600)
}

// FormatHM formats a cooldown remainder as "Xh Ym".
func FormatHM(seconds int64) string {
	if seconds < 0 {
		seconds = 0
	}
	return fmt.Sprintf("%dh %dm", seconds/3600, (seconds%3600)/60)
}

// FormatNext formats a next-claim countdown as "now", "12m", "3h 20m", or "1d 4h".
func FormatNext(seconds int64) string {
	if seconds <= 0 {
		return "now"
	}
	if seconds < 3600 {
		return fmt.Sprintf("%dm", seconds/60)
	}
	if seconds < 86400 {
		return fmt.Sprintf("%dh %dm", seconds/3600, (seconds%3600)/60)
	}
	return fmt.Sprintf("%dd %dh", seconds/86400, (seconds%86400)/3600)
}
