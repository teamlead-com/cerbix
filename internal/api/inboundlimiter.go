package api

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// The bounds of the telephony router (FR-041b §5.1, §5.2, R17), in memory per process: a shared limiter
// across replicas is a non-goal (precedent: internal/auth/ratelimit.go), and §5.2's refused replies
// write nothing — so N API replicas multiply each bound by N.
//
//   - failures per client address: requests that FAIL verification, 30 a minute. Checked before the
//     body is read; only failures count, so a provider's small shared address pool is never refused
//     for the burst of legitimate callbacks it carries.
//   - verified requests per route key: 600 a minute, after verification — two budgets of that size per
//     key (final review M7): one for the provider's `/status` callbacks, one shared by a person's
//     `/sms` replies and `/voice/gather` keypresses, so a storm of callbacks never refuses an ACK.
//   - help per number: one help reply per 10 minutes (a loop with another auto-responder must not
//     grow).
//   - guessing per number: the 10th wrong code within 10 minutes ignores the number's ACK and SNOOZE
//     for 10 minutes.
//
// A number is keyed by its keyed hash (the sender's primary-key hash), never the number itself; an
// address by the client address; a route key by the key (in memory only, never logged).
const (
	inboundFailuresPerMinute = 30
	inboundVerifiedPerMinute = 600
	inboundHelpEvery         = 10 * time.Minute
	inboundGuessWindow       = 10 * time.Minute
	inboundGuessLimit        = 10
	inboundGuessLock         = 10 * time.Minute
	inboundSweepEvery        = 5 * time.Minute
)

type inboundLimiter struct {
	now func() time.Time

	mu        sync.Mutex
	failures  map[string][]time.Time // client address → failed verifications in the last minute
	verified  map[string][]time.Time // budget class + route key → verified requests in the last minute
	help      map[string]time.Time   // number → when its last help reply was sent
	guesses   map[string][]time.Time // number → wrong codes in the last 10 minutes
	lockedTil map[string]time.Time   // number → end of its guessing lock
	lastSweep time.Time
}

func newInboundLimiter(now func() time.Time) *inboundLimiter {
	if now == nil {
		now = time.Now
	}
	return &inboundLimiter{now: now, failures: map[string][]time.Time{}, verified: map[string][]time.Time{},
		help: map[string]time.Time{}, guesses: map[string][]time.Time{}, lockedTil: map[string]time.Time{}}
}

// within keeps the instants of ts after now-window, in place: the caller stores the result back under
// the same key, since the backing array is reused.
func within(ts []time.Time, now time.Time, window time.Duration) []time.Time {
	cutoff := now.Add(-window)
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	return kept
}

// failedBlocked reports whether addr has used its budget of failed verifications; it records nothing.
func (l *inboundLimiter) failedBlocked(addr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweep(now)
	kept := within(l.failures[addr], now, time.Minute)
	if len(kept) == 0 {
		delete(l.failures, addr)
		return false
	}
	l.failures[addr] = kept
	return len(kept) >= inboundFailuresPerMinute
}

// recordFailure counts one failed verification for addr.
func (l *inboundLimiter) recordFailure(addr string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.failures[addr] = append(within(l.failures[addr], now, time.Minute), now)
}

// The budget classes of verified requests: a route key has one budget per class.
const (
	inboundBudgetStatus  = "status"  // the provider's status callbacks
	inboundBudgetReplies = "replies" // a person's SMS replies and keypresses
)

// allowVerified counts one verified request for the route key in the budget class and reports whether
// it is within that budget; a refused request is not counted.
func (l *inboundLimiter) allowVerified(class, routeKey string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	key := class + "\x00" + routeKey
	kept := within(l.verified[key], now, time.Minute)
	if len(kept) >= inboundVerifiedPerMinute {
		l.verified[key] = kept
		return false
	}
	l.verified[key] = append(kept, now)
	return true
}

// allowHelp reports whether number may get a help reply now, and if so records it.
func (l *inboundLimiter) allowHelp(number string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if last, ok := l.help[number]; ok && now.Sub(last) < inboundHelpEvery {
		return false
	}
	l.help[number] = now
	return true
}

// guessLocked reports whether number's ACK and SNOOZE are being ignored.
func (l *inboundLimiter) guessLocked(number string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	until, ok := l.lockedTil[number]
	return ok && l.now().Before(until)
}

// wrongGuess counts one wrong code from number and reports whether it was the one that locked it.
func (l *inboundLimiter) wrongGuess(number string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	kept := append(within(l.guesses[number], now, inboundGuessWindow), now)
	if len(kept) >= inboundGuessLimit {
		delete(l.guesses, number)
		l.lockedTil[number] = now.Add(inboundGuessLock)
		return true
	}
	l.guesses[number] = kept
	return false
}

// sweep drops every entry with nothing left in its window, so no map outgrows the keys seen recently
// (an address-churning scanner cannot grow memory without bound). Runs at most every sweep interval;
// the caller holds the lock.
func (l *inboundLimiter) sweep(now time.Time) {
	if !l.lastSweep.IsZero() && now.Sub(l.lastSweep) < inboundSweepEvery {
		return
	}
	l.lastSweep = now
	prune := func(m map[string][]time.Time, window time.Duration) {
		for k, ts := range m {
			if kept := within(ts, now, window); len(kept) > 0 {
				m[k] = kept
			} else {
				delete(m, k)
			}
		}
	}
	prune(l.failures, time.Minute)
	prune(l.verified, time.Minute)
	prune(l.guesses, inboundGuessWindow)
	for k, t := range l.help {
		if now.Sub(t) >= inboundHelpEvery {
			delete(l.help, k)
		}
	}
	for k, t := range l.lockedTil {
		if !now.Before(t) {
			delete(l.lockedTil, k)
		}
	}
}

// peerAddress is the direct peer's address: the client address when no resolver that understands the
// deployment's proxies was wired (WithInboundClientAddress).
func peerAddress(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
