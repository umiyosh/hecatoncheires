package usecase

import (
	"context"
	"strings"
	"time"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/slack"
	"github.com/m-mizutani/hecatoncheires/pkg/i18n"
	slacksvc "github.com/m-mizutani/hecatoncheires/pkg/service/slack"
	"github.com/m-mizutani/hecatoncheires/pkg/utils/errutil"
	"github.com/m-mizutani/hecatoncheires/pkg/utils/logging"
	"github.com/slack-go/slack/slackevents"
)

// SlackUseCases handles Slack-related business logic
type SlackUseCases struct {
	repo            interfaces.Repository
	registry        *model.WorkspaceRegistry
	agent           *AgentUseCase
	slackService    slacksvc.Service
	mentionProposal *MentionProposalUseCase
	workspaceAccess interfaces.WorkspaceAuthorizer
	// cases creates a Case for a channel the bot is invited to ([slack]
	// create_on_invite). Nil leaves invitations to the member sync alone.
	cases *CaseUseCase
}

// NewSlackUseCases creates a new SlackUseCases instance. agent and
// mentionProposal are mandatory — Slack mention dispatch requires both.
func NewSlackUseCases(repo interfaces.Repository, registry *model.WorkspaceRegistry, agent *AgentUseCase, mentionProposal *MentionProposalUseCase, slackService slacksvc.Service) *SlackUseCases {
	return &SlackUseCases{
		repo:            repo,
		registry:        registry,
		agent:           agent,
		mentionProposal: mentionProposal,
		slackService:    slackService,
		workspaceAccess: allowAllWorkspaces(),
	}
}

// contextWithUserLang fetches the Slack user's locale and embeds the detected language into the context.
// If the locale cannot be fetched, the context is returned unchanged (defaultLang will be used).
func (uc *SlackUseCases) contextWithUserLang(ctx context.Context, userID string) context.Context {
	return contextWithSlackUserLang(ctx, uc.slackService, userID)
}

// contextWithSlackUserLang fetches the Slack user's locale and embeds the detected language into the context.
func contextWithSlackUserLang(ctx context.Context, svc slacksvc.Service, userID string) context.Context {
	if svc == nil || userID == "" {
		return ctx
	}
	user, err := svc.GetUserInfo(ctx, userID)
	if err != nil || user == nil {
		if err != nil {
			// Locale fetch failures are normal-flow: bot users, deleted users,
			// transient Slack API hiccups. Tag as benign so the operator sees
			// it in logs but Sentry stays quiet.
			errutil.Handle(ctx, goerr.Wrap(err, "failed to get user locale for i18n",
				goerr.V("user_id", userID),
				goerr.T(errutil.TagBenign),
			), "failed to get user locale for i18n")
		}
		return ctx
	}
	if lang := i18n.DetectLang(user.Locale); lang != "" {
		return i18n.ContextWithLang(ctx, lang)
	}
	return ctx
}

