package model_test

import (
	"testing"
	"time"

	"github.com/m-mizutani/gt"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
)

func TestBusinessCalendar_BusinessDaysSince(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	gt.NoError(t, err).Required()

	cal := &model.BusinessCalendar{
		Location: tokyo,
		Holidays: map[string]struct{}{"2026-12-31": {}},
	}

	// 2026-12-28 is a Monday.
	monday := time.Date(2026, 12, 28, 10, 0, 0, 0, tokyo)

	cases := []struct {
		name string
		cal  *model.BusinessCalendar
		from time.Time
		now  time.Time
		want int
	}{
		{"same day", cal, monday, monday.Add(5 * time.Hour), 0},
		{"next day", cal, monday, monday.AddDate(0, 0, 1), 1},
		{"holiday skipped", cal, monday, time.Date(2027, 1, 1, 9, 0, 0, 0, tokyo), 3},
		{"weekend skipped", cal, monday, time.Date(2027, 1, 4, 9, 0, 0, 0, tokyo), 4},
		{"future from counts zero", cal, monday.AddDate(0, 0, 3), monday, 0},
		{"nil calendar counts weekdays in UTC", nil,
			time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC), // Friday
			time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), // Monday
			1},
		{"day boundary follows the calendar zone", cal,
			// 2026-12-28 23:30 UTC is already Tuesday in Tokyo.
			time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC),
			time.Date(2026, 12, 28, 23, 30, 0, 0, time.UTC),
			1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gt.Number(t, tc.cal.BusinessDaysSince(tc.from, tc.now)).Equal(tc.want)
		})
	}
}

func TestBusinessCalendar_BusinessDaysSince_UnsetTimesCountZero(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	gt.NoError(t, err).Required()
	cal := &model.BusinessCalendar{Location: tokyo, Holidays: map[string]struct{}{"2026-12-31": {}}}
	monday := time.Date(2026, 12, 28, 10, 0, 0, 0, tokyo)

	cases := []struct {
		name string
		cal  *model.BusinessCalendar
		from time.Time
		now  time.Time
	}{
		{"zero from", cal, time.Time{}, monday},
		{"zero now", cal, monday, time.Time{}},
		{"both zero", cal, time.Time{}, time.Time{}},
		{"zero from on a nil calendar", nil, time.Time{}, monday},
		{"zero now on a nil calendar", nil, monday, time.Time{}},
		// The same instant in another zone is still the zero time.
		{"zero from shown in the calendar zone", cal, time.Time{}.In(tokyo), monday},
		{"0001-01-01 UTC spelled out", cal, time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), monday},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gt.Number(t, tc.cal.BusinessDaysSince(tc.from, tc.now)).Equal(0)
		})
	}
}

