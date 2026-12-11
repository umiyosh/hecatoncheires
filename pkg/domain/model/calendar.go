package model

import (
	"time"
)

// CalendarDateLayout is the form a holiday is written in ([calendar] holidays)
// and the key BusinessCalendar stores it under.
const CalendarDateLayout = "2006-01-02"

// BusinessCalendar counts business days: Monday to Friday in Location, minus
// the listed Holidays. It is the workspace's [calendar] section. A nil
// calendar counts Monday to Friday in UTC with no holidays, so a workspace that
// configures none still gets a usable figure.
type BusinessCalendar struct {
	// Location is the time zone a day is judged in. nil means UTC.
	Location *time.Location
	// Holidays holds every non-working weekday, keyed by CalendarDateLayout.
	Holidays map[string]struct{}
}

func (c *BusinessCalendar) location() *time.Location {
	if c == nil || c.Location == nil {
		return time.UTC
	}
	return c.Location
}

// IsBusinessDay reports whether the calendar day d (in the calendar's time
// zone) is a working day.
func (c *BusinessCalendar) IsBusinessDay(d time.Time) bool {
	d = d.In(c.location())
	switch d.Weekday() {
	case time.Saturday, time.Sunday:
		return false
	}
	if c == nil {
		return true
	}
	_, holiday := c.Holidays[d.Format(CalendarDateLayout)]
	return !holiday
}

// BusinessDaysSince counts the business days that ended after from, up to and
// including the day of now. A time on Monday read on the following Monday is 5
// business days old; anything read on its own day is 0. A from after now
// counts 0.
func (c *BusinessCalendar) BusinessDaysSince(from, now time.Time) int {
	loc := c.location()
	start := dayStart(from.In(loc))
	end := dayStart(now.In(loc))
	n := 0
	for d := start.AddDate(0, 0, 1); !d.After(end); d = d.AddDate(0, 0, 1) {
		if c.IsBusinessDay(d) {
			n++
		}
	}
	return n
}

func dayStart(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}
