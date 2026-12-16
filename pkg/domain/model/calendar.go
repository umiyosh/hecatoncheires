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
// counts 0, and so does a zero from or now: an unset time has no age.
//
// The cost depends on the number of holidays, not on the span: a run condition
// calls this for every (Job, Case) pair of every sweep, and a date field can
// hold a day centuries away.
func (c *BusinessCalendar) BusinessDaysSince(from, now time.Time) int {
	if from.IsZero() || now.IsZero() {
		return 0
	}
	loc := c.location()
	start, startWeekday := civilDay(from.In(loc))
	end, _ := civilDay(now.In(loc))
	span := end - start
	if span <= 0 {
		return 0
	}

	// Every full week holds five weekdays; the days left over follow the
	// start day's weekday.
	n := span / 7 * 5
	for i := int64(1); i <= span%7; i++ {
		if isWeekday(time.Weekday((int64(startWeekday) + i) % 7)) {
			n++
		}
	}
	if c == nil {
		return int(n)
	}
	for key := range c.Holidays {
		h, err := time.Parse(CalendarDateLayout, key)
		if err != nil {
			// IsBusinessDay looks a day up by its formatted date, so a key
			// that is not one never names a day.
			continue
		}
		day, weekday := civilDay(h)
		if day > start && day <= end && isWeekday(weekday) {
			n--
		}
	}
	return int(n)
}

const secondsPerDay = 24 * 60 * 60

// civilDay returns the calendar date t falls on as a day number, and its
// weekday. Day numbers of two dates differ by the calendar days between them
// whatever the time zone, which a difference of instants does not across a
// daylight saving change.
func civilDay(t time.Time) (int64, time.Weekday) {
	y, m, d := t.Date()
	u := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	// A UTC midnight is a whole number of days from the epoch on either side
	// of it, so the division is exact.
	return u.Unix() / secondsPerDay, u.Weekday()
}

func isWeekday(d time.Weekday) bool {
	return d != time.Saturday && d != time.Sunday
}