// HandleSlackEvent processes Slack Events API events
func (uc *SlackUseCases) HandleSlackEvent(ctx context.Context, event *slackevents.EventsAPIEvent) error {
	// Handle member_joined_channel / member_left_channel events
	switch event.InnerEvent.Type {
	case "member_joined_channel", "member_left_channel":
		return uc.handleMembershipEvent(ctx, event)
	case "reaction_added":
		// Reaction-triggered case creation. Handled before slack.NewMessage so a
		// reaction event does not fall through to the "unsupported type" path.
		return uc.handleReactionEvent(ctx, event)
	}

	// Convert event to domain model
	msg := slacksvc.MessageFromEvent(ctx, event)
	if msg == nil {
		// Unsupported event type: slack.NewMessage returned nil. This is an
		// unexpected path — surface to Sentry so we notice schema drift or
		// new event types we forgot to wire.
		errutil.Handle(ctx, goerr.New("unsupported slack event type",
			goerr.V("type", event.Type),
			goerr.V("innerType", event.InnerEvent.Type),
		), "unsupported slack event type")
		return nil
	}

	// Save the message
	if err := uc.HandleSlackMessage(ctx, msg); err != nil {
		return goerr.Wrap(err, "failed to handle slack message")
	}

	// Dispatch app_mention events:
	//   - In a channel already bound to a Case → existing AgentUseCase flow
	//   - Otherwise → MentionProposalUseCase (Slack-mention case-draft flow)
	//
	// Both branches require Slack/LLM to be wired (agent and mentionProposal are
	// constructed together with slackService in usecase.New). When Slack is
	// not wired (e.g. unit tests that only exercise message storage), skip
	// dispatch entirely.
	// Thread-mode monitored channel takes precedence: app_mention inside a
	// case thread runs the thread-mode investigation agent; a top-level
	// mention is ignored here because the accompanying `message` event drives
	// case creation.
	if threadEntry, isThread := uc.threadModeEntry(msg.ChannelID()); isThread {
		uc.handleThreadModeEvent(ctx, event, msg, threadEntry)
		return nil
	}

	if appMention, ok := event.InnerEvent.Data.(*slackevents.AppMentionEvent); ok {
		if caseWS, isCaseBound := uc.caseBoundWorkspace(ctx, appMention.Channel); isCaseBound {
			if uc.agent == nil {
				return nil
			}
			ctx = i18n.ContextWithWorkspaceLang(ctx, uc.registry.Language(caseWS))
			if !uc.eventActorAllowed(ctx, caseWS, appMention.User, appMention.BotID, appMention.Channel) {
				return nil
			}
			if err := uc.agent.HandleAgentMention(ctx, msg); err != nil {
				errutil.Handle(ctx, goerr.Wrap(err, "failed to handle agent mention",
					goerr.V("channel_id", msg.ChannelID()),
					goerr.V("message_id", msg.ID()),
					goerr.V("user_id", msg.UserID()),
				), "failed to handle agent mention")
			}
			return nil
		}

		// A mention in a workspace channel (channel-mode WS) runs the
		// cross-case workspace agent, not the draft-proposal flow.
		if wsEntry, isWSChannel := uc.registry.FindByWorkspaceChannel(appMention.Channel); isWSChannel {
			if uc.agent == nil {
				return nil
			}
			ctx = i18n.ContextWithWorkspaceLang(ctx, wsEntry.Language)
			if !uc.eventActorAllowed(ctx, wsEntry.Workspace.ID, appMention.User, appMention.BotID, appMention.Channel) {
				return nil
			}
			ctx = uc.contextWithUserLang(ctx, appMention.User)
			if err := uc.agent.HandleWorkspaceAgentMention(ctx, msg, wsEntry); err != nil {
				errutil.Handle(ctx, goerr.Wrap(err, "failed to handle workspace channel mention",
					goerr.V("channel_id", appMention.Channel),
					goerr.V("user_id", appMention.User),
					goerr.V("workspace_id", wsEntry.Workspace.ID),
				), "failed to handle workspace channel mention")
			}
			return nil
		}

		if uc.mentionProposal == nil {
			return nil
		}
		ctx = uc.contextWithUserLang(ctx, appMention.User)
		if err := uc.mentionProposal.HandleAppMention(ctx, appMention); err != nil {
			errutil.Handle(ctx, goerr.Wrap(err, "failed to handle mention draft",
				goerr.V("channel_id", appMention.Channel),
				goerr.V("user_id", appMention.User),
				goerr.V("event_ts", appMention.EventTimeStamp),
			), "failed to handle mention draft")
		}
		return nil
	}

	// Thread-reply route: F1-F8 filters (see docs/slack-mention-case-draft.md
	// §dispatcher) decide whether a `message` event should resume an open-mode
	// draft turn. App-mention duplicates land here too — F5 drops them so
	// only the app_mention path runs.
	if msgEv, ok := event.InnerEvent.Data.(*slackevents.MessageEvent); ok {
		if uc.mentionProposal == nil {
			return nil
		}
		if !uc.shouldResumeOnReply(ctx, msgEv) {
			return nil
		}
		ctx = uc.contextWithUserLang(ctx, msgEv.User)
		if err := uc.mentionProposal.HandleThreadReply(ctx, msgEv); err != nil {
			errutil.Handle(ctx, goerr.Wrap(err, "failed to handle thread reply resume",
				goerr.V("channel_id", msgEv.Channel),
				goerr.V("thread_ts", msgEv.ThreadTimeStamp),
				goerr.V("message_ts", msgEv.TimeStamp),
				goerr.V("user_id", msgEv.User),
			), "failed to handle thread reply resume")
		}
	}

	return nil
}

