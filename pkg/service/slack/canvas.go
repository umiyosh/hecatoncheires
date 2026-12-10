package slack

import (
	"context"
	"errors"

	"github.com/m-mizutani/goerr/v2"
	"github.com/slack-go/slack"
)

// Operations accepted by EditCanvas (canvases.edit). Slack applies one change
// per call.
const (
	// CanvasOpReplace replaces the section named by CanvasChange.SectionID.
	CanvasOpReplace = "replace"
	// CanvasOpInsertAtEnd appends the content after the last section.
	CanvasOpInsertAtEnd = "insert_at_end"
)

// CanvasChange is one canvases.edit change. Markdown is the content written;
// SectionID is required by CanvasOpReplace and ignored by CanvasOpInsertAtEnd.
type CanvasChange struct {
	Operation string
	SectionID string
	Markdown  string
}

// ErrCanvasNotFound is returned (wrapped) when Slack answers that a canvas
// does not exist or is no longer visible to the bot, e.g. someone deleted it.
var ErrCanvasNotFound = goerr.New("slack canvas is not found")

// ErrChannelCanvasExists is returned (wrapped) by CreateChannelCanvas when the
// channel already has a canvas; conversations.info names it.
var ErrChannelCanvasExists = goerr.New("slack channel already has a canvas")

// canvasNotFoundErrors are the canvases.* errors that mean the canvas id no
// longer resolves to a canvas the bot can use.
var canvasNotFoundErrors = map[string]bool{
	"canvas_not_found": true,
	"canvas_deleted":   true,
}

func slackErrorCode(err error) string {
	var resp slack.SlackErrorResponse
	if errors.As(err, &resp) {
		return resp.Err
	}
	return ""
}

func markdownContent(markdown string) slack.DocumentContent {
	return slack.DocumentContent{Type: "markdown", Markdown: markdown}
}

// CreateChannelCanvas creates the channel canvas of channelID with markdown as
// its content (conversations.canvases.create, bot scope canvases:write).
func (c *client) CreateChannelCanvas(ctx context.Context, channelID, markdown string) (string, error) {
	id, err := c.api.CreateChannelCanvasContext(ctx, channelID, markdownContent(markdown))
	if err != nil {
		if slackErrorCode(err) == "channel_canvas_already_exists" {
			return "", goerr.Wrap(ErrChannelCanvasExists, "create channel canvas",
				goerr.V("channel_id", channelID))
		}
		return "", goerr.Wrap(err, "create channel canvas", goerr.V("channel_id", channelID))
	}
	return id, nil
}

// LookupCanvasSections returns the ids of the sections of canvasID whose text
// contains containsText, of any section type (canvases.sections.lookup, bot
// scope canvases:read).
func (c *client) LookupCanvasSections(ctx context.Context, canvasID, containsText string) ([]string, error) {
	sections, err := c.api.LookupCanvasSectionsContext(ctx, slack.LookupCanvasSectionsParams{
		CanvasID: canvasID,
		Criteria: slack.LookupCanvasSectionsCriteria{ContainsText: containsText},
	})
	if err != nil {
		if canvasNotFoundErrors[slackErrorCode(err)] {
			return nil, goerr.Wrap(ErrCanvasNotFound, "look up canvas sections",
				goerr.V("canvas_id", canvasID))
		}
		return nil, goerr.Wrap(err, "look up canvas sections", goerr.V("canvas_id", canvasID))
	}
	ids := make([]string, 0, len(sections))
	for _, s := range sections {
		ids = append(ids, s.ID)
	}
	return ids, nil
}

// EditCanvas applies one change to canvasID (canvases.edit, bot scope
// canvases:write).
func (c *client) EditCanvas(ctx context.Context, canvasID string, change CanvasChange) error {
	err := c.api.EditCanvasContext(ctx, slack.EditCanvasParams{
		CanvasID: canvasID,
		Changes: []slack.CanvasChange{{
			Operation:       change.Operation,
			SectionID:       change.SectionID,
			DocumentContent: markdownContent(change.Markdown),
		}},
	})
	if err != nil {
		if canvasNotFoundErrors[slackErrorCode(err)] {
			return goerr.Wrap(ErrCanvasNotFound, "edit canvas", goerr.V("canvas_id", canvasID))
		}
		return goerr.Wrap(err, "edit canvas",
			goerr.V("canvas_id", canvasID), goerr.V("operation", change.Operation))
	}
	return nil
}
