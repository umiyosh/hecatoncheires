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

func TestBusinessCalendar_IsBusinessDay(t *testing.T) {
	cal := &model.BusinessCalendar{Holidays: map[string]struct{}{"2027-01-01": {}}}
	gt.Bool(t, cal.IsBusinessDay(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))).False()
	gt.Bool(t, cal.IsBusinessDay(time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC))).False() // Saturday
	gt.Bool(t, cal.IsBusinessDay(time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC))).True()  // Monday
}
