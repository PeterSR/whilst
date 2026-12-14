// Package eventlog keeps the daemon's event log: a ring of the most recent
// events, each stamped with the process run and a sequence number, and the
// reading rules (cursors, selectors, gap and more flags) that clients of the
// Events method rely on. It has no transport and does not depend on the
// engine, so an adapter turns engine events into Event.
package eventlog
