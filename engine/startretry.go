package engine

import "time"

// startRetryDelay is the first delay before a source that cannot start is
// tried again.
var startRetryDelay = 5 * time.Second
