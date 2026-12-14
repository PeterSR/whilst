package eventlog

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"
)

const (
	// DefaultSize is the number of events the daemon's log keeps.
	DefaultSize = 1000
	// DefaultLimit is the page size when a caller passes a limit of 0 or less.
	DefaultLimit = 500
)

// Event is one logged event. Run, Seq and Time are stamped by Append; the
// rest is the engine's event. At is the engine's time (wall clock, so it can
// step back); Time is the log time, clamped so it never goes back. Time
// filters use Time, levels and rebuilding use At.
type Event struct {
	Run    string         `json:"run"`
	Seq    uint64         `json:"seq"`
	Time   time.Time      `json:"time"`
	At     time.Time      `json:"at"`
	Kind   string         `json:"kind"`
	Name   string         `json:"name,omitempty"`
	ID     string         `json:"id,omitempty"`
	State  string         `json:"state,omitempty"`
	Prev   string         `json:"prev,omitempty"`
	Cause  string         `json:"cause,omitempty"`
	Detail map[string]any `json:"detail,omitempty"`
}

// Level is one track's current state, as the engine reports it.
type Level struct {
	Kind   string         `json:"kind"`
	Name   string         `json:"name"`
	ID     string         `json:"id"`
	State  string         `json:"state"`
	Since  time.Time      `json:"since"`
	Detail map[string]any `json:"detail,omitempty"`
}

// Reply is the answer of Events.
type Reply struct {
	// Run is this process run.
	Run string `json:"run"`
	// Events are the matching events, oldest first. Never nil.
	Events []Event `json:"events"`
	// Next is the cursor to call again from: the last event examined, not
	// the last matched.
	Next string `json:"next"`
	// Gap is true when events the caller asked for may be missing.
	Gap bool `json:"gap"`
	// More is true when the limit cut the reply short.
	More bool `json:"more"`
}

// Log is a ring of the most recent events. All methods are safe for
// concurrent use.
type Log struct {
	run   string
	start time.Time
	now   func() time.Time

	mu   sync.Mutex
	buf  []Event // the event with Seq s is in slot (s-1) % len(buf)
	last uint64  // Seq of the newest event, 0 when none yet
	tmax time.Time
}

// New returns an empty log keeping the last size events (DefaultSize if size
// is not positive), with a new random Run.
func New(size int) *Log {
	if size <= 0 {
		size = DefaultSize
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("eventlog: no randomness: " + err.Error())
	}
	l := &Log{
		run: hex.EncodeToString(b[:]),
		now: time.Now,
		buf: make([]Event, size),
	}
	l.start = l.now().Round(0)
	l.tmax = l.start
	return l
}

// Run returns the random id of this process run.
func (l *Log) Run() string { return l.run }

// Append stamps e with Run, Seq (from 1) and Time (the clock now, but never
// earlier than the previous event's Time), caps its strings at MaxString
// bytes and its lists and maps at MaxEntries entries, stores a copy, and
// returns the stored event. The caller's Detail map is not kept. Returned
// events, and their Detail, must not be modified.
func (l *Log) Append(e Event) Event {
	e.Run = l.run
	e.At = e.At.Round(0)
	e.Kind = capString(e.Kind)
	e.Name = capString(e.Name)
	e.ID = capString(e.ID)
	e.State = capString(e.State)
	e.Prev = capString(e.Prev)
	e.Cause = capString(e.Cause)
	e.Detail = capDetail(e.Detail)

	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now().Round(0)
	if t.Before(l.tmax) {
		t = l.tmax
	}
	l.tmax = t
	e.Time = t
	l.last++
	e.Seq = l.last
	l.buf[(e.Seq-1)%uint64(len(l.buf))] = e
	return e
}

// Cursor returns the position of the newest event, or Seq 0 when the log is
// empty.
func (l *Log) Cursor() Cursor {
	l.mu.Lock()
	defer l.mu.Unlock()
	return Cursor{Run: l.run, Seq: l.last}
}

