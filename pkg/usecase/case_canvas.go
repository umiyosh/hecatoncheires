package usecase

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/i18n"
	"github.com/m-mizutani/hecatoncheires/pkg/service/slack"
)

// ErrCanvasSectionAmbiguous is returned when more than one section of a case
// channel's canvas carries the bot heading. Rewriting either could overwrite
// a section a person wrote, so nothing is written until the copies are gone.
var ErrCanvasSectionAmbiguous = errors.New("the bot heading appears in more than one canvas section")

// canvasHeadingLangs are the languages whose heading identifies the bot's
// section. Every one is searched, so a workspace whose language changes keeps
// rewriting the section it wrote before instead of starting a second one.
var canvasHeadingLangs = []i18n.Lang{i18n.LangEN, i18n.LangJA}

func canvasHeading(lang i18n.Lang) string {
	return i18n.T(i18n.ContextWithWorkspaceLang(context.Background(), lang), i18n.MsgCaseCanvasBotHeading)
}

// UpdateCaseCanvas rewrites the bot's section of the canvas of a channel-mode
// Case's channel with markdown, creating the channel canvas when the channel
// has none. Sections people wrote are never touched.
//
// A canvas section is one block — a paragraph, a heading, one list item — not
// a heading together with what follows it, so the bot's section is written as
// ONE paragraph opening with the bot heading (see renderCanvasSection). That is
// what lets a later call find all of it by the heading text and replace it in
// one edit, leaving nothing of the previous version behind.
func (uc *CaseUseCase) UpdateCaseCanvas(ctx context.Context, workspaceID string, caseID int64, markdown string) error {
	if uc.slackService == nil {
		return goerr.New("slack is not configured")
	}
	c, err := loadCaseForWrite(ctx, uc.repo, workspaceID, caseID)
	if err != nil {
		return err
	}
	// A thread-mode Case's channel is the monitored channel every Case of the
	// workspace shares, so its canvas is not this Case's to write.
	if c.SlackChannelID == "" || c.IsThreadBound() {
		return goerr.Wrap(ErrInvalidArgument, "case has no Slack channel of its own",
			goerr.V(CaseIDKey, caseID))
	}
	entry, err := uc.workspaceRegistry.Get(workspaceID)
	if err != nil {
		return goerr.Wrap(err, "resolve workspace", goerr.V("workspace_id", workspaceID))
	}
	lang := i18n.LangFromContext(i18n.ContextWithWorkspaceLang(ctx, entry.Language))
	section, err := renderCanvasSection(canvasHeading(lang), markdown)
	if err != nil {
		return err
	}

	recorded := c.SlackCanvasID
	canvasID, err := uc.writeCaseCanvas(ctx, c.SlackChannelID, recorded, section)
	if err != nil {
		return err
	}
	if canvasID == recorded {
		return nil
	}
	// Only the canvas id is written. UpdatedAt is left alone on purpose: the
	// id is bookkeeping, and moving UpdatedAt would hide a stalled Case from
	// the dashboard's "no update for N days" check.
	if _, err := uc.repo.Case().Transact(ctx, workspaceID, caseID, func(fc *model.Case) error {
		fc.SlackCanvasID = canvasID
		return nil
	}); err != nil {
		return goerr.Wrap(err, "record the case canvas",
			goerr.V(CaseIDKey, caseID), goerr.V("canvas_id", canvasID))
	}
	return nil
}

// writeCaseCanvas writes section into the canvas of channelID and returns the
// id of the canvas it wrote. It tries, in order, the canvas recorded on the
// Case, the canvas conversations.info names for the channel, and a new channel
// canvas with section as its content.
//
// A canvas that no longer exists (someone deleted it) is passed over for the
// next candidate. That covers the canvas conversations.info names too: Slack
// can go on naming a channel canvas after it was deleted, and stopping there
// would leave the Case with nothing to write to until someone creates a
// canvas by hand.
func (uc *CaseUseCase) writeCaseCanvas(ctx context.Context, channelID, recorded, section string) (string, error) {
	if recorded != "" {
		err := uc.writeBotCanvasSection(ctx, recorded, section)
		if err == nil {
			return recorded, nil
		}
		if !errors.Is(err, slack.ErrCanvasNotFound) {
			return "", err
		}
	}

	info, err := uc.slackService.GetChannelInfo(ctx, channelID)
	if err != nil {
		return "", goerr.Wrap(err, "read the channel canvas", goerr.V("channel_id", channelID))
	}
	// The recorded canvas was just found gone; asking for it again by the
	// channel's name for it would only repeat the answer.
	if named := info.CanvasID; named != "" && named != recorded {
		err := uc.writeBotCanvasSection(ctx, named, section)
		if err == nil {
			return named, nil
		}
		if !errors.Is(err, slack.ErrCanvasNotFound) {
			return "", err
		}
	}

	created, err := uc.slackService.CreateChannelCanvas(ctx, channelID, section)
	if err == nil {
		return created, nil
	}
	if !errors.Is(err, slack.ErrChannelCanvasExists) {
		return "", goerr.Wrap(err, "create the channel canvas", goerr.V("channel_id", channelID))
	}
	// Someone created the canvas between the lookup and the create. This is
	// the last attempt: whatever it answers is returned, so a channel whose
	// canvas Slack both reports and cannot find ends in an error, not a loop.
	info, err = uc.slackService.GetChannelInfo(ctx, channelID)
	if err != nil {
		return "", goerr.Wrap(err, "read the channel canvas", goerr.V("channel_id", channelID))
	}
	if info.CanvasID == "" {
		return "", goerr.New("slack reported a channel canvas that conversations.info does not name",
			goerr.V("channel_id", channelID))
	}
	if err := uc.writeBotCanvasSection(ctx, info.CanvasID, section); err != nil {
		return "", err
	}
	return info.CanvasID, nil
}

