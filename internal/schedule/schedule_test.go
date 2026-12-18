package schedule

import (
	"reflect"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // Europe/Budapest without the system's zone files
)

func TestParseDays(t *testing.T) {
	for _, tt := range []struct {
		names   []string
		want    []string // Names of the result
		wantErr string
	}{
		{names: []string{"mon"}, want: []string{"mon"}},
		{names: []string{"sun", "mon", "fri"}, want: []string{"mon", "fri", "sun"}},
		{names: DayNames(), want: DayNames()},
		{names: nil, wantErr: "at least one"},
		{names: []string{}, wantErr: "at least one"},
		{names: []string{"Mon"}, wantErr: `"Mon" is not a day`},
		{names: []string{"monday"}, wantErr: `"monday" is not a day`},
		{names: []string{""}, wantErr: `"" is not a day`},
		{names: []string{"tue", "tue"}, wantErr: `"tue" is given twice`},
	} {
		t.Run(strings.Join(tt.names, ","), func(t *testing.T) {
			d, err := ParseDays(tt.names)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ParseDays(%q) error = %v, want one with %q", tt.names, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseDays(%q) error = %v", tt.names, err)
			}
			if got := d.Names(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ParseDays(%q).Names() = %q, want %q", tt.names, got, tt.want)
			}
			back, err := ParseDays(strings.Split(d.String(), ","))
			if err != nil || back != d {
				t.Errorf("ParseDays(split %q) = %v, %v, want %v", d.String(), back, err, d)
			}
		})
	}
}

func TestDays(t *testing.T) {
	d, err := ParseDays([]string{"mon", "sun"})
	if err != nil {
		t.Fatal(err)
	}
	for w := time.Sunday; w <= time.Saturday; w++ {
		if got, want := d.Has(w), w == time.Monday || w == time.Sunday; got != want {
			t.Errorf("Has(%s) = %v, want %v", w, got, want)
		}
	}
	all, err := ParseDays(DayNames())
	if err != nil || all != AllDays {
		t.Errorf("ParseDays(every day) = %v, %v, want AllDays", all, err)
	}
	if got := Days(0).Names(); got == nil || len(got) != 0 {
		t.Errorf("no days: Names() = %#v, want an empty list", got)
	}
}

func TestParseTimeOfDay(t *testing.T) {
	for in, want := range map[string]TimeOfDay{
		"00:00": 0,
		"08:00": 8 * 60,
		"08:05": 8*60 + 5,
		"23:59": MinutesPerDay - 1,
	} {
		got, err := ParseTimeOfDay(in)
		if err != nil || got != want {
			t.Errorf("ParseTimeOfDay(%q) = %v, %v, want %v", in, got, err, want)
		}
		if got.String() != in {
			t.Errorf("TimeOfDay(%d).String() = %q, want %q", got, got.String(), in)
		}
		if !got.Valid() {
			t.Errorf("TimeOfDay(%d).Valid() = false", got)
		}
	}
	for _, in := range []string{"", "8:00", "08:0", "0800", "24:00", "23:60", "-1:00", "+8:00", "08:00:00", "aa:bb", " 8:00", "08:+1"} {
		if got, err := ParseTimeOfDay(in); err == nil {
			t.Errorf("ParseTimeOfDay(%q) = %v, want an error", in, got)
		}
	}
	for _, v := range []TimeOfDay{-1, MinutesPerDay} {
		if v.Valid() {
			t.Errorf("TimeOfDay(%d).Valid() = true", v)
		}
	}
}

// window returns a Window from the names of its days and its times.
func window(t *testing.T, days, from, to string) Window {
	t.Helper()
	d, err := ParseDays(strings.Split(days, ","))
	if err != nil {
		t.Fatal(err)
	}
	f, err := ParseTimeOfDay(from)
	if err != nil {
		t.Fatal(err)
	}
	e, err := ParseTimeOfDay(to)
	if err != nil {
		t.Fatal(err)
	}
	return Window{Days: d, From: f, To: e}
}

