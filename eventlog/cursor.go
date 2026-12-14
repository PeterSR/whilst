package eventlog

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// maxCursorLen bounds the text ParseCursor accepts.
const maxCursorLen = 256

// Cursor names a position in the log: the event with sequence number Seq in
// the process run Run. Seq 0 is the position before the first event.
type Cursor struct {
	Run string
	Seq uint64
}

// String returns the cursor in its "RUN:SEQ" form.
func (c Cursor) String() string {
	return c.Run + ":" + strconv.FormatUint(c.Seq, 10)
}

// ParseCursor parses the "RUN:SEQ" form. The run is everything before the
// last colon and must not be empty. The sequence number is plain decimal
// digits that fit in a uint64 (no sign, no spaces).
func ParseCursor(s string) (Cursor, error) {
	if len(s) > maxCursorLen {
		return Cursor{}, errors.New("cursor too long")
	}
	i := strings.LastIndexByte(s, ':')
	if i < 0 {
		return Cursor{}, fmt.Errorf("cursor %q: want RUN:SEQ", s)
	}
	run, num := s[:i], s[i+1:]
	if run == "" {
		return Cursor{}, fmt.Errorf("cursor %q: empty run", s)
	}
	if !allDigits(num) {
		return Cursor{}, fmt.Errorf("cursor %q: sequence is not a number", s)
	}
	seq, err := strconv.ParseUint(num, 10, 64)
	if err != nil {
		return Cursor{}, fmt.Errorf("cursor %q: sequence out of range", s)
	}
	return Cursor{Run: run, Seq: seq}, nil
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