// shouldResumeOnReply applies the F1-F8 filter chain. Returns true when the
// caller must invoke HandleThreadReply.
func (uc *SlackUseCases) shouldResumeOnReply(ctx context.Context, ev *slackevents.MessageEvent) bool {
	logger := logging.From(ctx)

	// F1: SubType set — bot_message / message_changed / channel_join / etc.
	if ev.SubType != "" {
		return false
	}
	// F3: BotID set — defensive against bot posts that don't set SubType.
	if ev.BotID != "" {
		return false
	}
	// F4: top-level post or thread-parent post.
	if ev.ThreadTimeStamp == "" || ev.ThreadTimeStamp == ev.TimeStamp {
		return false
	}
	// F2 / F5: need bot user id.
	botUserID, err := uc.slackService.GetBotUserID(ctx)
	if err != nil {
		errutil.Handle(ctx, err, "thread-reply filter: get bot user id failed")
		return false
	}
	if ev.User == botUserID {
		return false
	}
	if strings.Contains(ev.Text, "<@"+botUserID+">") {
		return false
	}
	// F6: Session must exist for this thread.
	session, err := uc.repo.Session().GetByThread(ctx, ev.Channel, ev.ThreadTimeStamp)
	if err != nil {
		errutil.Handle(ctx, err, "thread-reply filter: session lookup failed")
		return false
	}
	if session == nil {
		return false
	}
	// F7: case-bound sessions only resume on @mention.
	if session.IsCaseBound() {
		return false
	}
	// F8: open-mode session must have ended on post_question.
	if !session.ResumeOnReply() {
		return false
	}
	logger.Debug("thread reply will resume open-mode draft turn",
		"channel_id", ev.Channel,
		"thread_ts", ev.ThreadTimeStamp,
		"session_id", session.ID,
	)
	return true
}

// caseBoundWorkspace reports whether the given channel ID is associated with a
// Case in any registered workspace, returning that workspace's ID.
func (uc *SlackUseCases) caseBoundWorkspace(ctx context.Context, channelID string) (string, bool) {
	if channelID == "" || uc.registry == nil {
		return "", false
	}
	for _, entry := range uc.registry.List() {
		c, err := uc.repo.Case().GetBySlackChannelID(ctx, entry.Workspace.ID, channelID)
		if err != nil {
			errutil.Handle(ctx, err, "failed to look up case-bound channel during mention dispatch")
			continue
		}
		if c != nil {
			return entry.Workspace.ID, true
		}
	}
	return "", false
}

// threadModeEntry reports whether channelID is the monitored channel of a
// thread-mode workspace, returning that workspace entry.
func (uc *SlackUseCases) threadModeEntry(channelID string) (*model.WorkspaceEntry, bool) {
	if uc.registry == nil {
		return nil, false
	}
	return uc.registry.FindByMonitorChannel(channelID)
}

