package config

import "time"

// Bounds on the three live stream settings (keep-alive interval, idle
// timeout, early-commit window). All apply on the next forward, so a mistyped
// value takes effect at once: a 1ms keep-alive interval would make every
// silent stream write comments in a tight loop, a 1s idle timeout would cut
// nearly every non-streaming answer, and a 1s early-commit window would take
// the real status away from ordinary errors. Platform settings refuses
// values outside them, and the inference provider clamps whatever reaches it
// from the environment to the same numbers. Zero is always allowed: it turns
// the setting off.
const (
	MinStreamKeepAliveInterval = time.Second
	MaxStreamKeepAliveInterval = 5 * time.Minute
	MinStreamIdleTimeout       = 30 * time.Second
	MaxStreamIdleTimeout       = time.Hour
	// The early-commit window has to end before the shortest idle timeout in
	// front of core, or the edge cuts the connection first. The ceiling is
	// Cloudflare's 100s, the one no deployment behind Cloudflare can raise; a
	// deployment behind a default NGINX (60s idle) needs the window under 60s,
	// which the 30s default is. The floor keeps it well above a normal first
	// token (p99 on the order of ten seconds), so fast answers keep their real status.
	MinStreamEarlyCommitAfter = 10 * time.Second
	MaxStreamEarlyCommitAfter = 90 * time.Second
)

// ClampStreamSetting returns d brought inside [lo, hi]; zero or less is off
// and stays zero.
func ClampStreamSetting(d, lo, hi time.Duration) time.Duration {
	switch {
	case d <= 0:
		return 0
	case d < lo:
		return lo
	case d > hi:
		return hi
	default:
		return d
	}
}