// budapest is the zone of the daemon's default configuration.
func budapest(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Budapest")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// switches walks from start to end minute by minute and returns the moments,
// in UTC as hh:mm on the day of the change, at which the window starts (+)
// or ends (-).
func switches(w Window, loc *time.Location, start, end time.Time) []string {
	var got []string
	in := w.Contains(start, loc)
	for now := start; now.Before(end); now = now.Add(time.Minute) {
		if c := w.Contains(now, loc); c != in {
			in = c
			sign := "-"
			if c {
				sign = "+"
			}
			got = append(got, sign+now.UTC().Format("Mon 15:04"))
		}
	}
	return got
}

// TestContainsClockChanges checks the changes of the clock in Budapest in
// 2027: on 28 March the clock skips from 02:00 to 03:00 (01:00 UTC), on 31
// October it goes back from 03:00 to 02:00 (01:00 UTC). Every window starts
// and ends once.
func TestContainsClockChanges(t *testing.T) {
	loc := budapest(t)
	for _, tt := range []struct {
		name           string
		days, from, to string
		start          time.Time // the walk lasts two days from here
		want           []string
	}{
		{
			name: "spring: start in the skipped hour", days: "sun", from: "02:30", to: "05:00",
			start: time.Date(2027, 3, 27, 0, 0, 0, 0, time.UTC),
			// 03:00 CEST, the first minute after the skip; 05:00 CEST.
			want: []string{"+Sun 01:00", "-Sun 03:00"},
		},
		{
			name: "spring: end in the skipped hour", days: "sat", from: "22:00", to: "02:30",
			start: time.Date(2027, 3, 27, 0, 0, 0, 0, time.UTC),
			// 22:00 CET; 03:00 CEST.
			want: []string{"+Sat 21:00", "-Sun 01:00"},
		},
		{
			name: "spring: around the skipped hour", days: "sun", from: "08:00", to: "23:00",
			start: time.Date(2027, 3, 27, 0, 0, 0, 0, time.UTC),
			want:  []string{"+Sun 06:00", "-Sun 21:00"},
		},
		{
			name: "autumn: start in the repeated hour", days: "sun", from: "02:30", to: "05:00",
			start: time.Date(2027, 10, 30, 0, 0, 0, 0, time.UTC),
			// 02:30 CEST, the first time; 05:00 CET.
			want: []string{"+Sun 00:30", "-Sun 04:00"},
		},
		{
			name: "autumn: end in the repeated hour", days: "sat", from: "22:00", to: "02:30",
			start: time.Date(2027, 10, 30, 0, 0, 0, 0, time.UTC),
			// 22:00 CEST; 02:30 CEST, the first time.
			want: []string{"+Sat 20:00", "-Sun 00:30"},
		},
		{
			name: "autumn: inside the hour before the change", days: "sun", from: "02:00", to: "02:30",
			start: time.Date(2027, 10, 30, 0, 0, 0, 0, time.UTC),
			want:  []string{"+Sun 00:00", "-Sun 00:30"},
		},
		{
			name: "autumn: around the repeated hour", days: "sun", from: "08:00", to: "23:00",
			start: time.Date(2027, 10, 30, 0, 0, 0, 0, time.UTC),
			want:  []string{"+Sun 07:00", "-Sun 22:00"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := window(t, tt.days, tt.from, tt.to)
			got := switches(w, loc, tt.start, tt.start.Add(48*time.Hour))
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("switches = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestWallClockNoChange checks that a zone without changes of the clock
// gives the wall clock.
func TestWallClockNoChange(t *testing.T) {
	for _, loc := range []*time.Location{time.UTC, time.FixedZone("", 5*3600+30*60)} {
		now := time.Date(2027, 10, 31, 2, 15, 0, 0, loc)
		if got := wallClock(now); got != 2*60+15 {
			t.Errorf("wallClock(%v) = %v, want 02:15", now, got)
		}
	}
}