// handleThreadModeEvent dispatches a Slack event that landed in a thread-mode
// monitored channel. Two things vary by the workspace's case trigger
// ([slack] trigger):
//
//	instant (default):
//	  - channel-root message (human, or a bot when accept_bot) → case creation.
//	  - top-level mention → ignored (the message event drives creation).
//	  - mention in a case-less thread → case creation (recovery path: a thread
//	    whose root never became a case — a subtype/bot root that instant creation
//	    skipped, or a thread predating the bot — is turned into one, seeded by the
//	    whole thread). A bot-authored mention triggers only when accept_bot is set.
//
//	mention:
//	  - channel-root mention → the workspace agent (NOT case creation). The reply
//	    lands in that mention's thread, and every follow-up mention inside it
//	    continues the same conversation instead of starting a Case.
//	  - mention in a case-less thread → case creation (thread context seeds it).
//	  - a plain post (no mention) → ignored.
//	  A bot-authored mention triggers only when accept_bot is set.
//
// In BOTH modes, a mention inside an existing case thread runs the thread-mode
// investigation agent.
func (uc *SlackUseCases) handleThreadModeEvent(ctx context.Context, event *slackevents.EventsAPIEvent, msg *slack.Message, entry *model.WorkspaceEntry) {
	if uc.agent == nil {
		return
	}
	wsID := entry.Workspace.ID
	mentionTrigger := entry.CaseTrigger.IsMention()
	ctx = i18n.ContextWithWorkspaceLang(ctx, entry.Language)

	if appMention, ok := event.InnerEvent.Data.(*slackevents.AppMentionEvent); ok {
		threadTS := appMention.ThreadTimeStamp
		isRoot := threadTS == "" || threadTS == appMention.TimeStamp

		if !isRoot {
			c, err := uc.repo.Case().GetBySlackThread(ctx, wsID, appMention.Channel, threadTS)
			if err != nil {
				errutil.Handle(ctx, err, "thread mode: look up case for mention")
				return
			}
			if c != nil {
				// Mention inside an existing case thread → investigation agent
				// (both modes).
				if !uc.eventActorAllowed(ctx, wsID, appMention.User, appMention.BotID, appMention.Channel) {
					return
				}
				ctx = uc.contextWithUserLang(ctx, appMention.User)
				if err := uc.agent.HandleThreadCaseMention(ctx, msg, entry, c); err != nil {
					errutil.Handle(ctx, goerr.Wrap(err, "failed to handle thread case mention",
						goerr.V("channel_id", appMention.Channel),
						goerr.V("thread_ts", threadTS),
					), "failed to handle thread case mention")
				}
				return
			}

			// A case-less thread opened by a channel-root mention belongs to the
			// workspace agent, not to case creation. The Session's Kind is the only
			// durable marker that distinguishes it from a thread whose Case is still
			// being formed (that one also carries a CaseID == 0 Session), so it has
			// to be read here before falling through to the creation path.
			ssn, err := uc.repo.Session().GetByThread(ctx, appMention.Channel, threadTS)
			if err != nil {
				// Without the Session we cannot tell the two apart. Stop rather than
				// guess: creating a stray Case in a workspace-agent thread is worse
				// than not answering this mention.
				errutil.Handle(ctx, goerr.Wrap(err, "thread mode: look up session for mention",
					goerr.V("channel_id", appMention.Channel),
					goerr.V("thread_ts", threadTS),
				), "thread mode: look up session for mention")
				return
			}
			if ssn != nil && ssn.Kind == model.SessionKindWorkspaceAgent {
				// A bot-authored mention is dropped here rather than falling
				// through: this thread is the agent's, so turning it into a Case
				// would contradict the routing the Session records.
				if isHumanMention(appMention) && uc.isAllowedMentionActor(ctx, appMention, entry) &&
					uc.eventActorAllowed(ctx, wsID, appMention.User, appMention.BotID, appMention.Channel) {
					uc.startWorkspaceAgentMention(ctx, appMention, msg, entry)
				}
				return
			}

			// Mention in a case-less thread is a creation trigger in BOTH modes.
			// In mention mode it is the primary trigger; in instant mode it is a
			// recovery path for a thread whose root never became a case (a
			// subtype/bot root that instant creation skipped, or a thread that
			// predates the bot). The whole thread seeds the create agent. The
			// bot-authored / accept_bot and self-mention gate still applies via
			// isAllowedMentionActor.
			if uc.isAllowedMentionActor(ctx, appMention, entry) &&
				uc.eventActorAllowed(ctx, wsID, appMention.User, appMention.BotID, appMention.Channel) {
				uc.startThreadCaseMentionCreation(ctx, appMention, msg, entry)
			}
			return
		}

		// Channel-root mention. In instant mode the accompanying message event
		// drives case creation, so acting here too would double-handle it; ignore.
		if !mentionTrigger || !uc.isAllowedMentionActor(ctx, appMention, entry) {
			return
		}
		if !uc.eventActorAllowed(ctx, wsID, appMention.User, appMention.BotID, appMention.Channel) {
			return
		}
		// In mention mode a root mention used to start a case — a human one now
		// opens a workspace-agent conversation in the mention's thread instead.
		// Cases in mention mode are started by an in-thread mention (the branch
		// above).
		if isHumanMention(appMention) {
			uc.startWorkspaceAgentMention(ctx, appMention, msg, entry)
			return
		}
		// A bot-authored root mention (an intake app filing a request, allowed
		// only under accept_bot) keeps its documented behaviour of starting a
		// Case. It cannot run the workspace agent: that agent acts with the
		// mentioning user's permissions, and an app has no Slack user identity to
		// scope private-case access to — running it unattributed would hand out
		// full cross-workspace access.
		uc.startThreadCaseMentionCreation(ctx, appMention, msg, entry)
		return
	}

	if msgEv, ok := event.InnerEvent.Data.(*slackevents.MessageEvent); ok {
		// In mention mode a plain post is never a creation trigger; the
		// accompanying app_mention (if any) drives creation instead.
		if mentionTrigger {
			return
		}
		// Instant mode: only a channel-root post starts a case. Replies inside a
		// thread (case thread or not) carry no creation semantics and are ignored.
		if uc.isThreadCaseCreationTrigger(ctx, msgEv, entry) &&
			uc.eventActorAllowed(ctx, wsID, msgEv.User, msgEv.BotID, msgEv.Channel) {
			ctx = uc.contextWithUserLang(ctx, msgEv.User)
			if err := uc.agent.HandleThreadCaseCreation(ctx, msg, entry); err != nil {
				errutil.Handle(ctx, goerr.Wrap(err, "failed to handle thread case creation",
					goerr.V("channel_id", msgEv.Channel),
					goerr.V("message_ts", msgEv.TimeStamp),
				), "failed to handle thread case creation")
			}
		}
	}
}

