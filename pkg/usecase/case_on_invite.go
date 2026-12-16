package usecase

import (
	"context"
	"math"
	"strconv"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/auth"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/types"
	"github.com/m-mizutani/hecatoncheires/pkg/i18n"
	"github.com/m-mizutani/hecatoncheires/pkg/service/slack"
	"github.com/m-mizutani/hecatoncheires/pkg/utils/logging"
	"github.com/slack-go/slack/slackevents"
)

// createCaseOnInvite turns a channel the bot was just invited to into a Case
// ([slack] create_on_invite). It runs only for an invitation of the bot
// itself, to a public, unarchived channel of this Slack workspace alone (not
// shared with another organization) that is not configured for another purpose
// and has no Case yet, whose name matches a workspace's invite_channel_pattern.
// Every other join is left alone.
//
// teamID is the Slack workspace the event came from; a workspace that pins a
// [slack] team_id is not matched by a channel of another one.
//
// Who invited decides whether the Case is created and who reports it; see
// authorizeInviter.
func (uc *SlackUseCases) createCaseOnInvite(ctx context.Context, ev *slackevents.MemberJoinedChannelEvent, teamID string) error {
	if uc.cases == nil || uc.slackService == nil || uc.registry == nil {
		return nil
	}
	// An invitation names who invited. A join through conversations.join names
	// nobody: that is the bot linking an existing channel from the Web UI, a
	// path that creates its own Case and must not get a second one here.
	if ev.Inviter == "" || ev.Channel == "" || !caseOnInviteConfigured(uc.registry) {
		return nil
	}

	botID, err := uc.slackService.GetBotUserID(ctx)
	if err != nil {
		return goerr.Wrap(err, "resolve bot user id for case on invite")
	}
	if ev.User != botID {
		return nil
	}
	if uc.registry.IsConfiguredChannel(ev.Channel) {
		return nil
	}

	logger := logging.From(ctx)
	info, err := uc.slackService.GetChannelInfo(ctx, ev.Channel)
	if err != nil {
		return goerr.Wrap(err, "get channel invited to", goerr.V("channel_id", ev.Channel))
	}
	// A shared channel has members from another organization, any of whom
	// could invite the bot; the workspace's [authz] policy does not speak for
	// them.
	if info.IsPrivate || info.IsArchived || info.IsShared {
		logger.Info("case on invite skipped: channel is private, archived or shared",
			"channel_id", ev.Channel, "private", info.IsPrivate,
			"archived", info.IsArchived, "shared", info.IsShared)
		return nil
	}

	entry, groups := matchCaseOnInvite(uc.registry, teamID, info.Name)
	if entry == nil {
		return nil
	}
	ctx = i18n.ContextWithWorkspaceLang(ctx, entry.Language)

	reporterID, allowed, err := uc.authorizeInviter(ctx, entry, ev.Inviter, ev.Channel)
	if err != nil || !allowed {
		return err
	}
	if reporterID != "" {
		ctx = auth.ContextWithToken(ctx, &auth.Token{Sub: reporterID})
	}

	fields, err := inviteFieldValues(entry, groups)
	if err != nil {
		return goerr.Wrap(err, "read case fields from channel name",
			goerr.V("workspace_id", entry.Workspace.ID), goerr.V("channel_name", info.Name))
	}

	created, err := uc.cases.createInvitedChannelCase(ctx, entry, info, fields)
	if err != nil {
		return goerr.Wrap(err, "create case on invite",
			goerr.V("workspace_id", entry.Workspace.ID), goerr.V("channel_id", info.ID))
	}
	if created != nil {
		logger.Info("created case for invited channel",
			"workspace_id", entry.Workspace.ID, "case_id", created.ID,
			"channel_id", info.ID, "reporter_id", reporterID)
	}
	return nil
}