func TestBusinessCalendar_BusinessDaysSince_Boundaries(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	gt.NoError(t, err).Required()
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	gt.NoError(t, err).Required()

	day := func(y int, m time.Month, d int) time.Time {
		return time.Date(y, m, d, 12, 0, 0, 0, time.UTC)
	}
	holidays := func(days ...string) *model.BusinessCalendar {
		cal := &model.BusinessCalendar{Location: time.UTC, Holidays: map[string]struct{}{}}
		for _, d := range days {
			cal.Holidays[d] = struct{}{}
		}
		return cal
	}
	// 2026-12-28 is a Monday, 2026-12-31 a Thursday, 2027-01-02 a Saturday.
	thursdayOff := holidays("2026-12-31")

	cases := []struct {
		name string
		cal  *model.BusinessCalendar
		from time.Time
		now  time.Time
		want int
	}{
		{"a week with no holiday", holidays(), day(2026, 12, 28), day(2027, 1, 4), 5},
		{"a weekday holiday is not counted", thursdayOff, day(2026, 12, 28), day(2027, 1, 4), 4},
		{"a weekend holiday changes nothing", holidays("2027-01-02", "2027-01-03"), day(2026, 12, 28), day(2027, 1, 4), 5},
		{"a weekday and a weekend holiday", holidays("2026-12-31", "2027-01-02"), day(2026, 12, 28), day(2027, 1, 4), 4},

		{"from on a holiday: the start day is never counted", thursdayOff, day(2026, 12, 31), day(2027, 1, 1), 1},
		{"now on a holiday: the end day is not counted", thursdayOff, day(2026, 12, 28), day(2026, 12, 31), 2},
		{"now on the day before a holiday", thursdayOff, day(2026, 12, 28), day(2026, 12, 30), 2},
		{"now on the day after a holiday", thursdayOff, day(2026, 12, 28), day(2027, 1, 1), 3},
		{"a holiday before from", holidays("2026-12-25"), day(2026, 12, 28), day(2027, 1, 4), 5},
		{"a holiday after now", holidays("2027-01-05"), day(2026, 12, 28), day(2027, 1, 4), 5},

		{"now on a Saturday", thursdayOff, day(2026, 12, 28), day(2027, 1, 2), 3},
		{"now on a Sunday", thursdayOff, day(2026, 12, 28), day(2027, 1, 3), 3},
		{"from on a Saturday", holidays(), day(2026, 12, 26), day(2026, 12, 28), 1},
		{"from on a Sunday", holidays(), day(2026, 12, 27), day(2026, 12, 28), 1},
		{"Saturday to Sunday", holidays(), day(2026, 12, 26), day(2026, 12, 27), 0},
		{"Friday to Saturday", holidays(), day(2026, 12, 25), day(2026, 12, 26), 0},
		{"Friday to the Friday two weeks on", holidays(), day(2026, 12, 25), day(2027, 1, 8), 10},

		{"a key that is not a date names no day", holidays("not-a-date", "2026-13-40", "2026-12-3"), day(2026, 12, 28), day(2027, 1, 4), 5},

		// 2019-12-31 (Tue, the start day) and 2026-12-28 (Mon, the end day) are
		// both holidays; 2024-06-01 is a Saturday. 1824 weekdays, 8 of them off.
		{"seven years with holidays", holidays(
			"2019-12-31", "2020-01-01", "2021-05-03", "2022-12-30", "2023-07-04",
			"2024-02-29", "2024-06-01", "2025-11-27", "2026-12-25", "2026-12-28",
		), day(2019, 12, 31), day(2026, 12, 28), 1816},
		{"seven years with no holiday", nil, day(2019, 12, 31), day(2026, 12, 28), 1824},

		// 0001-01-02 is a Tuesday in the proleptic Gregorian calendar.
		{"an ancient date", nil, time.Date(1, 1, 2, 0, 0, 0, 0, time.UTC), day(2026, 12, 28), 528554},
		{"an ancient date with a holiday", thursdayOff, time.Date(1, 1, 2, 0, 0, 0, 0, time.UTC), day(2027, 1, 4), 528558},

		// Clocks went forward in New York on Sunday 2026-03-08: the days are
		// calendar days, not 24-hour spans.
		{"across a daylight saving change", &model.BusinessCalendar{Location: newYork},
			time.Date(2026, 3, 6, 23, 30, 0, 0, newYork), // Friday
			time.Date(2026, 3, 9, 0, 30, 0, 0, newYork),  // Monday
			1},
		// Summer time began in Tokyo at midnight on Sunday 1948-05-02, so that
		// day has no 00:00. Stepping from midnight to midnight slips there and
		// loses the last day; counting calendar days does not.
		{"across a midnight that does not exist", &model.BusinessCalendar{Location: tokyo},
			time.Date(1948, 4, 30, 12, 0, 0, 0, tokyo), // Friday
			time.Date(1948, 5, 4, 12, 0, 0, 0, tokyo),  // Tuesday
			2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gt.Number(t, tc.cal.BusinessDaysSince(tc.from, tc.now)).Equal(tc.want)
		})
	}
}

