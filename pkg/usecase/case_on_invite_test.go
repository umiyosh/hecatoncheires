package usecase_test

import (
	"context"
	"regexp"
	"testing"

	"github.com/m-mizutani/gt"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/config"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/types"
	"github.com/m-mizutani/hecatoncheires/pkg/repository/agentarchive"
	"github.com/m-mizutani/hecatoncheires/pkg/repository/memory"
	"github.com/m-mizutani/hecatoncheires/pkg/service/slack"
	"github.com/m-mizutani/hecatoncheires/pkg/usecase"
	"github.com/slack-go/slack/slackevents"
)

const (
	inviteWS        = "ws-incidents"
	inviteOtherWS   = "ws-plain"
	inviteBotID     = "UBOT001" // what mockSlackService.GetBotUserID answers
	inviteHuman     = "U-HUMAN"
	inviteIntegBot  = "U-INTEGRATION-BOT"
	inviteIntegApp  = "B0INTEGRATION"
	inviteOtherBot  = "U-OTHER-BOT"
	inviteOtherApp  = "B0OTHERAPP"
	inviteChannelID = "C-INC-123"
)

// inviteFixture is a channel-mode workspace with create_on_invite enabled, a
// second channel-mode workspace without it, and a fake Slack that knows one
// person and one integration bot.
type inviteFixture struct {
	repo     interfaces.Repository
	slack    *mockSlackService
	uc       *usecase.UseCases
	pub      *recordingCaseEventPublisher
	channels map[string]*slack.ChannelInfo
	created  int
	renamed  []string
	ephemera []string
}

func newInviteFixture(t *testing.T, opts ...usecase.Option) *inviteFixture {
	t.Helper()
	f := &inviteFixture{repo: memory.New(), channels: map[string]*slack.ChannelInfo{}}
	registry := model.NewWorkspaceRegistry()
	registry.Register(&model.WorkspaceEntry{
		Workspace: model.Workspace{ID: inviteWS, Name: "Incidents"},
		CaseMode:  model.CaseModeChannel,
		FieldSchema: &config.FieldSchema{Fields: []config.FieldDefinition{
			{ID: "inc_number", Name: "INC number", Type: types.FieldTypeNumber},
			{ID: "product", Name: "Product", Type: types.FieldTypeSelect,
				Options: []config.FieldOption{{ID: "db", Name: "Database"}, {ID: "api", Name: "API"}}},
		}},
		CaseOnInvitePattern: regexp.MustCompile(`^inc-(?P<inc_number>[0-9]+)-(?P<product>[a-z]+)(?:-.*)?$`),
		CaseOnInviteBotIDs:  []string{inviteIntegApp},
	})
	registry.Register(&model.WorkspaceEntry{
		Workspace:   model.Workspace{ID: inviteOtherWS, Name: "Plain"},
		CaseMode:    model.CaseModeChannel,
		FieldSchema: &config.FieldSchema{},
	})

	f.slack = &mockSlackService{
		getChannelInfoFn: func(_ context.Context, id string) (*slack.ChannelInfo, error) {
			info, ok := f.channels[id]
			if !ok {
				return nil, slack.ErrChannelUnavailable
			}
			return info, nil
		},
		getConversationMembersFn: func(_ context.Context, _ string) ([]string, error) {
			return []string{inviteBotID, inviteHuman}, nil
		},
		getUserInfoFn: func(_ context.Context, id string) (*slack.User, error) {
			switch id {
			case inviteIntegBot:
				return &slack.User{ID: id, Name: id, IsBot: true, BotID: inviteIntegApp}, nil
			case inviteOtherBot:
				return &slack.User{ID: id, Name: id, IsBot: true, BotID: inviteOtherApp}, nil
			}
			return &slack.User{ID: id, Name: id}, nil
		},
		createChannelFn: func(_ context.Context, _ int64, _ string, _ string) (string, error) {
			f.created++
			return "C-NEW", nil
		},
		renameChannelFn: func(_ context.Context, channelID string, _ int64, _ string, _ string) error {
			f.renamed = append(f.renamed, channelID)
			return nil
		},
		postEphemeralFn: func(_ context.Context, _ string, userID string, _ string) error {
			f.ephemera = append(f.ephemera, userID)
			return nil
		},
	}
	base := []usecase.Option{
		usecase.WithSlackService(f.slack),
		usecase.WithLLMClient(newScriptedClient(nil)),
		usecase.WithEmbedClient(&mockLLMClient{}),
		usecase.WithHistoryRepository(agentarchive.NewMemoryHistoryRepository()),
		usecase.WithTraceRepository(agentarchive.NewMemoryTraceRepository()),
	}
	f.uc = usecase.New(f.repo, registry, append(base, opts...)...)
	f.pub = &recordingCaseEventPublisher{}
	f.uc.Case.SetEventPublisher(f.pub)

	gt.NoError(t, f.repo.SlackUser().SaveMany(context.Background(), []*model.SlackUser{
		{ID: inviteHuman, Name: "alice", RealName: "Alice"},
	})).Required()
	f.channels[inviteChannelID] = &slack.ChannelInfo{ID: inviteChannelID, Name: "inc-123-db-outage", IsMember: true}
	return f
}

