package schedule

import (
	"testing"
	"time"
)

func mustLoad(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	return loc
}

func TestDateRange(t *testing.T) {
	ny := mustLoad(t, "America/New_York")
	khi := mustLoad(t, "Asia/Karachi")

	utc := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatalf("parse %s: %v", s, err)
		}
		return v
	}

	tests := []struct {
		name     string
		from, to string
		loc      *time.Location
		wantFrom string // RFC3339Nano in UTC, "" = nil
		wantTo   string
		wantDur  time.Duration // To-From+1ns, 0 = unchecked
	}{
		{
			name: "New York date-only: Dec 1 is Dec 1 in New York, not Nov 30",
			from: "2026-12-01", to: "2026-12-01", loc: ny,
			wantFrom: "2026-12-01T05:00:00Z",
			wantTo:   "2026-12-02T04:59:59.999999999Z",
			wantDur:  24 * time.Hour,
		},
		{
			name: "Karachi date-only",
			from: "2026-12-01", to: "2026-12-03", loc: khi,
			wantFrom: "2026-11-30T19:00:00Z",
			wantTo:   "2026-12-03T18:59:59.999999999Z",
		},
		{
			name: "UTC date-only",
			from: "2026-12-01", to: "2026-12-01", loc: time.UTC,
			wantFrom: "2026-12-01T00:00:00Z",
			wantTo:   "2026-12-01T23:59:59.999999999Z",
		},
		{
			name: "spring-forward day in New York is 23 hours",
			from: "2026-03-08", to: "2026-03-08", loc: ny,
			wantFrom: "2026-03-08T05:00:00Z",
			wantTo:   "2026-03-09T03:59:59.999999999Z",
			wantDur:  23 * time.Hour,
		},
		{
			name: "fall-back day in New York is 25 hours",
			from: "2026-11-01", to: "2026-11-01", loc: ny,
			wantFrom: "2026-11-01T04:00:00Z",
			wantTo:   "2026-11-02T04:59:59.999999999Z",
			wantDur:  25 * time.Hour,
		},
		{
			name: "timestamp with offset is used as given",
			from: "2026-12-01T10:30:00Z", to: "2026-12-01T18:00:00+05:00", loc: ny,
			wantFrom: "2026-12-01T10:30:00Z",
			wantTo:   "2026-12-01T13:00:00Z",
		},
		{
			name: "timestamp without offset is read in the org zone, not rounded",
			from: "2026-12-01T09:00:00", to: "2026-12-01T17:00", loc: khi,
			wantFrom: "2026-12-01T04:00:00Z",
			wantTo:   "2026-12-01T12:00:00Z",
		},
		{
			name: "open ends are nil",
			from: "", to: "  ", loc: ny,
		},
		{
			name: "nil location means UTC",
			from: "2026-12-01", loc: nil,
			wantFrom: "2026-12-01T00:00:00Z",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			from, to, err := DateRange(tc.from, tc.to, tc.loc)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			check := func(label string, got *time.Time, want string) {
				if want == "" {
					if got != nil {
						t.Errorf("%s = %v, want nil", label, got)
					}
					return
				}
				if got == nil {
					t.Fatalf("%s = nil, want %s", label, want)
				}
				if !got.Equal(utc(want)) {
					t.Errorf("%s = %s, want %s", label, got.UTC().Format(time.RFC3339Nano), want)
				}
			}
			check("from", from, tc.wantFrom)
			check("to", to, tc.wantTo)
			if tc.wantDur != 0 {
				if got := to.Sub(*from) + time.Nanosecond; got != tc.wantDur {
					t.Errorf("day length = %s, want %s", got, tc.wantDur)
				}
			}
		})
	}
}

func TestDateRange_Invalid(t *testing.T) {
	if _, _, err := DateRange("12/01/2026", "", time.UTC); err != ErrInvalidFrom {
		t.Errorf("bad from: err = %v, want ErrInvalidFrom", err)
	}
	if _, _, err := DateRange("2026-12-01", "tomorrow", time.UTC); err != ErrInvalidTo {
		t.Errorf("bad to: err = %v, want ErrInvalidTo", err)
	}
}

func TestStartAndEndOfDay_UseTheCalendarDayInTheZone(t *testing.T) {
	ny := mustLoad(t, "America/New_York")
	// 03:00 UTC on Dec 2 is still Dec 1 in New York.
	instant := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)

	start := StartOfDay(instant, ny)
	end := EndOfDay(instant, ny)
	if start.Day() != 1 || start.Hour() != 0 {
		t.Errorf("start = %v, want Dec 1 00:00 New York", start)
	}
	if e := end.In(ny); e.Day() != 1 || e.Hour() != 23 || e.Minute() != 59 {
		t.Errorf("end = %v, want Dec 1 23:59 New York", e)
	}
}

func TestParseDate_ReportsWhetherItWasABareDate(t *testing.T) {
	if _, dateOnly, err := ParseDate("2026-12-01", time.UTC); err != nil || !dateOnly {
		t.Errorf("bare date: dateOnly=%v err=%v", dateOnly, err)
	}
	if _, dateOnly, err := ParseDate("2026-12-01T08:00:00Z", time.UTC); err != nil || dateOnly {
		t.Errorf("timestamp: dateOnly=%v err=%v", dateOnly, err)
	}
}
