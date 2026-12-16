// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package rawdb

import (
	"sync"
	"time"
)

// logEvery is the minimum gap between two lines of one rate-limited log class.
const logEvery = 10 * time.Second

// logLimiter lets one line per logEvery through and counts the ones it drops.
// The zero value is ready to use. Same as engine_v2's (#2214).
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

// A snap-synced node has no bodies below its pivot until the history backfill
// lands, so the tx indexer hits one missing body per block: 2 lines per block,
// ~270 MB in the first minutes on net2040. One line per logEvery is enough.
var (
	bodyDecodeLog  logLimiter
	txIndexSkipLog logLimiter
)
