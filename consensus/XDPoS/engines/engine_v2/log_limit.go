package engine_v2

import (
	"errors"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/log"
)

// logEvery is the minimum gap between two lines of one rate-limited log class.
const logEvery = 10 * time.Second

// logLimiter lets one line per logEvery through and counts the ones it drops.
// The zero value is ready to use.
type logLimiter struct {
	mu         sync.Mutex
	last       time.Time
	suppressed uint64
}

// allow reports whether the caller may log now. It also returns how many
// calls were dropped since the last allowed one.
func (l *logLimiter) allow() (suppressed uint64, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() && time.Since(l.last) < logEvery {
		l.suppressed++
		return 0, false
	}
	suppressed, l.suppressed, l.last = l.suppressed, 0, time.Now()
	return suppressed, true
}

// logVoteForensicsErr logs a failed vote-forensics run. A missing ancestor is
// a local-chain condition, not an equivocation, so it stays at Debug. Any
// other error is Error, at most once per logEvery.
func (x *XDPoS_v2) logVoteForensicsErr(err error) {
	if errors.Is(err, ErrForensicsAncestorMissing) {
		log.Debug("[forensics] vote ancestor not in local chain", "err", err)
		return
	}
	if n, ok := x.voteForensicsLog.allow(); ok {
		log.Error("[forensics] vote equivocation failed", "err", err, "suppressed", n)
	}
}

// logInitialStart logs the start of initial(), at most once per logEvery.
func (x *XDPoS_v2) logInitialStart() {
	if n, ok := x.initialLog.allow(); ok {
		log.Warn("[initial] initializing v2 related parameters", "suppressed", n)
	}
}