func (f *inviteFixture) invite(t *testing.T, user, inviter, channelID string) {
	t.Helper()
	gt.NoError(t, f.uc.Slack.HandleSlackEvent(context.Background(), &slackevents.EventsAPIEvent{
		Type: slackevents.CallbackEvent,
		InnerEvent: slackevents.EventsAPIInnerEvent{
			Type: "member_joined_channel",
			Data: &slackevents.MemberJoinedChannelEvent{
				Type: "member_joined_channel", User: user, Inviter: inviter, Channel: channelID,
			},
		},
	})).Required()
}

func (f *inviteFixture) cases(t *testing.T, workspaceID string) []*model.Case {
	t.Helper()
	cs, err := f.repo.Case().List(context.Background(), workspaceID)
	gt.NoError(t, err).Required()
	return cs
}

func TestCaseOnInvite_PersonInvitesTheBot(t *testing.T) {
	f := newInviteFixture(t)
	f.invite(t, inviteBotID, inviteHuman, inviteChannelID)

	cs := f.cases(t, inviteWS)
	gt.Array(t, cs).Length(1).Required()
	c := cs[0]
	gt.Value(t, c.Title).Equal("inc-123-db-outage")
	gt.Value(t, c.SlackChannelID).Equal(inviteChannelID)
	gt.Value(t, c.ReporterID).Equal(inviteHuman)
	gt.Bool(t, c.SlackChannelImported).True()
	gt.Bool(t, c.IsPrivate).False()
	gt.Value(t, c.Status).Equal(types.CaseStatusOpen)
	gt.Value(t, c.FieldValues["inc_number"].Value).Equal(float64(123))
	gt.Value(t, c.FieldValues["product"].Value).Equal("db")
	// The channel exists already: none is created, and the member sync ran.
	gt.Number(t, f.created).Equal(0)
	gt.Value(t, c.ChannelUserIDs).Equal([]string{inviteHuman})
	// Jobs subscribed to case creation see it.
	gt.Array(t, f.pub.events).Length(1).Required()
	gt.Value(t, f.pub.events[0].lifecycle).Equal(model.CaseLifecycleCreated)
	gt.Value(t, f.pub.events[0].caseID).Equal(c.ID)

	gt.Array(t, f.cases(t, inviteOtherWS)).Length(0)
}

func TestCaseOnInvite_IntegrationBotInvitesTheBot(t *testing.T) {
	f := newInviteFixture(t)
	f.invite(t, inviteBotID, inviteIntegBot, inviteChannelID)

	cs := f.cases(t, inviteWS)
	gt.Array(t, cs).Length(1).Required()
	gt.Value(t, cs[0].ReporterID).Equal("")
	gt.Bool(t, cs[0].SlackChannelImported).True()

	stored, err := f.repo.Case().Get(context.Background(), inviteWS, cs[0].ID)
	gt.NoError(t, err).Required()
	gt.Value(t, stored.ReporterID).Equal("")
}

func TestCaseOnInvite_RedeliveryAndReinviteCreateNothingMore(t *testing.T) {
	f := newInviteFixture(t)
	f.invite(t, inviteBotID, inviteHuman, inviteChannelID)
	f.invite(t, inviteBotID, inviteHuman, inviteChannelID)
	f.invite(t, inviteBotID, inviteIntegBot, inviteChannelID)

	gt.Array(t, f.cases(t, inviteWS)).Length(1)
	gt.Array(t, f.pub.events).Length(1)
}

