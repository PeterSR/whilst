// Package enginehook lets package whilsttest reach the engine's projection
// without the engine exporting it. Package engine sets Project when it is
// loaded.
package enginehook

import "time"

// Project reports the engine's changes of state to its Deps.OnEvent, at time
// t, as Run does at the end of each loop iteration. e is an *engine.Engine.
var Project func(e any, t time.Time)