// startThreadCaseMentionCreation runs the mention-triggered case creation with
// the mentioner's language context, funnelling errors through errutil.
func (uc *SlackUseCases) startThreadCaseMentionCreation(ctx context.Context, appMention *slackevents.AppMentionEvent, msg *slack.Message, entry *model.WorkspaceEntry) {
	ctx = uc.contextWithUserLang(ctx, appMention.User)
	if err := uc.agent.HandleThreadCaseMentionCreation(ctx, msg, entry); err != nil {
		errutil.Handle(ctx, goerr.Wrap(err, "failed to handle thread case mention creation",
			goerr.V("channel_id", appMention.Channel),
			goerr.V("thread_ts", appMention.ThreadTimeStamp),
			goerr.V("message_ts", appMention.TimeStamp),
		), "failed to handle thread case mention creation")
	}
}

// isHumanMention reports whether an app_mention was authored by a Slack user
// rather than an app. Only a human mention may run the workspace agent: that
// agent establishes the mentioning user as the access actor for the whole turn
// (auth.ContextWithToken in wsagent.RunTurn), and an app has no user identity
// to scope private-case access to. accept_bot deliberately does not extend
// here — it opts an integration into filing Cases, not into reading and writing
// across the workspace as an unattributable actor.
func isHumanMention(ev *slackevents.AppMentionEvent) bool {
	return ev.User != "" && ev.BotID == ""
}

// startWorkspaceAgentMention runs the workspace agent for a monitored-channel
// mention with the mentioner's language context, funnelling errors through
// errutil. The thread it replies in never becomes a Case: the Session created
// by HandleWorkspaceAgentMention carries SessionKindWorkspaceAgent, which the
// in-thread branch above reads to keep follow-up mentions on this path.
func (uc *SlackUseCases) startWorkspaceAgentMention(ctx context.Context, appMention *slackevents.AppMentionEvent, msg *slack.Message, entry *model.WorkspaceEntry) {
	ctx = uc.contextWithUserLang(ctx, appMention.User)
	if err := uc.agent.HandleWorkspaceAgentMention(ctx, msg, entry); err != nil {
		errutil.Handle(ctx, goerr.Wrap(err, "failed to handle thread-mode workspace agent mention",
			goerr.V("channel_id", appMention.Channel),
			goerr.V("thread_ts", appMention.ThreadTimeStamp),
			goerr.V("message_ts", appMention.TimeStamp),
		), "failed to handle thread-mode workspace agent mention")
	}
}

// isAllowedMentionActor reports whether an app_mention in a thread-mode
// monitored channel comes from an actor this workspace acts on at all. It gates
// both of the thread-mode mention destinations — case creation and the
// workspace agent. A human mention always qualifies. A bot-authored mention (an
// integration app @-mentioning the bot) qualifies ONLY when the workspace opts
// in via [slack] accept_bot — mirroring the instant-mode bot-post gate. The bot
// never triggers on its own mention.
func (uc *SlackUseCases) isAllowedMentionActor(ctx context.Context, ev *slackevents.AppMentionEvent, entry *model.WorkspaceEntry) bool {
	// Never react to our own bot's mention — that would be a self-trigger loop.
	if uc.slackService != nil {
		if botUserID, err := uc.slackService.GetBotUserID(ctx); err == nil && botUserID != "" && ev.User == botUserID {
			return false
		}
	}
	// Bot-authored mention: a trigger only when the workspace opted in.
	if ev.BotID != "" {
		return entry != nil && entry.AcceptBot
	}
	// Human mention.
	return ev.User != ""
}