// oldest returns the Seq of the oldest kept event; call with mu held and
// only when last > 0.
func (l *Log) oldest() uint64 {
	if n := uint64(len(l.buf)); l.last > n {
		return l.last - n + 1
	}
	return 1
}

func (l *Log) at(seq uint64) *Event { return &l.buf[(seq-1)%uint64(len(l.buf))] }

// Events returns events after since that match any selector (none means all).
//
// since is "RUN:SEQ" (events after it), "" (everything kept) or "@UNIXMS"
// (events whose log Time is after that Unix time in milliseconds). limit 0 or
// less means DefaultLimit; at most limit events are returned.
//
// Reply.Next is the Seq of the last event examined, so filtered-out events
// and events skipped by an @UNIXMS time advance it. With nothing examined it
// is since if that was a cursor of this run, otherwise the newest Seq
// (RUN:0 when the log is empty). A cursor of this run past the newest Seq is
// an error.
//
// Reply.Gap is true when asked-for events may be missing: a cursor of this
// run older than the oldest Seq minus one, a cursor of another run, "" when
// the ring has dropped events of this run, or @UNIXMS when this run started
// after that time or the ring dropped events and its oldest kept event is
// newer than that time. A gap reply still carries the events the ring holds.
func (l *Log) Events(since string, sel []Selector, limit int) (Reply, error) {
	if limit <= 0 {
		limit = DefaultLimit
	}
	if len(sel) > MaxSelectors {
		return Reply{}, fmt.Errorf("more than %d selectors", MaxSelectors)
	}
	for i, s := range sel {
		if err := s.Validate(); err != nil {
			return Reply{}, fmt.Errorf("selector %d: %w", i, err)
		}
	}

	var (
		cur      Cursor
		haveCur  bool
		sinceMs  int64
		haveTime bool
	)
	switch {
	case since == "":
	case since[0] == '@':
		ms, err := parseUnixMs(since[1:])
		if err != nil {
			return Reply{}, fmt.Errorf("since %q: %w", since, err)
		}
		sinceMs, haveTime = ms, true
	default:
		c, err := ParseCursor(since)
		if err != nil {
			return Reply{}, err
		}
		cur, haveCur = c, true
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	r := Reply{Run: l.run, Events: []Event{}}
	newest := l.last
	var oldest uint64
	if newest > 0 {
		oldest = l.oldest()
	}
	from := oldest // first Seq to examine; 0 with an empty ring
	sameRun := haveCur && cur.Run == l.run

	switch {
	case sameRun:
		if cur.Seq > newest {
			return Reply{}, fmt.Errorf("cursor %s is past the newest event %d", since, newest)
		}
		if newest > 0 {
			r.Gap = cur.Seq+1 < oldest
			if cur.Seq+1 > oldest {
				from = cur.Seq + 1
			}
		}
	case haveCur:
		r.Gap = true
	case haveTime:
		r.Gap = l.start.UnixMilli() > sinceMs ||
			(oldest > 1 && l.at(oldest).Time.UnixMilli() > sinceMs)
	default:
		r.Gap = oldest > 1
	}

	next := newest
	if sameRun {
		next = cur.Seq
	}
	if newest > 0 {
		for seq := from; seq <= newest; seq++ {
			e := l.at(seq)
			if haveTime && e.Time.UnixMilli() <= sinceMs {
				next = seq
				continue
			}
			if len(sel) > 0 && !matchAny(sel, *e) {
				next = seq
				continue
			}
			if len(r.Events) == limit {
				// A further match exists, so the reply was cut short.
				r.More = true
				break
			}
			r.Events = append(r.Events, *e)
			next = seq
		}
	}
	r.Next = Cursor{Run: l.run, Seq: next}.String()
	return r, nil
}

func matchAny(sel []Selector, e Event) bool {
	for _, s := range sel {
		if s.Matches(e) {
			return true
		}
	}
	return false
}

// parseUnixMs parses the digits of an "@UNIXMS" since.
func parseUnixMs(s string) (int64, error) {
	if !allDigits(s) {
		return 0, errors.New("want @ and Unix milliseconds")
	}
	ms, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, errors.New("time out of range")
	}
	return ms, nil
}
