package tools

import (
	"fmt"
	"os/user"
	"strconv"
	"time"
)

// humanSize formats a byte count with binary units, e.g. 1.5G.
func humanSize(n int64) string {
	if n < 1024 {
		return strconv.FormatInt(n, 10)
	}
	f, units := float64(n), "KMGTPE"
	i := -1
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if f < 10 {
		return fmt.Sprintf("%.1f%c", f, units[i])
	}
	return fmt.Sprintf("%.0f%c", f, units[i])
}

// ago formats the time since t coarsely, e.g. "3h ago".
func ago(t time.Time) string {
	d := time.Since(t)
	if d < 0 {
		return "in the future"
	}
	return duration(d) + " ago"
}

// duration formats d as days, hours and minutes, e.g. "3d 4h 12m".
func duration(d time.Duration) string {
	d = d.Round(time.Second)
	days := int(d.Hours()) / 24
	h := int(d.Hours()) % 24
	m := int(d.Minutes()) % 60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh %dm", days, h, m)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%ds", int(d.Seconds()))
}

func itoa(n uint64) string { return strconv.FormatUint(n, 10) }

// currentUser names the account the server runs as.
func currentUser() string {
	u, err := user.Current()
	if err != nil {
		return "the service user"
	}
	return u.Username
}