// isThreadCaseCreationTrigger reports whether a message event in a monitored
// channel should create a new thread-mode case. A human channel-root post
// always qualifies. A bot-authored channel-root post (an intake-form app that
// relays a request) qualifies ONLY when the workspace opts in via
// [slack] accept_bot — default off, so a channel is not flooded
// with a case per bot notification. The requester named in the body becomes the
// case reporter (see HandleThreadCaseCreation).
func (uc *SlackUseCases) isThreadCaseCreationTrigger(ctx context.Context, ev *slackevents.MessageEvent, entry *model.WorkspaceEntry) bool {
	// Only top-level posts start a case; replies belong to an existing thread.
	if ev.ThreadTimeStamp != "" && ev.ThreadTimeStamp != ev.TimeStamp {
		return false
	}
	// Accept only substantive new posts. A fresh human post carries an empty
	// subtype; app posts carry "bot_message"; a post that attaches a screenshot
	// or document carries "file_share" (a common way to file an intake request).
	// Every other subtype (message_changed / message_deleted / channel_join /
	// topic changes / …) is an edit or a system event, not a new request.
	switch ev.SubType {
	case "", "bot_message", "file_share":
	default:
		return false
	}
	// Never react to our own posts — that would be a self-trigger loop. (Our
	// posts to a monitored channel are thread replies, already excluded above,
	// but guard the bot user id too in case that ever changes.)
	if uc.slackService != nil {
		if botUserID, err := uc.slackService.GetBotUserID(ctx); err == nil && botUserID != "" && ev.User == botUserID {
			return false
		}
	}
	// Bot-authored root post (an integration intake form): a trigger only when
	// the workspace opted in. Default off keeps unrelated bot notifications from
	// each spawning a case.
	if ev.BotID != "" || ev.SubType == "bot_message" {
		return entry != nil && entry.AcceptBot
	}
	// Human channel-root post.
	return ev.User != ""
}

// handleMembershipEvent processes member_joined_channel / member_left_channel events.
// It syncs the full channel member list from Slack API for the affected case (if any).
// When no case has the channel and the joining member is the bot itself, it
// may create one instead (createCaseOnInvite).
func (uc *SlackUseCases) handleMembershipEvent(ctx context.Context, event *slackevents.EventsAPIEvent) error {
	logger := logging.From(ctx)

	// Extract channel ID from the event data
	var channelID string
	var joined *slackevents.MemberJoinedChannelEvent
	switch data := event.InnerEvent.Data.(type) {
	case *slackevents.MemberJoinedChannelEvent:
		channelID = data.Channel
		joined = data
	case *slackevents.MemberLeftChannelEvent:
		channelID = data.Channel
	default:
		return nil
	}

	if channelID == "" || uc.registry == nil || uc.slackService == nil {
		return nil
	}

	// Search all workspaces for a case with this channel
	for _, entry := range uc.registry.List() {
		c, err := uc.repo.Case().GetBySlackChannelID(ctx, entry.Workspace.ID, channelID)
		if err != nil {
			errutil.Handle(ctx, err, "failed to look up case by slack channel ID for membership sync")
			continue
		}
		if c == nil {
			continue
		}

		// Found the case; sync members from Slack API
		members, err := uc.slackService.GetConversationMembers(ctx, channelID)
		if err != nil {
			errutil.Handle(ctx, err, "failed to get channel members for membership sync")
			return nil // Don't propagate error; next event or manual sync will fix it
		}

		c.ChannelUserIDs = filterHumanUsers(ctx, uc.repo, members)
		c.UpdatedAt = time.Now().UTC()
		if _, err := uc.repo.Case().Update(ctx, entry.Workspace.ID, c); err != nil {
			errutil.Handle(ctx, err, "failed to update case channel user IDs")
			return nil
		}

		logger.Info("synced channel members for case",
			"channel_id", channelID,
			"case_id", c.ID,
			"workspace_id", entry.Workspace.ID,
			"member_count", len(members),
		)
		return nil
	}

	if joined != nil {
		teamID := event.TeamID
		if teamID == "" {
			teamID = joined.Team
		}
		return uc.createCaseOnInvite(ctx, joined, teamID)
	}
	return nil
}