// writeBotCanvasSection writes section into canvasID: over the bot's section
// when the canvas has one, at the end otherwise. A canvas that no longer
// exists answers slack.ErrCanvasNotFound, from the lookup or from the edit.
func (uc *CaseUseCase) writeBotCanvasSection(ctx context.Context, canvasID, section string) error {
	sectionID, err := uc.findBotCanvasSection(ctx, canvasID)
	if err != nil {
		return err
	}
	change := slack.CanvasChange{Operation: slack.CanvasOpInsertAtEnd, Markdown: section}
	if sectionID != "" {
		change = slack.CanvasChange{Operation: slack.CanvasOpReplace, SectionID: sectionID, Markdown: section}
	}
	if err := uc.slackService.EditCanvas(ctx, canvasID, change); err != nil {
		return goerr.Wrap(err, "write the bot section", goerr.V("canvas_id", canvasID))
	}
	return nil
}

// findBotCanvasSection returns the id of the section carrying the bot heading
// in any language, or "" when the canvas has none yet.
func (uc *CaseUseCase) findBotCanvasSection(ctx context.Context, canvasID string) (string, error) {
	var found []string
	for _, lang := range canvasHeadingLangs {
		ids, err := uc.slackService.LookupCanvasSections(ctx, canvasID, canvasHeading(lang))
		if err != nil {
			return "", goerr.Wrap(err, "find the bot section", goerr.V("canvas_id", canvasID))
		}
		for _, id := range ids {
			if !slices.Contains(found, id) {
				found = append(found, id)
			}
		}
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return found[0], nil
	}
	return "", goerr.Wrap(ErrCanvasSectionAmbiguous, "find the bot section",
		goerr.V("canvas_id", canvasID), goerr.V("sections", len(found)))
}

var (
	// slackMentionPattern matches Slack's mention tokens: <@U…>, <@U…|name>,
	// <!here>, <!channel>, <!subteam^S…|@team>. Group 1 is the label.
	slackMentionPattern = regexp.MustCompile(`<[@!][^>|]*(?:\|([^>]*))?>`)
	// canvasMentionPattern matches a canvas mention: ![](@U…) for a person,
	// ![](!here) style for a broadcast.
	canvasMentionPattern = regexp.MustCompile(`!\[[^\]]*\]\([@!][^)]*\)`)

	headingLinePattern     = regexp.MustCompile(`^#{1,6}\s+(.*)$`)
	bulletLinePattern      = regexp.MustCompile(`^[-*+]\s+(.*)$`)
	orderedLinePattern     = regexp.MustCompile(`^(\d{1,9})[.)]\s+(.*)$`)
	quotePrefixPattern     = regexp.MustCompile(`^(>\s*)+`)
	fenceLinePattern       = regexp.MustCompile("^(```|~~~)")
	ruleLinePattern        = regexp.MustCompile(`^([-*_=])(\s*([-*_=]))*\s*$`)
	tableDelimiterPattern  = regexp.MustCompile(`^\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?$`)
	canvasSectionLineBreak = "  \n"
)

// stripMentions removes every mention from markdown so a rewrite every few
// minutes does not notify the people and groups it names. A labelled mention
// keeps its label as plain text.
//
// Removing a mention joins the text around it, which can spell another one
// ("<@U1|<@U2>>" leaves "<@U2>"), so the removal repeats until nothing
// matches. Every pass that changes the text shortens it, so the loop ends.
func stripMentions(markdown string) string {
	for {
		out := slackMentionPattern.ReplaceAllStringFunc(markdown, func(m string) string {
			label := slackMentionPattern.FindStringSubmatch(m)[1]
			return strings.TrimPrefix(label, "@")
		})
		out = canvasMentionPattern.ReplaceAllString(out, "")
		if out == markdown {
			return out
		}
		markdown = out
	}
}

// renderCanvasSection turns markdown into the bot's section: one paragraph
// whose first line is the bold heading, with a hard line break after every
// line.
//
// Anything that would start a block of its own — a blank line, a heading, a
// list item, a quote, a code fence, a rule, a table delimiter — would make
// Slack store it as a separate section that a later rewrite cannot find, so
// each is turned into inline text (or dropped, for pure markup) instead.
func renderCanvasSection(heading, markdown string) (string, error) {
	lines := []string{"**" + heading + "**"}
	for _, raw := range strings.Split(stripMentions(markdown), "\n") {
		// A quote may hold any other block, so its markers go first.
		line := strings.TrimSpace(quotePrefixPattern.ReplaceAllString(strings.TrimSpace(raw), ""))
		switch {
		case line == "", fenceLinePattern.MatchString(line),
			ruleLinePattern.MatchString(line), tableDelimiterPattern.MatchString(line):
			continue
		}
		if m := headingLinePattern.FindStringSubmatch(line); m != nil {
			line = "**" + m[1] + "**"
		} else if m := bulletLinePattern.FindStringSubmatch(line); m != nil {
			line = "• " + m[1]
		} else if m := orderedLinePattern.FindStringSubmatch(line); m != nil {
			line = "(" + m[1] + ") " + m[2]
		}
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 1 {
		return "", goerr.Wrap(ErrInvalidArgument, "markdown has nothing to write")
	}
	return strings.Join(lines, canvasSectionLineBreak), nil
}