// authorizeInviter decides whether an invitation may create a Case in entry's
// workspace, and returns the reporter. A person must pass the workspace's
// [authz] policy and becomes the reporter. An app names no person, so nothing
// but [slack] invite_bots can authorize it; a listed app's Case has no reporter
// (model.Case.ValidateNew's scoped exception). A failed lookup is returned:
// guessing would record the wrong reporter or skip the check.
func (uc *SlackUseCases) authorizeInviter(ctx context.Context, entry *model.WorkspaceEntry, inviterID, channelID string) (string, bool, error) {
	user, err := uc.slackService.GetUserInfo(ctx, inviterID)
	if err != nil {
		return "", false, goerr.Wrap(err, "look up the inviter", goerr.V("user_id", inviterID))
	}
	if user == nil {
		return "", false, goerr.New("inviter not found", goerr.V("user_id", inviterID))
	}
	if user.IsBot {
		if !entry.AllowsInviteBot(user.BotID) {
			logging.From(ctx).Info("ignoring an invitation by an app not listed in [slack] invite_bots",
				"workspace_id", entry.Workspace.ID, "channel_id", channelID, "bot_id", user.BotID)
			return "", false, nil
		}
		return "", true, nil
	}
	if !uc.eventActorAllowed(ctx, entry.Workspace.ID, inviterID, "", channelID) {
		return "", false, nil
	}
	return inviterID, true, nil
}

// caseOnInviteConfigured reports whether any workspace enables
// create_on_invite, so a deployment without it makes no Slack call per join.
func caseOnInviteConfigured(registry *model.WorkspaceRegistry) bool {
	for _, entry := range registry.List() {
		if entry.CaseOnInvitePattern != nil {
			return true
		}
	}
	return false
}

// matchCaseOnInvite returns the first workspace, in configuration order, whose
// invite_channel_pattern matches channelName, with the named groups the match
// captured. A group that matched nothing is left out.
//
// A workspace that sets [slack] team_id only takes channels of that Slack
// workspace: under an org-level app, two Slack workspaces can each hold a
// channel of the same name. With either side unknown the name alone decides,
// as it does for a workspace-level app.
func matchCaseOnInvite(registry *model.WorkspaceRegistry, teamID, channelName string) (*model.WorkspaceEntry, map[string]string) {
	for _, entry := range registry.List() {
		re := entry.CaseOnInvitePattern
		if re == nil || entry.IsThreadMode() {
			continue
		}
		if entry.SlackTeamID != "" && teamID != "" && entry.SlackTeamID != teamID {
			continue
		}
		m := re.FindStringSubmatch(channelName)
		if m == nil {
			continue
		}
		groups := make(map[string]string)
		for i, name := range re.SubexpNames() {
			if name != "" && m[i] != "" {
				groups[name] = m[i]
			}
		}
		return entry, groups
	}
	return nil, nil
}

// inviteFieldValues turns the captured groups into Case field values. Config
// loading guarantees each group names a text, number or select field; a number
// that does not parse, or parses to NaN or an infinity ("nan" and "inf" are
// valid ParseFloat inputs), is rejected rather than dropped or stored.
func inviteFieldValues(entry *model.WorkspaceEntry, groups map[string]string) (map[string]model.FieldValue, error) {
	out := make(map[string]model.FieldValue, len(groups))
	if entry.FieldSchema == nil {
		return out, nil
	}
	for _, def := range entry.FieldSchema.Fields {
		raw, ok := groups[def.ID]
		if !ok {
			continue
		}
		var value any = raw
		if def.Type == types.FieldTypeNumber {
			n, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
				return nil, goerr.Wrap(ErrInvalidArgument, "captured value is not a finite number",
					goerr.V("field_id", def.ID), goerr.V("value", raw))
			}
			value = n
		}
		out[def.ID] = model.FieldValue{FieldID: types.FieldID(def.ID), Type: def.Type, Value: value}
	}
	return out, nil
}

// createInvitedChannelCase creates the Case for a channel the bot was invited
// to and runs the usual channel-mode activation on that channel (invites,
// bookmark, welcome messages, member sync, the created lifecycle event). The
// Case is titled after the channel and marked SlackChannelImported, so a later
// title change does not rename the channel.
//
// A Case already linked to the channel, in any workspace, makes this a no-op:
// Slack redelivers events, and a bot removed and invited again must not get a
// second Case.
func (uc *CaseUseCase) createInvitedChannelCase(ctx context.Context, entry *model.WorkspaceEntry, info *slack.ChannelInfo, fields map[string]model.FieldValue) (*model.Case, error) {
	linked, _, err := uc.findCaseBySlackChannelInAnyWorkspace(ctx, info.ID)
	if err != nil {
		return nil, err
	}
	if linked != nil {
		return nil, nil
	}
	return uc.createChannelModeCase(ctx, entry.Workspace.ID, entry, info.Name, "", nil, fields, false, false, "", "", info.ID, nil, true)
}