// HandleSlackMessage saves a Slack message
func (uc *SlackUseCases) HandleSlackMessage(ctx context.Context, msg *slack.Message) error {
	if msg == nil {
		return goerr.New("message is nil")
	}

	// Drop our own bot's posts. These are the action change-notification
	// context blocks we emit ourselves; the ActionEvent feed already
	// records the same change, so re-ingesting them would double-count.
	// Other bots (e.g., CI integrations) still pass through.
	if uc.slackService != nil {
		if botUserID, err := uc.slackService.GetBotUserID(ctx); err == nil && botUserID != "" && msg.UserID() == botUserID {
			logging.From(ctx).Debug("skipping bot's own message", "user_id", msg.UserID())
			return nil
		}
	}

	// Save to channel-level collection (backward compatible)
	if err := uc.repo.Slack().PutMessage(ctx, msg); err != nil {
		return goerr.Wrap(err, "failed to save slack message", goerr.V("messageID", msg.ID()), goerr.V("channelID", msg.ChannelID()))
	}

	// Also save to case sub-collection if channel belongs to a case
	if uc.registry == nil {
		return nil
	}

	// Thread-mode monitored channels host many cases (one per thread), so the
	// channel-based lookup below would mis-attribute. Route by thread instead:
	// resolve the case bound to this message's thread and save under it.
	if entry, ok := uc.registry.FindByMonitorChannel(msg.ChannelID()); ok {
		threadTS := msg.ThreadTS()
		if threadTS == "" {
			threadTS = msg.ID()
		}
		c, err := uc.repo.Case().GetBySlackThread(ctx, entry.Workspace.ID, msg.ChannelID(), threadTS)
		if err != nil {
			return goerr.Wrap(err, "failed to look up thread case for message",
				goerr.V("channelID", msg.ChannelID()),
				goerr.V("threadTS", threadTS),
				goerr.V("workspaceID", entry.Workspace.ID),
			)
		}
		if c != nil {
			if err := uc.repo.CaseMessage().Put(ctx, entry.Workspace.ID, c.ID, msg); err != nil {
				return goerr.Wrap(err, "failed to save message to thread case sub-collection",
					goerr.V("channelID", msg.ChannelID()),
					goerr.V("threadTS", threadTS),
					goerr.V("caseID", c.ID),
				)
			}
		}
		logging.From(ctx).Info("slack message saved (thread mode)",
			"messageID", msg.ID(), "channelID", msg.ChannelID())
		return nil
	}

	for _, entry := range uc.registry.List() {
		c, err := uc.repo.Case().GetBySlackChannelID(ctx, entry.Workspace.ID, msg.ChannelID())
		if err != nil {
			return goerr.Wrap(err, "failed to look up case by slack channel ID",
				goerr.V("channelID", msg.ChannelID()),
				goerr.V("workspaceID", entry.Workspace.ID),
			)
		}
		if c != nil {
			if err := uc.repo.CaseMessage().Put(ctx, entry.Workspace.ID, c.ID, msg); err != nil {
				return goerr.Wrap(err, "failed to save message to case sub-collection",
					goerr.V("channelID", msg.ChannelID()),
					goerr.V("workspaceID", entry.Workspace.ID),
					goerr.V("caseID", c.ID),
				)
			}

			// If this message is a reply in an action's thread, also persist
			// it under the action's slack_messages sub-collection so the WebUI
			// can display the conversation.
			if msg.ThreadTS() != "" && msg.ThreadTS() != msg.ID() {
				action, actionErr := uc.repo.Action().GetBySlackMessageTS(ctx, entry.Workspace.ID, msg.ThreadTS())
				if actionErr == nil && action != nil && action.CaseID == c.ID {
					if err := uc.repo.ActionMessage().Put(ctx, entry.Workspace.ID, action.ID, msg); err != nil {
						return goerr.Wrap(err, "failed to save message to action sub-collection",
							goerr.V("channelID", msg.ChannelID()),
							goerr.V("workspaceID", entry.Workspace.ID),
							goerr.V("actionID", action.ID),
						)
					}
				}
			}
			break
		}
	}

	logging.From(ctx).Info("slack message saved",
		"messageID", msg.ID(),
		"channelID", msg.ChannelID(),
		"userID", msg.UserID(),
	)

	return nil
}

// CleanupOldMessages deletes messages older than the specified time
func (uc *SlackUseCases) CleanupOldMessages(ctx context.Context, before time.Time) error {
	logger := logging.From(ctx)

	deleted, err := uc.repo.Slack().PruneMessages(ctx, "", before)
	if err != nil {
		return goerr.Wrap(err, "failed to cleanup old messages", goerr.V("before", before))
	}

	logger.Info("old slack messages deleted", "count", deleted, "before", before)

	return nil
}
