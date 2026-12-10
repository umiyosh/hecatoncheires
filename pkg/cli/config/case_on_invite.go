package config

import (
	"regexp"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/types"
)

// resolveCaseOnInvite validates [slack] create_on_invite and
// invite_channel_pattern and returns the compiled pattern, nil when the
// feature is off.
//
// Every named capture group of the pattern fills the Case field with the same
// id, so each one must name a text, number or select field of this workspace:
// a group naming anything else would be dropped or rejected on every invite,
// which only a config check can tell the operator about.
func (a *AppConfig) resolveCaseOnInvite() (*regexp.Regexp, error) {
	enabled := a.Slack.CreateOnInvite
	raw := a.Slack.InviteChannelPattern
	if len(a.Slack.InviteBots) > 0 && !enabled {
		return nil, goerr.Wrap(ErrInvalidInviteBot,
			"[slack] invite_bots is set but create_on_invite is not")
	}
	for _, id := range a.Slack.InviteBots {
		if !slackBotIDPattern.MatchString(id) {
			return nil, goerr.Wrap(ErrInvalidInviteBot,
				"[slack] invite_bots must hold Slack bot ids (e.g. B0123456789)",
				goerr.V("invite_bot", id))
		}
	}
	switch {
	case !enabled && raw == "":
		return nil, nil
	case !enabled:
		return nil, goerr.Wrap(ErrInviteChannelPatternWithoutCreate,
			"[slack] invite_channel_pattern is set but create_on_invite is not")
	case raw == "":
		return nil, goerr.Wrap(ErrMissingInviteChannelPattern,
			"[slack] create_on_invite requires invite_channel_pattern")
	}
	if model.CaseMode(a.Slack.Mode).IsThread() {
		return nil, goerr.Wrap(ErrCreateOnInviteRequiresChannelMode,
			"[slack] create_on_invite requires channel mode")
	}

	re, err := regexp.Compile(raw)
	if err != nil {
		return nil, goerr.Wrap(ErrInvalidInviteChannelPattern, "[slack] invite_channel_pattern is not a valid RE2 expression",
			goerr.V("pattern", raw), goerr.V("cause", err.Error()))
	}

	fieldTypes := make(map[string]types.FieldType, len(a.Fields))
	for _, f := range a.Fields {
		fieldTypes[f.ID] = types.FieldType(f.Type)
	}
	for _, name := range re.SubexpNames() {
		if name == "" {
			continue
		}
		ft, ok := fieldTypes[name]
		if !ok {
			return nil, goerr.Wrap(ErrInvalidInviteChannelPattern,
				"a named group of [slack] invite_channel_pattern does not name a case field",
				goerr.V("group", name))
		}
		if ft != types.FieldTypeText && ft != types.FieldTypeNumber && ft != types.FieldTypeSelect {
			return nil, goerr.Wrap(ErrInvalidInviteChannelPattern,
				"a named group of [slack] invite_channel_pattern must name a text, number or select field",
				goerr.V("group", name), goerr.V(FieldTypeKey, ft))
		}
	}
	return re, nil
}
