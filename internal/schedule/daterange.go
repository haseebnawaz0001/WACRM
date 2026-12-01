package schedule

import (
	"errors"
	"strings"
	"time"
)

// Date ranges (review COR-12, DUP-10).
//
// A date has no instant of its own: "2026-12-01" is a different 24 hours in
// New York than in Karachi. There used to be three parsers for the dates a
// filter or report receives — one in the organization's zone and two in UTC —
// and two end-of-day helpers, one adding 24h−1ns (an hour off on DST days)
// and one calendar-based. A UTC midnight read back in New York is the evening
// before, so a CRM report for "Dec 1" quietly covered Nov 30.
//
// Everything that turns a query-string date into instants goes through here.

// ErrInvalidFrom and ErrInvalidTo report which end of a range was unreadable.
var (
	ErrInvalidFrom = errors.New("Invalid start date format. Use YYYY-MM-DD")
	ErrInvalidTo   = errors.New("Invalid end date format. Use YYYY-MM-DD")
)

// timestampLayouts are the full timestamps accepted besides a bare date. The
// ones without an offset are read in the organization's zone.
var timestampLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05",
	"2006-01-02T15:04",
	"2006-01-02 15:04:05",
}

// ParseDate reads a bare date (YYYY-MM-DD) or a full timestamp.
//
// A bare date is the start of that calendar day in loc, and dateOnly is true.
// A timestamp is the instant it names; one without an offset is read in loc.
func ParseDate(s string, loc *time.Location) (t time.Time, dateOnly bool, err error) {
	if loc == nil {
		loc = time.UTC
	}
	s = strings.TrimSpace(s)
	if t, err := time.ParseInLocation("2006-01-02", s, loc); err == nil {
		return t, true, nil
	}
	for _, layout := range timestampLayouts {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, false, nil
		}
	}
	return time.Time{}, false, errors.New("unrecognised date " + `"` + s + `"`)
}

// StartOfDay is midnight at the start of t's calendar day in loc.
func StartOfDay(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	local := t.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
}

// EndOfDay is the last nanosecond of t's calendar day in loc.
//
// It is the next day's midnight minus a nanosecond, not t+24h: a day on which
// the clocks change is 23 or 25 hours long.
func EndOfDay(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	local := t.In(loc)
	next := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, loc)
	return next.Add(-time.Nanosecond)
}

// DateRange resolves the two ends of an inclusive range in loc.
//
// An empty end is nil (unbounded). A bare-date "from" is the start of that
// day and a bare-date "to" is the end of it, so "to the 9th" includes the
// whole of the 9th. A full timestamp is used as the instant it names. An
// unreadable end returns ErrInvalidFrom or ErrInvalidTo.
func DateRange(fromStr, toStr string, loc *time.Location) (from, to *time.Time, err error) {
	if loc == nil {
		loc = time.UTC
	}
	if s := strings.TrimSpace(fromStr); s != "" {
		t, _, perr := ParseDate(s, loc)
		if perr != nil {
			return nil, nil, ErrInvalidFrom
		}
		from = &t
	}
	if s := strings.TrimSpace(toStr); s != "" {
		t, dateOnly, perr := ParseDate(s, loc)
		if perr != nil {
			return nil, nil, ErrInvalidTo
		}
		if dateOnly {
			t = EndOfDay(t, loc)
		}
		to = &t
	}
	return from, to, nil
}
