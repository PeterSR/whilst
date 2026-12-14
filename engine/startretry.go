package engine

import (
	"sync/atomic"
	"time"
)

// startRetryDelay is the first delay, in nanoseconds, before a source that
// cannot start is tried again. Tests shorten it.
var startRetryDelay atomic.Int64

func init() { startRetryDelay.Store(int64(5 * time.Second)) }
