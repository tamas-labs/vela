// Package schedule is a weekly time window, e.g. weekdays from 08:00 to
// 23:00, as the configuration and the settings give it: the days of the
// week by name and the times of day as hh:mm.
package schedule

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DayNames returns the names of the days of the week, from Monday: the i-th
// is time.Weekday((i+1)%7).
func DayNames() []string {
	return []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}
}

// Days is a set of days of the week; the zero value is none.
type Days uint8

// AllDays is every day of the week.
const AllDays Days = 1<<7 - 1

// ParseDays returns the days with the given names (mon, tue, wed, thu, fri,
// sat, sun). It needs at least one, and each only once.
func ParseDays(names []string) (Days, error) {
	if len(names) == 0 {
		return 0, errors.New("no day given, want at least one")
	}
	var d Days
	for _, name := range names {
		w, ok := weekday(name)
		if !ok {
			return 0, fmt.Errorf("%q is not a day, want one of %s", name, strings.Join(DayNames(), ", "))
		}
		if d.Has(w) {
			return 0, fmt.Errorf("%q is given twice", name)
		}
		d |= 1 << w
	}
	return d, nil
}

// weekday returns the day of the week with the given name.
func weekday(name string) (time.Weekday, bool) {
	for i, n := range DayNames() {
		if n == name {
			return time.Weekday((i + 1) % 7), true
		}
	}
	return 0, false
}

// Has reports whether w is one of the days.
func (d Days) Has(w time.Weekday) bool {
	return d&(1<<w) != 0
}

// Names returns the names of the days, from Monday.
func (d Days) Names() []string {
	names := []string{}
	for i, n := range DayNames() {
		if d.Has(time.Weekday((i + 1) % 7)) {
			names = append(names, n)
		}
	}
	return names
}

// String returns the names of the days separated by commas, e.g.
// mon,tue,wed; ParseDays reads them back after a split at the commas.
func (d Days) String() string {
	return strings.Join(d.Names(), ",")
}

// MinutesPerDay is the number of minutes of a day; a TimeOfDay is less.
const MinutesPerDay = 24 * 60

// TimeOfDay is a time on the wall clock, in minutes since midnight, from 0
// (00:00) to MinutesPerDay-1 (23:59).
type TimeOfDay int

// ParseTimeOfDay reads a time of day as hh:mm on a 24-hour clock, with two
// digits each, e.g. 08:00 or 23:59.
func ParseTimeOfDay(s string) (TimeOfDay, error) {
	h, m, ok := strings.Cut(s, ":")
	if !ok || len(h) != 2 || len(m) != 2 {
		return 0, fmt.Errorf("%q is not a time of day, want hh:mm, e.g. 08:00", s)
	}
	hour, herr := strconv.ParseUint(h, 10, 8)
	minute, merr := strconv.ParseUint(m, 10, 8)
	if herr != nil || merr != nil || hour > 23 || minute > 59 {
		return 0, fmt.Errorf("%q is not a time of day, want hh:mm from 00:00 to 23:59", s)
	}
	return TimeOfDay(hour*60 + minute), nil
}

// Valid reports whether t is a time of day, from 00:00 to 23:59.
func (t TimeOfDay) Valid() bool {
	return t >= 0 && t < MinutesPerDay
}

// String returns t as hh:mm.
func (t TimeOfDay) String() string {
	return fmt.Sprintf("%02d:%02d", t/60, t%60)
}

// Window is a time window on the given days of every week, from From up to
// To on the wall clock: From is in it, To is not. A window with To before
// From runs past midnight and belongs to the day it starts on: Friday
// 22:00-06:00 lasts from Friday 22:00 to Saturday 06:00. A window with From
// equal to To lasts the whole day.
type Window struct {
	Days     Days
	From, To TimeOfDay
}

// Contains reports whether now is in the window, on the wall clock of loc.
//
// A change of the clock does not make the window start or end twice. When
// the clock skips an hour, a boundary in it is passed at the first moment
// after the skip. When the clock goes back, the hour it repeats counts as
// the time it went back from, as if the clock had stopped: a boundary in
// that hour is passed once, the first time.
func (w Window) Contains(now time.Time, loc *time.Location) bool {
	t := now.In(loc)
	m := wallClock(t)
	day := t.Weekday()
	switch {
	case w.From == w.To:
		return w.Days.Has(day)
	case w.From < w.To:
		return w.Days.Has(day) && m >= w.From && m < w.To
	case m >= w.From:
		return w.Days.Has(day)
	case m < w.To:
		// The window of the day before, past midnight.
		return w.Days.Has((day + 6) % 7)
	default:
		return false
	}
}

// wallClock returns the time of day of t that Contains compares: the wall
// clock, except in an hour the clock repeats after it went back, where it
// is the time the clock went back from. It holds for a change of the clock
// within a day, as in every zone that changes it for the summer.
func wallClock(t time.Time) TimeOfDay {
	m := TimeOfDay(t.Hour()*60 + t.Minute())
	start, _ := t.ZoneBounds()
	if start.IsZero() {
		return m
	}
	_, offset := t.Zone()
	_, before := start.Add(-time.Nanosecond).Zone()
	if before <= offset {
		// The clock went forward at start, or did not change.
		return m
	}
	// The clock went back at start: from what it showed then, in the zone
	// before.
	from := start.In(time.FixedZone("", before))
	fy, fm, fd := from.Date()
	if y, mo, d := t.Date(); y != fy || mo != fm || d != fd {
		return m
	}
	return max(m, TimeOfDay(from.Hour()*60+from.Minute()))
}
