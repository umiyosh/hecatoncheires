// Package slackpost exposes the writer-side Slack tools available to
// event-driven Agent Jobs: the poster and the case canvas writer. Both are
// hard-pinned to the Case's bound Slack channel; the LLM cannot pick an
// arbitrary channel ID. They are the only writer-side Slack surface a Job has
// access to.
package slackpost

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/gollem-dev/gollem"
	"github.com/m-mizutani/goerr/v2"
	slackgo "github.com/slack-go/slack"

	"github.com/m-mizutani/hecatoncheires/pkg/agent/slackfmt"
	"github.com/m-mizutani/hecatoncheires/pkg/agent/tool"
)

// Poster is the narrow surface of slack.Service the slackpost tool depends
// on. Defined here so the package does not import the full service layer
// and we can mock it cleanly in tests.
type Poster interface {
	PostMessage(ctx context.Context, channelID string, blocks []slackgo.Block, text string) (string, error)
	PostThreadMessage(ctx context.Context, channelID string, threadTS string, blocks []slackgo.Block, text string) (string, error)
}

// Deps groups the dependencies the slackpost tool needs.
type Deps struct {
	Poster Poster
	// ChannelID is the Slack channel ID bound to the current Case. The
	// tool always posts to this channel — the agent cannot select another.
	// Empty ChannelID makes the tool fail loudly at invocation time
	// (typically a draft-mode Case that never got a channel).
	ChannelID string
	// DefaultThreadTS is the thread the message defaults into when the agent
	// does not pass an explicit thread_ts. For thread-mode cases this is the
	// case's SlackThreadTS so Job output lands in the case thread rather than
	// at the monitored channel's root. Empty for channel-mode cases (posts go
	// to the channel root by default).
	DefaultThreadTS string

	// Canvas backs slack__update_case_canvas, which rewrites the bot's section
	// of the case channel's canvas. WorkspaceID and CaseID identify the case.
	// The tool is built only for a channel-mode case (no DefaultThreadTS): a
	// thread-mode case's channel is the monitored channel every case shares,
	// so its canvas belongs to no single case.
	Canvas      CaseCanvas
	WorkspaceID string
	CaseID      int64
}

// New builds the writer-side Slack tools available to Jobs.
func New(deps Deps) []gollem.Tool {
	tools := []gollem.Tool{
		&postToCaseChannelTool{deps: deps},
	}
	if deps.Canvas != nil && deps.ChannelID != "" && deps.DefaultThreadTS == "" &&
		deps.WorkspaceID != "" && deps.CaseID != 0 {
		tools = append(tools, &updateCaseCanvasTool{deps: deps})
	}
	return tools
}

// Values of the tool's "style" argument.
const (
	// styleNormal posts the text as a plain message (the default).
	styleNormal = "normal"
	// styleContext posts the text inside a single context block, which Slack
	// renders as small grey text. Meant for routine notices.
	styleContext = "context"
)

// contextTextMaxChars is Slack's limit on the text of one context block
// element. A longer text is rejected by Slack, so the tool rejects it first
// with an error the model can act on.
const contextTextMaxChars = 3000

// contextBlockID is the block_id of the context block the tool posts.
const contextBlockID = "case_channel_post_context"

type postToCaseChannelTool struct {
	deps Deps
}