func TestCaseOnInvite_JoinsThatAreNotHandled(t *testing.T) {
	cases := map[string]func(f *inviteFixture) (user, inviter, channel string){
		"another member joined": func(_ *inviteFixture) (string, string, string) {
			return inviteHuman, "U-SOMEONE", inviteChannelID
		},
		"the bot joined by itself (no inviter)": func(_ *inviteFixture) (string, string, string) {
			return inviteBotID, "", inviteChannelID
		},
		"private channel": func(f *inviteFixture) (string, string, string) {
			f.channels["G-INC-1"] = &slack.ChannelInfo{ID: "G-INC-1", Name: "inc-1-db", IsPrivate: true, IsMember: true}
			return inviteBotID, inviteHuman, "G-INC-1"
		},
		"channel shared with another organization": func(f *inviteFixture) (string, string, string) {
			f.channels["C-INC-3"] = &slack.ChannelInfo{ID: "C-INC-3", Name: "inc-3-db", IsShared: true, IsMember: true}
			return inviteBotID, inviteHuman, "C-INC-3"
		},
		"an app not listed in invite_bots invited the bot": func(_ *inviteFixture) (string, string, string) {
			return inviteBotID, inviteOtherBot, inviteChannelID
		},
		"archived channel": func(f *inviteFixture) (string, string, string) {
			f.channels["C-INC-2"] = &slack.ChannelInfo{ID: "C-INC-2", Name: "inc-2-db", IsArchived: true, IsMember: true}
			return inviteBotID, inviteHuman, "C-INC-2"
		},
		"name does not match": func(f *inviteFixture) (string, string, string) {
			f.channels["C-RANDOM"] = &slack.ChannelInfo{ID: "C-RANDOM", Name: "random-chat", IsMember: true}
			return inviteBotID, inviteHuman, "C-RANDOM"
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := newInviteFixture(t)
			user, inviter, channel := setup(f)
			f.invite(t, user, inviter, channel)
			gt.Array(t, f.cases(t, inviteWS)).Length(0)
			gt.Array(t, f.cases(t, inviteOtherWS)).Length(0)
			gt.Array(t, f.pub.events).Length(0)
		})
	}
}

func TestCaseOnInvite_AnInviterDeniedTheWorkspaceCreatesNothing(t *testing.T) {
	registry := model.NewWorkspaceRegistry()
	registry.Register(&model.WorkspaceEntry{Workspace: model.Workspace{ID: inviteWS}})
	f := newInviteFixture(t, usecase.WithWorkspaceAccess(denyingAccess(t, registry, inviteWS)))
	f.invite(t, inviteBotID, inviteHuman, inviteChannelID)

	gt.Array(t, f.cases(t, inviteWS)).Length(0)
	// The person is told why nothing happened.
	gt.Value(t, f.ephemera).Equal([]string{inviteHuman})
}

func TestCaseOnInvite_ACapturedValueOutsideTheSchemaCreatesNothing(t *testing.T) {
	f := newInviteFixture(t)
	// "web" is not an option of the product select field.
	f.channels["C-INC-9"] = &slack.ChannelInfo{ID: "C-INC-9", Name: "inc-9-web", IsMember: true}
	err := f.uc.Slack.HandleSlackEvent(context.Background(), &slackevents.EventsAPIEvent{
		Type: slackevents.CallbackEvent,
		InnerEvent: slackevents.EventsAPIInnerEvent{
			Type: "member_joined_channel",
			Data: &slackevents.MemberJoinedChannelEvent{User: inviteBotID, Inviter: inviteHuman, Channel: "C-INC-9"},
		},
	})
	gt.Value(t, err).NotNil()
	gt.Array(t, f.cases(t, inviteWS)).Length(0)
}

func TestCaseOnInvite_ATitleChangeKeepsTheChannelName(t *testing.T) {
	f := newInviteFixture(t)
	f.invite(t, inviteBotID, inviteHuman, inviteChannelID)
	cs := f.cases(t, inviteWS)
	gt.Array(t, cs).Length(1).Required()

	title := "Database outage"
	updated, err := f.uc.Case.UpdateCase(context.Background(), inviteWS, cs[0].ID, usecase.CaseUpdate{Title: &title})
	gt.NoError(t, err).Required()
	gt.Value(t, updated.Title).Equal(title)
	gt.Array(t, f.renamed).Length(0)

	// A Case whose channel the application created is still renamed.
	own, err := f.repo.Case().Create(context.Background(), inviteOtherWS, &model.Case{
		Title: "Sample case 1", Status: types.CaseStatusOpen, ReporterID: inviteHuman, SlackChannelID: "C-OWN",
	})
	gt.NoError(t, err).Required()
	_, err = f.uc.Case.UpdateCase(context.Background(), inviteOtherWS, own.ID, usecase.CaseUpdate{Title: &title})
	gt.NoError(t, err).Required()
	gt.Value(t, f.renamed).Equal([]string{"C-OWN"})
}
