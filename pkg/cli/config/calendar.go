package config

import (
	"errors"
	"time"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
)

// CalendarSection is the [calendar] section of a workspace config: the
// business-day calendar a Job run condition counts business days with.
type CalendarSection struct {
	// Timezone is an IANA time zone name (e.g. "Asia/Tokyo"). Empty means UTC.
	Timezone string `toml:"timezone"`
	// Holidays lists non-working days as YYYY-MM-DD. Saturdays and Sundays
	// are never business days and need not be listed.
	Holidays []string `toml:"holidays"`
}

// toModel validates the section and converts it. A nil section returns nil:
// the workspace counts Monday to Friday in UTC.
func (s *CalendarSection) toModel() (*model.BusinessCalendar, error) {
	if s == nil {
		return nil, nil
	}
	loc := time.UTC
	if s.Timezone != "" {
		l, err := time.LoadLocation(s.Timezone)
		if err != nil {
			return nil, goerr.Wrap(errors.Join(ErrInvalidCalendar, err), "[calendar] timezone is not a known time zone",
				goerr.V("timezone", s.Timezone))
		}
		loc = l
	}
	holidays := make(map[string]struct{}, len(s.Holidays))
	for i, h := range s.Holidays {
		d, err := time.Parse(model.CalendarDateLayout, h)
		if err != nil {
			return nil, goerr.Wrap(errors.Join(ErrInvalidCalendar, err), "[calendar] holiday must be YYYY-MM-DD",
				goerr.V("index", i), goerr.V("holiday", h))
		}
		holidays[d.Format(model.CalendarDateLayout)] = struct{}{}
	}
	return &model.BusinessCalendar{Location: loc, Holidays: holidays}, nil
}
