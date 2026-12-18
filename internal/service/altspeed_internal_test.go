package service

import (
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // Europe/Budapest without the system's zone files

	"github.com/tamas-labs/vela/internal/schedule"
)

// altSpeed returns enabled alternative limits on days from from up to to.
func altSpeed(t *testing.T, days, from, to string) AltSpeed {
	t.Helper()
	d, err := schedule.ParseDays(strings.Split(days, ","))
	if err != nil {
		t.Fatal(err)
	}
	f, err := schedule.ParseTimeOfDay(from)
	if err != nil {
		t.Fatal(err)
	}
	e, err := schedule.ParseTimeOfDay(to)
	if err != nil {
		t.Fatal(err)
	}
	return AltSpeed{Enabled: true, Days: d, From: f, To: e}
}

// TestAltSpeedActive decides with a fixed clock, in Budapest. In January
// 2027 the 4th is a Monday, the 8th a Friday, the 10th a Sunday.
func TestAltSpeedActive(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Budapest")
	if err != nil {
		t.Fatal(err)
	}
	at := func(day, hour, minute int) time.Time {
		return time.Date(2027, time.January, day, hour, minute, 0, 0, loc)
	}
	weekdays := altSpeed(t, "mon,tue,wed,thu,fri", "08:00", "23:00")
	fridayNight := altSpeed(t, "fri", "22:00", "06:00")
	sundayNight := altSpeed(t, "sun", "22:00", "06:00")
	weekend := altSpeed(t, "sat,sun", "00:00", "00:00")
	mondayNoon := altSpeed(t, "mon", "12:00", "12:00")
	off := weekdays
	off.Enabled = false

	for _, tt := range []struct {
		name string
		alt  AltSpeed
		now  time.Time
		want bool
	}{
		{"weekday in the day", weekdays, at(4, 12, 0), true},
		{"weekday before From", weekdays, at(4, 7, 59), false},
		{"weekday at From: in", weekdays, at(4, 8, 0), true},
		{"weekday the last minute", weekdays, at(4, 22, 59), true},
		{"weekday at To: out", weekdays, at(4, 23, 0), false},
		{"weekday at night", weekdays, at(5, 3, 0), false},
		{"Saturday in the day", weekdays, at(9, 12, 0), false},
		{"Friday before the night", fridayNight, at(8, 21, 59), false},
		{"Friday at From", fridayNight, at(8, 22, 0), true},
		{"Friday before midnight", fridayNight, at(8, 23, 59), true},
		{"Saturday after midnight", fridayNight, at(9, 0, 0), true},
		{"Saturday the last minute", fridayNight, at(9, 5, 59), true},
		{"Saturday at To", fridayNight, at(9, 6, 0), false},
		{"Saturday night is not Friday's", fridayNight, at(9, 22, 0), false},
		{"Friday morning is Thursday's", fridayNight, at(8, 3, 0), false},
		{"Sunday night", sundayNight, at(10, 23, 0), true},
		{"Monday after midnight, from Sunday", sundayNight, at(11, 0, 30), true},
		{"Monday at To", sundayNight, at(11, 6, 0), false},
		{"Sunday morning is Saturday's", sundayNight, at(10, 3, 0), false},
		{"From equal to To: Saturday 00:00", weekend, at(9, 0, 0), true},
		{"From equal to To: Sunday 23:59", weekend, at(10, 23, 59), true},
		{"From equal to To: Monday 00:00", weekend, at(11, 0, 0), false},
		{"From equal to To at noon: Monday 00:00", mondayNoon, at(4, 0, 0), true},
		{"From equal to To at noon: Monday 23:59", mondayNoon, at(4, 23, 59), true},
		{"From equal to To at noon: Tuesday 11:00", mondayNoon, at(5, 11, 0), false},
		{"off in the window", off, at(4, 12, 0), false},
		{"off outside the window", off, at(4, 3, 0), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := altSpeedActive(tt.now, tt.alt, loc); got != tt.want {
				t.Errorf("altSpeedActive(%s) = %v, want %v", tt.now.Format("Mon 15:04"), got, tt.want)
			}
		})
	}
}

// TestAltSpeedActiveZone checks that the clock is that of the zone given,
// whatever the zone of now.
func TestAltSpeedActiveZone(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Budapest")
	if err != nil {
		t.Fatal(err)
	}
	alt := altSpeed(t, "mon", "08:00", "09:00")
	// Monday 4 January 2027, 07:30 UTC is 08:30 in Budapest.
	now := time.Date(2027, time.January, 4, 7, 30, 0, 0, time.UTC)
	if !altSpeedActive(now, alt, loc) {
		t.Error("altSpeedActive(07:30 UTC) in Budapest = false, want true")
	}
	if altSpeedActive(now, alt, time.UTC) {
		t.Error("altSpeedActive(07:30 UTC) in UTC = true, want false")
	}
}
