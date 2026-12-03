package dashboard

import (
	"net"
	"strings"
	"sync"
	"time"
)

// openAPIRecheck is how long one answer to "does the API need a token?" is
// trusted. Short, because the answer changes whenever the daemon restarts.
const openAPIRecheck = 30 * time.Second

// openAPIGuard tracks whether the API behind the dashboard answers without a
// token (a daemon run with --no-auth).
//
// The dashboard refuses at startup to bind a network address in front of such
// an API, but the two are separate processes: a dashboard started while the
// daemon was down — at boot, during a restart — saw nothing to refuse, and a
// daemon started afterwards with --no-auth was then reachable through the
// proxy by every client on the network. So the question is asked again, at
// most every openAPIRecheck, while requests are being proxied.
type openAPIGuard struct {
	probe func() bool
	ttl   time.Duration
	now   func() time.Time

	mu        sync.Mutex
	checkedAt time.Time
	open      bool
}

func newOpenAPIGuard(apiTarget string) *openAPIGuard {
	return &openAPIGuard{
		probe: func() bool { return APIAnswersWithoutToken(apiTarget) },
		ttl:   openAPIRecheck,
		now:   time.Now,
	}
}

// apiOpen reports whether the API last answered without a token, asking it
// again once the previous answer is older than the recheck interval.
func (g *openAPIGuard) apiOpen() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.checkedAt.IsZero() || g.now().Sub(g.checkedAt) >= g.ttl {
		g.open = g.probe()
		g.checkedAt = g.now()
	}
	return g.open
}

// isLoopbackHost reports whether host (a name or an IP literal) is loopback.
func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// loopbackClient reports whether a request's peer address is loopback.
func loopbackClient(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
