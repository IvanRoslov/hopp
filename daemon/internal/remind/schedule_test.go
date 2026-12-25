package remind

import (
	"testing"
	"time"
)

// 2026-12-28 is a Monday.
func utc(day, hour, minute int) time.Time {
	return time.Date(2026, 12, day, hour, minute, 0, 0, time.UTC)
}

func mustEvery(t *testing.T, s string) Every {
	t.Helper()
	e, err := ParseEvery(s)
	if err != nil {
		t.Fatalf("ParseEvery(%q): %v", s, err)
	}
	return e
}

func wantTimes(t *testing.T, e Every, after time.Time, want ...time.Time) {
	t.Helper()
	for _, w := range want {
		got := e.Next(after)
		if !got.Equal(w) {
			t.Fatalf("Next(%s) = %s, want %s", after, got, w)
		}
		after = got
	}
}

func TestNextIsStrictlyAfter(t *testing.T) {
	e := mustEvery(t, "mon 10:00")
	wantTimes(t, e, utc(28, 10, 0), time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC))
	wantTimes(t, e, utc(28, 9, 59), utc(28, 10, 0))
}

func TestNextSeveralDays(t *testing.T) {
	wantTimes(t, mustEvery(t, "mon,thu 10:00"), utc(28, 10, 0),
		utc(31, 10, 0), time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC))
}

func TestNextEveryDay(t *testing.T) {
	wantTimes(t, mustEvery(t, "day 09:00"), utc(28, 8, 0), utc(28, 9, 0), utc(29, 9, 0))
}

// Europe/Berlin skips 02:00-03:00 on 2027-03-28 and repeats it on 2027-10-31.
func TestNextAcrossDaylightSaving(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	e := mustEvery(t, "day 02:30")
	for _, from := range []time.Time{
		time.Date(2027, 3, 26, 12, 0, 0, 0, loc),
		time.Date(2027, 10, 29, 12, 0, 0, 0, loc),
	} {
		at := from
		for i := 1; i <= 4; i++ {
			at = e.Next(at)
			want := from.AddDate(0, 0, i).Format("2006-01-02")
			if got := at.Format("2006-01-02"); got != want {
				t.Fatalf("occurrence %d from %s falls on %s, want %s", i, from, got, want)
			}
		}
	}
}

// Santiago and Havana skip midnight itself, so 00:30 does not exist on the
// day of the change; that day still has its one occurrence.
func TestNextAcrossSkippedMidnight(t *testing.T) {
	for zone, gap := range map[string]time.Time{
		"America/Santiago": time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC),
		"America/Havana":   time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC),
	} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		e := mustEvery(t, "day 00:30")
		from := time.Date(gap.Year(), gap.Month(), gap.Day()-3, 12, 0, 0, 0, loc)
		at := from
		for i := 1; i <= 5; i++ {
			at = e.Next(at)
			want := from.AddDate(0, 0, i).Format("2006-01-02")
			if got := at.Format("2006-01-02"); got != want {
				t.Errorf("%s: occurrence %d falls at %s, want on %s", zone, i, at, want)
				break
			}
		}
	}
}

func TestNextWeekdayAcrossSkippedMidnight(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}
	got := mustEvery(t, "sun 00:30").Next(time.Date(2026, 9, 3, 12, 0, 0, 0, loc))
	if d := got.Format("Mon 2006-01-02"); d != "Sun 2026-09-06" {
		t.Fatalf("Next = %s, want Sun 2026-09-06", got)
	}
}

// Asked during the second pass through the doubled hour, the day's one
// occurrence is over.
func TestNextAfterDoubledHour(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	e := mustEvery(t, "day 02:30")
	first := e.Next(time.Date(2027, 10, 30, 12, 0, 0, 0, loc))
	got := e.Next(first.Add(45 * time.Minute))
	if d := got.Format("2006-01-02 15:04"); d != "2027-11-01 02:30" {
		t.Fatalf("Next = %s, want 2027-11-01 02:30", d)
	}
}

func TestParseIn(t *testing.T) {
	for s, want := range map[string]time.Duration{"30m": 30 * time.Minute, "48h": 48 * time.Hour, "3d": 72 * time.Hour} {
		if got, err := ParseIn(s); err != nil || got != want {
			t.Errorf("ParseIn(%q) = %v, %v, want %v", s, got, err, want)
		}
	}
}

func TestParseAt(t *testing.T) {
	loc := time.FixedZone("x", 3*3600)
	got, err := ParseAt("2026-12-28 10:00", loc)
	if want := time.Date(2026, 12, 28, 7, 0, 0, 0, time.UTC); err != nil || !got.Equal(want) {
		t.Fatalf("ParseAt = %v, %v, want %v", got, err, want)
	}
}

func TestParseRefuses(t *testing.T) {
	for _, s := range []string{"", "mon 25:00", "mon", "xyz 10:00", "mon, 10:00", "day,mon 10:00", "mon 10:00 x"} {
		if e, err := ParseEvery(s); err == nil {
			t.Errorf("ParseEvery(%q) = %+v, want an error", s, e)
		}
	}
	for _, s := range []string{"", "0h", "-1h", "1.5h", "10", "h", "1w", "999999999999d"} {
		if d, err := ParseIn(s); err == nil {
			t.Errorf("ParseIn(%q) = %v, want an error", s, d)
		}
	}
	for _, s := range []string{"", "2026-13-01 10:00", "2026-12-28", "10:00"} {
		if at, err := ParseAt(s, time.UTC); err == nil {
			t.Errorf("ParseAt(%q) = %v, want an error", s, at)
		}
	}
}
