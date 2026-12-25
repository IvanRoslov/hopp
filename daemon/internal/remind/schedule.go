// Package remind reads and computes the times of reminders.
package remind

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Every is a repeating schedule: a clock time on some days of the week.
type Every struct {
	Days         []time.Weekday // empty = every day
	Hour, Minute int
}

var weekdays = map[string]time.Weekday{
	"mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday, "thu": time.Thursday,
	"fri": time.Friday, "sat": time.Saturday, "sun": time.Sunday,
}

// ParseEvery reads "day HH:MM" or weekdays, "mon HH:MM" and "mon,thu HH:MM".
func ParseEvery(s string) (Every, error) {
	bad := fmt.Errorf("bad schedule %q: want \"day 09:00\" or \"mon,thu 10:00\"", s)
	f := strings.Fields(s)
	if len(f) != 2 {
		return Every{}, bad
	}
	clock, err := time.Parse("15:04", f[1])
	if err != nil {
		return Every{}, bad
	}
	e := Every{Hour: clock.Hour(), Minute: clock.Minute()}
	if f[0] == "day" {
		return e, nil
	}
	for _, name := range strings.Split(f[0], ",") {
		d, ok := weekdays[name]
		if !ok {
			return Every{}, bad
		}
		e.Days = append(e.Days, d)
	}
	return e, nil
}

// Next returns the first occurrence strictly after after, in after's location.
// It walks calendar dates rather than adding 24 hours, so the clock time holds
// across a daylight saving change: each date has exactly one occurrence, also
// when the clock skips or repeats that time. A skipped time fires on its own
// date, shifted by the length of the gap: earlier or later, depending on the
// zone.
func (e Every) Next(after time.Time) time.Time {
	y, m, d := after.Date()
	// Eight days reach the same weekday next week.
	for i := 0; i <= 7; i++ {
		// Noon gives the date's weekday; no clock change moves it off the date.
		date := time.Date(y, m, d+i, 12, 0, 0, 0, after.Location())
		if len(e.Days) > 0 && !slices.Contains(e.Days, date.Weekday()) {
			continue
		}
		at := time.Date(y, m, d+i, e.Hour, e.Minute, 0, 0, after.Location())
		// time.Date may answer a skipped time with one before the gap, which at
		// midnight is the previous date: move it past the gap.
		if at.Day() != date.Day() {
			_, before := at.Zone()
			_, since := date.Zone()
			at = at.Add(time.Duration(since-before) * time.Second)
		}
		if at.After(after) {
			return at
		}
	}
	panic("remind: no next occurrence") // unreachable: every weekday is within reach
}

// ParseIn reads a delay in minutes, hours or days: "30m", "48h", "3d".
func ParseIn(s string) (time.Duration, error) {
	bad := fmt.Errorf("bad delay %q: want a positive number of minutes, hours or days, like 30m, 48h or 3d", s)
	if s == "" {
		return 0, bad
	}
	var unit time.Duration
	switch s[len(s)-1] {
	case 'm':
		unit = time.Minute
	case 'h':
		unit = time.Hour
	case 'd':
		unit = 24 * time.Hour
	default:
		return 0, bad
	}
	n, err := strconv.ParseInt(s[:len(s)-1], 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64/int64(unit) {
		return 0, bad
	}
	return time.Duration(n) * unit, nil
}

// ParseAt reads a local date and time, "2006-01-02 15:04", in loc.
func ParseAt(s string, loc *time.Location) (time.Time, error) {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("bad time %q: want \"2026-12-28 10:00\"", s)
	}
	return t, nil
}
