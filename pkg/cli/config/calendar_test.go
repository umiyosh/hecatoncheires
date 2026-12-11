package config_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/m-mizutani/gt"
	"github.com/m-mizutani/hecatoncheires/pkg/cli/config"
)

func parseCalendar(t *testing.T, body string) (*config.WorkspaceConfig, error) {
	t.Helper()
	doc := fmt.Sprintf(`
[workspace]
id = "incidents"
name = "Incidents"

%s
`, body)
	configs, err := config.ParseWorkspaceConfigs([]config.WorkspaceConfigSource{
		{Name: "incidents.toml", Data: []byte(doc)},
	})
	if err != nil {
		return nil, err
	}
	return configs[0], nil
}

func TestCalendar_Parsed(t *testing.T) {
	wc, err := parseCalendar(t, `
[calendar]
timezone = "Asia/Tokyo"
holidays = ["2026-12-31", "2027-01-01"]
`)
	gt.NoError(t, err).Required()
	gt.Value(t, wc.Calendar).NotNil().Required()
	gt.String(t, wc.Calendar.Location.String()).Equal("Asia/Tokyo")
	// Thursday 2026-12-31 is listed, Wednesday 2026-12-30 is not.
	gt.Bool(t, wc.Calendar.IsBusinessDay(time.Date(2026, 12, 31, 12, 0, 0, 0, wc.Calendar.Location))).False()
	gt.Bool(t, wc.Calendar.IsBusinessDay(time.Date(2026, 12, 30, 12, 0, 0, 0, wc.Calendar.Location))).True()

	registry := config.BuildWorkspaceRegistry([]*config.WorkspaceConfig{wc})
	entry, err := registry.Get("incidents")
	gt.NoError(t, err).Required()
	gt.Value(t, entry.Calendar).Equal(wc.Calendar)
}

func TestCalendar_AbsentIsNil(t *testing.T) {
	wc, err := parseCalendar(t, "")
	gt.NoError(t, err).Required()
	gt.Value(t, wc.Calendar).Nil()
}

func TestCalendar_Invalid(t *testing.T) {
	for name, body := range map[string]string{
		"unknown time zone": "[calendar]\ntimezone = \"Mars/Olympus\"",
		"malformed holiday": "[calendar]\nholidays = [\"2026/12/31\"]",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseCalendar(t, body)
			gt.Error(t, err).Is(config.ErrInvalidCalendar)
		})
	}
}
