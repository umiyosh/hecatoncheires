package slackpost

import (
	"context"
	"fmt"

	"github.com/gollem-dev/gollem"
	"github.com/m-mizutani/goerr/v2"

	"github.com/m-mizutani/hecatoncheires/pkg/agent/tool"
)

// CaseCanvas rewrites the bot's section of the canvas of a case's channel.
// Defined here, like Poster, so the tool does not reach the wider usecase.
type CaseCanvas interface {
	UpdateCaseCanvas(ctx context.Context, workspaceID string, caseID int64, markdown string) error
}

// updateCaseCanvasTool is slack__update_case_canvas. Like the poster it is
// pinned to the case the run is on; the model supplies only the content.
type updateCaseCanvasTool struct {
	deps Deps
}

func (t *updateCaseCanvasTool) Spec() gollem.ToolSpec {
	return gollem.ToolSpec{
		Name: "slack__update_case_canvas",
		Description: "Rewrite the bot's section of the canvas of the current case's Slack channel, " +
			"e.g. to keep a status summary current. The channel is fixed by the runtime and cannot be " +
			"changed by the agent. The first call creates the section (and the channel canvas, when the " +
			"channel has none); every later call replaces it, so always pass the complete content, not " +
			"a delta. Sections people wrote are never changed. The section is a single paragraph: " +
			"headings, list items and quotes are flattened into lines, and mentions are removed so a " +
			"rewrite notifies nobody.",
		Parameters: map[string]*gollem.Parameter{
			"markdown": {
				Type: gollem.TypeString,
				Description: "The full content of the bot's section, in Markdown. Write one item per " +
					"line; bold, italic, links and inline code are kept.",
				Required: true,
			},
		},
	}
}

func (t *updateCaseCanvasTool) Run(ctx context.Context, args map[string]any) (map[string]any, error) {
	v, ok := args["markdown"]
	if !ok || v == nil {
		return nil, goerr.New("markdown is required")
	}
	markdown, ok := v.(string)
	if !ok {
		return nil, goerr.New("markdown must be a string", goerr.V("type", fmt.Sprintf("%T", v)))
	}
	if markdown == "" {
		return nil, goerr.New("markdown is required")
	}

	tool.Update(ctx, fmt.Sprintf("Updating the canvas of Slack channel %s...", t.deps.ChannelID))
	if err := t.deps.Canvas.UpdateCaseCanvas(ctx, t.deps.WorkspaceID, t.deps.CaseID, markdown); err != nil {
		return nil, goerr.Wrap(err, "failed to update the case canvas",
			goerr.V("channel_id", t.deps.ChannelID))
	}
	return map[string]any{"channel_id": t.deps.ChannelID, "updated": true}, nil
}
