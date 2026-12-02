package web

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxLoginFailures is how many wrong logins one client may make
	// before it is locked out.
	DefaultMaxLoginFailures = 5
	// DefaultLoginLockout is the first lockout and the window in which
	// failures are counted.
	DefaultLoginLockout = 15 * time.Minute
	// maxLoginLockout caps the doubling of repeat lockouts.
	maxLoginLockout = 24 * time.Hour
	// lockoutMemory is how long a past lockout counts towards doubling the
	// next one, and how long an idle client stays tracked.
	lockoutMemory = 24 * time.Hour
	// maxTrackedClients bounds the memory used by the guard.
	maxTrackedClients = 4096
	// maxLoggedUserLength keeps a pasted blob out of the log.
	maxLoggedUserLength = 64
)

// clientState tracks the failed logins of one client IP.
type clientState struct {
	failures     int
	firstFailure time.Time
	lockedUntil  time.Time
	lockouts     int
	lastLockout  time.Time
	lastSeen     time.Time
}

// loginGuard slows down password guessing: it logs every wrong login and
// locks a client IP out after repeated failures. A request without
// credentials (the browser's first request, before it shows the login
// prompt) is never counted. State lives in memory, so a restart clears it.
type loginGuard struct {
	mu          sync.Mutex
	maxFailures int
	lockout     time.Duration
	clients     map[string]*clientState
	now         func() time.Time
	logf        func(format string, args ...any)
}

func newLoginGuard(maxFailures int, lockout time.Duration) *loginGuard {
	if lockout <= 0 {
		lockout = DefaultLoginLockout
	}
	return &loginGuard{
		maxFailures: maxFailures,
		lockout:     lockout,
		clients:     make(map[string]*clientState),
		now:         time.Now,
		logf:        log.Printf,
	}
}

// enabled reports whether lockouts are on. Failed logins are logged either way.
func (g *loginGuard) enabled() bool { return g.maxFailures > 0 }

// lockedFor returns how long ip is still locked out.
func (g *loginGuard) lockedFor(ip string) (time.Duration, bool) {
	if !g.enabled() {
		return 0, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	state, ok := g.clients[ip]
	if !ok {
		return 0, false
	}
	remaining := state.lockedUntil.Sub(g.now())
	if remaining <= 0 {
		return 0, false
	}
	return remaining, true
}

// fail records a wrong login from ip and locks it out once it reaches the
// limit. Each repeat lockout within a day doubles, up to a day.
func (g *loginGuard) fail(ip, user string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	state, ok := g.clients[ip]
	if !ok {
		g.pruneLocked(now)
		state = &clientState{}
		g.clients[ip] = state
	}
	state.lastSeen = now
	if state.failures == 0 || now.Sub(state.firstFailure) > g.lockout {
		state.failures = 0
		state.firstFailure = now
	}
	state.failures++

	if !g.enabled() {
		g.logf("Web UI login failed user=%q ip=%s", loggedUser(user), ip)
		return
	}
	g.logf("Web UI login failed user=%q ip=%s failures=%d/%d", loggedUser(user), ip, state.failures, g.maxFailures)
	if state.failures < g.maxFailures {
		return
	}

	if state.lockouts > 0 && now.Sub(state.lastLockout) < lockoutMemory {
		state.lockouts++
	} else {
		state.lockouts = 1
	}
	duration := g.lockout
	for i := 1; i < state.lockouts && duration < maxLoginLockout; i++ {
		duration *= 2
	}
	if duration > maxLoginLockout {
		duration = maxLoginLockout
	}
	state.lockedUntil = now.Add(duration)
	state.lastLockout = now
	state.failures = 0
	g.logf("Web UI login locked out ip=%s for=%s lockouts=%d", ip, duration, state.lockouts)
}

// succeed forgets a client after a correct login.
func (g *loginGuard) succeed(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.clients, ip)
}

// pruneLocked drops idle clients, then the least recently seen unlocked ones
// while the map is full. The caller holds g.mu.
func (g *loginGuard) pruneLocked(now time.Time) {
	if len(g.clients) < maxTrackedClients {
		return
	}
	for ip, state := range g.clients {
		if now.After(state.lockedUntil) && now.Sub(state.lastSeen) > lockoutMemory {
			delete(g.clients, ip)
		}
	}
	for len(g.clients) >= maxTrackedClients {
		oldestIP := ""
		var oldest time.Time
		for ip, state := range g.clients {
			if now.Before(state.lockedUntil) {
				continue
			}
			if oldestIP == "" || state.lastSeen.Before(oldest) {
				oldestIP, oldest = ip, state.lastSeen
			}
		}
		if oldestIP == "" {
			// Every tracked client is locked out; keep them all.
			return
		}
		delete(g.clients, oldestIP)
	}
}

func loggedUser(user string) string {
	if len(user) > maxLoggedUserLength {
		return user[:maxLoggedUserLength] + "..."
	}
	return user
}

// retryAfterSeconds formats a Retry-After header value, rounded up.
func retryAfterSeconds(d time.Duration) string {
	seconds := int64((d + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return fmt.Sprint(seconds)
}

// clientIP returns the address the lockout applies to. It is the peer
// address, unless the peer is a trusted proxy: then it is the right-most
// X-Forwarded-For address that is not itself a trusted proxy.
func clientIP(r *http.Request, trusted []*net.IPNet) string {
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	if len(trusted) == 0 || !ipTrusted(net.ParseIP(peer), trusted) {
		return peer
	}
	forwarded := r.Header.Values("X-Forwarded-For")
	var hops []string
	for _, value := range forwarded {
		for _, hop := range strings.Split(value, ",") {
			if hop = strings.TrimSpace(hop); hop != "" {
				hops = append(hops, hop)
			}
		}
	}
	for i := len(hops) - 1; i >= 0; i-- {
		ip := net.ParseIP(hops[i])
		if ip == nil {
			// A malformed hop ends the chain we can trust.
			return peer
		}
		if !ipTrusted(ip, trusted) {
			return ip.String()
		}
	}
	return peer
}

func ipTrusted(ip net.IP, trusted []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	for _, network := range trusted {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// parseTrustedProxies parses a comma-separated list of IP addresses and
// CIDR ranges.
func parseTrustedProxies(value string) ([]*net.IPNet, error) {
	var networks []*net.IPNet
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if !strings.Contains(item, "/") {
			ip := net.ParseIP(item)
			if ip == nil {
				return nil, fmt.Errorf("invalid trusted proxy %q", item)
			}
			bits := 128
			if v4 := ip.To4(); v4 != nil {
				ip, bits = v4, 32
			}
			networks = append(networks, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		_, network, err := net.ParseCIDR(item)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy %q", item)
		}
		networks = append(networks, network)
	}
	return networks, nil
}