// businessDaysByWalking is what BusinessDaysSince must agree with: every
// calendar day after the day of from, up to the day of now, that IsBusinessDay
// accepts. Noon is used so a day is named unambiguously in any zone.
func businessDaysByWalking(c *model.BusinessCalendar, loc *time.Location, from, now time.Time) int {
	fy, fm, fd := from.In(loc).Date()
	ny, nm, nd := now.In(loc).Date()
	end := time.Date(ny, nm, nd, 12, 0, 0, 0, loc)
	n := 0
	for i := 1; ; i++ {
		d := time.Date(fy, fm, fd+i, 12, 0, 0, 0, loc)
		if d.After(end) {
			return n
		}
		if c.IsBusinessDay(d) {
			n++
		}
	}
}

func TestBusinessCalendar_BusinessDaysSince_AgreesWithWalkingTheDays(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	gt.NoError(t, err).Required()
	newYork, err := time.LoadLocation("America/New_York")
	gt.NoError(t, err).Required()

	holidays := map[string]struct{}{
		"2026-02-23": {}, "2026-03-09": {}, "2026-03-14": {}, "2026-03-15": {},
		"2026-03-20": {}, "2026-04-03": {}, "2026-11-02": {}, "2026-12-31": {},
	}
	calendars := map[string]struct {
		cal *model.BusinessCalendar
		loc *time.Location
	}{
		"nil":                    {nil, time.UTC},
		"UTC, no holidays":       {&model.BusinessCalendar{}, time.UTC},
		"Tokyo with holidays":    {&model.BusinessCalendar{Location: tokyo, Holidays: holidays}, tokyo},
		"New York with holidays": {&model.BusinessCalendar{Location: newYork, Holidays: holidays}, newYork},
	}

	// Every start day of three weeks around the New York clock change, at two
	// times of day, against every span up to five weeks either way.
	base := time.Date(2026, 2, 27, 0, 0, 0, 0, time.UTC)
	for name, tc := range calendars {
		t.Run(name, func(t *testing.T) {
			for startDay := range 21 {
				for _, startHour := range []int{3, 22} {
					from := base.AddDate(0, 0, startDay).Add(time.Duration(startHour) * time.Hour)
					for span := -3; span <= 35; span++ {
						for _, endHour := range []int{1, 23} {
							now := base.AddDate(0, 0, startDay+span).Add(time.Duration(endHour) * time.Hour)
							got := tc.cal.BusinessDaysSince(from, now)
							want := businessDaysByWalking(tc.cal, tc.loc, from, now)
							if got != want {
								gt.Number(t, got).Describef("from %s to %s", from, now).Equal(want)
							}
						}
					}
				}
			}

			// Long spans: across the year boundary, several years, and from
			// the first days the calendar can name.
			now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
			for _, from := range []time.Time{
				time.Date(2025, 12, 31, 20, 0, 0, 0, time.UTC),
				time.Date(2019, 12, 31, 20, 0, 0, 0, time.UTC),
				time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC),
				time.Date(1, 1, 2, 0, 0, 0, 0, time.UTC),
				time.Date(1, 1, 1, 0, 0, 0, 1, time.UTC),
			} {
				got := tc.cal.BusinessDaysSince(from, now)
				gt.Number(t, got).Describef("from %s", from).Equal(businessDaysByWalking(tc.cal, tc.loc, from, now))
			}
		})
	}
}

func TestBusinessCalendar_IsBusinessDay(t *testing.T) {
	cal := &model.BusinessCalendar{Holidays: map[string]struct{}{"2027-01-01": {}}}
	gt.Bool(t, cal.IsBusinessDay(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))).False()
	gt.Bool(t, cal.IsBusinessDay(time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC))).False() // Saturday
	gt.Bool(t, cal.IsBusinessDay(time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC))).True()  // Monday
}
