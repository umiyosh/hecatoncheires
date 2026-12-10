package config_test

import (
	"fmt"
	"testing"

	"github.com/m-mizutani/gt"
	"github.com/m-mizutani/hecatoncheires/pkg/cli/config"
)

const inviteFields = `
[[fields]]
id = "inc_number"
name = "INC number"
type = "number"

[[fields]]
id = "product"
name = "Product"
type = "select"
options = [{ id = "db", name = "Database" }]

[[fields]]
id = "owners"
name = "Owners"
type = "multi-user"
`

func parseInvite(t *testing.T, slack string) ([]*config.WorkspaceConfig, error) {
	t.Helper()
	doc := fmt.Sprintf("[workspace]\nid = \"incidents\"\nname = \"Incidents\"\n%s\n[slack]\n%s\n", inviteFields, slack)
	return config.ParseWorkspaceConfigs([]config.WorkspaceConfigSource{{Name: "incidents.toml", Data: []byte(doc)}})
}

func TestCaseOnInvite_PatternReachesTheRegistry(t *testing.T) {
	configs, err := parseInvite(t, `create_on_invite = true
invite_channel_pattern = '^inc-(?P<inc_number>[0-9]+)-(?P<product>[a-z]+)'
invite_bots = ["B0INTEGRATION"]`)
	gt.NoError(t, err).Required()
	gt.Value(t, configs[0].CaseOnInvitePattern).NotNil().Required()
	gt.Bool(t, configs[0].CaseOnInvitePattern.MatchString("inc-123-db-outage")).True()

	entry, err := config.BuildWorkspaceRegistry(configs).Get("incidents")
	gt.NoError(t, err).Required()
	gt.Value(t, entry.CaseOnInvitePattern).Equal(configs[0].CaseOnInvitePattern)
	gt.Bool(t, entry.AllowsInviteBot("B0INTEGRATION")).True()
	gt.Bool(t, entry.AllowsInviteBot("B0OTHERAPP")).False()
}

func TestCaseOnInvite_OffByDefault(t *testing.T) {
	configs, err := parseInvite(t, "")
	gt.NoError(t, err).Required()
	gt.Value(t, configs[0].CaseOnInvitePattern).Nil()
	gt.Array(t, configs[0].CaseOnInviteBotIDs).Length(0)
}

func TestCaseOnInvite_InvalidSettings(t *testing.T) {
	cases := []struct {
		name  string
		slack string
		is    error
	}{
		{"enabled without a pattern", "create_on_invite = true", config.ErrMissingInviteChannelPattern},
		{"pattern without enabling", "invite_channel_pattern = '^inc-'", config.ErrInviteChannelPatternWithoutCreate},
		{"thread mode", threadModeInvite, config.ErrCreateOnInviteRequiresChannelMode},
		{"not RE2", "create_on_invite = true\ninvite_channel_pattern = '^inc-(?=x)'", config.ErrInvalidInviteChannelPattern},
		{"group names no field", "create_on_invite = true\ninvite_channel_pattern = '^inc-(?P<severity>[0-9]+)'", config.ErrInvalidInviteChannelPattern},
		{"invite_bots without enabling", `invite_bots = ["B0INTEGRATION"]`, config.ErrInvalidInviteBot},
		{"invite_bots holds a bot user id", "create_on_invite = true\ninvite_channel_pattern = '^inc-'\ninvite_bots = [\"U0INTEGRATION\"]", config.ErrInvalidInviteBot},
		{"group names a multi-user field", "create_on_invite = true\ninvite_channel_pattern = '^inc-(?P<owners>[a-z]+)'", config.ErrInvalidInviteChannelPattern},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseInvite(t, tc.slack)
			gt.Error(t, err).Is(tc.is)
		})
	}
}

const threadModeInvite = `mode = "thread"
channel = "C0123ABC"
create_on_invite = true
invite_channel_pattern = '^inc-'

[case]
initial = "TRIAGE"
closed = ["DONE"]

  [[case.status]]
  id = "TRIAGE"
  name = "Triage"
  color = "active"

  [[case.status]]
  id = "DONE"
  name = "Done"
  color = "success"
`