func (t *postToCaseChannelTool) Spec() gollem.ToolSpec {
	return gollem.ToolSpec{
		Name: "slack__post_to_case_channel",
		Description: "Post a message to the Slack channel bound to the current case. " +
			"The channel ID is fixed by the runtime and cannot be changed by the agent. " +
			"To reply in an existing thread, pass thread_ts; omit it to post a top-level message. " +
			"Pass style \"context\" to post a routine notice (a reminder, a nudge) as small grey text.",
		Parameters: map[string]*gollem.Parameter{
			"text": {
				Type:        gollem.TypeString,
				Description: "Message text. " + slackfmt.ToolHint(),
				Required:    true,
			},
			"thread_ts": {
				Type: gollem.TypeString,
				Description: "Optional Slack thread parent timestamp. When set, the message is " +
					"posted as a thread reply. When omitted, the message is posted at the " +
					"channel root.",
			},
			"style": {
				Type: gollem.TypeString,
				Description: "Optional display style. \"normal\" (the default) posts a regular " +
					"message. \"context\" posts the text as a context block, which Slack shows as " +
					"small grey text; use it for routine notices such as reminders and nudges so " +
					"readers can tell them apart from substantive messages. Mentions in the text " +
					"still notify. With \"context\" the text must be at most 3000 characters.",
				Enum: []string{styleNormal, styleContext},
			},
		},
	}
}

func (t *postToCaseChannelTool) Run(ctx context.Context, args map[string]any) (map[string]any, error) {
	if t.deps.Poster == nil {
		return nil, goerr.New("slack poster is not configured")
	}
	if t.deps.ChannelID == "" {
		return nil, goerr.New("case has no Slack channel; cannot post")
	}

	text, _ := args["text"].(string)
	if text == "" {
		return nil, goerr.New("text is required")
	}

	blocks, err := blocksForStyle(args, text)
	if err != nil {
		return nil, err
	}

	threadTS := t.deps.DefaultThreadTS
	if v, ok := args["thread_ts"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, goerr.New("thread_ts must be a string", goerr.V("type", fmt.Sprintf("%T", v)))
		}
		// Treat an empty string as "not provided": keep the default thread (the
		// case's thread) instead of overriding it to "" and posting at the
		// channel root. The schema already says omitting thread_ts posts at the
		// root, so a model that emits "" to mean "omitted" must not silently push
		// the reply out of the case thread.
		if s != "" {
			threadTS = s
		}
	}

	tool.Update(ctx, fmt.Sprintf("Posting to Slack channel %s...", t.deps.ChannelID))

	var ts string
	if threadTS != "" {
		ts, err = t.deps.Poster.PostThreadMessage(ctx, t.deps.ChannelID, threadTS, blocks, text)
	} else {
		ts, err = t.deps.Poster.PostMessage(ctx, t.deps.ChannelID, blocks, text)
	}
	if err != nil {
		return nil, goerr.Wrap(err, "failed to post to Slack",
			goerr.V("channel_id", t.deps.ChannelID),
			goerr.V("thread_ts", threadTS))
	}

	return map[string]any{
		"channel_id": t.deps.ChannelID,
		"thread_ts":  threadTS,
		"message_ts": ts,
	}, nil
}

// blocksForStyle returns the blocks to post for the "style" argument: nil for
// a plain message, or a single context block holding text. The text itself is
// always sent as the message's top-level text too, which is what Slack uses
// for notifications (so mentions still notify) and for clients that cannot
// render blocks.
func blocksForStyle(args map[string]any, text string) ([]slackgo.Block, error) {
	style := styleNormal
	if v, ok := args["style"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, goerr.New("style must be a string", goerr.V("type", fmt.Sprintf("%T", v)))
		}
		// An empty string means "not provided", as with thread_ts.
		if s != "" {
			style = s
		}
	}

	switch style {
	case styleNormal:
		return nil, nil
	case styleContext:
		if n := utf8.RuneCountInString(text); n > contextTextMaxChars {
			return nil, goerr.New(fmt.Sprintf("text is too long for style %q: %d characters, at most %d are allowed; shorten it or use style %q",
				styleContext, n, contextTextMaxChars, styleNormal),
				goerr.V("length", n), goerr.V("max", contextTextMaxChars))
		}
		return []slackgo.Block{
			slackgo.NewContextBlock(contextBlockID,
				slackgo.NewTextBlockObject(slackgo.MarkdownType, text, false, false),
			),
		}, nil
	default:
		return nil, goerr.New(fmt.Sprintf("unknown style %q; use %q or %q", style, styleNormal, styleContext),
			goerr.V("style", style))
	}
}
