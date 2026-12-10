package slackpost_test

import (
	"context"
	"errors"
	"testing"

	"github.com/m-mizutani/gt"

	"github.com/m-mizutani/hecatoncheires/pkg/agent/tool/slackpost"
)

type canvasCall struct {
	workspaceID string
	caseID      int64
	markdown    string
}

type mockCanvas struct {
	calls []canvasCall
	err   error
}

func (m *mockCanvas) UpdateCaseCanvas(_ context.Context, workspaceID string, caseID int64, markdown string) error {
	m.calls = append(m.calls, canvasCall{workspaceID: workspaceID, caseID: caseID, markdown: markdown})
	return m.err
}

func toolNames(deps slackpost.Deps) []string {
	var names []string
	for _, tl := range slackpost.New(deps) {
		names = append(names, tl.Spec().Name)
	}
	return names
}

func TestUpdateCaseCanvas_IsBuiltOnlyForAChannelModeCase(t *testing.T) {
	full := slackpost.Deps{
		Poster: &mockPoster{}, ChannelID: "C-CASE",
		Canvas: &mockCanvas{}, WorkspaceID: "ws-1", CaseID: 7,
	}
	gt.Value(t, toolNames(full)).Equal([]string{"slack__post_to_case_channel", "slack__update_case_canvas"})

	for name, mutate := range map[string]func(*slackpost.Deps){
		"no canvas writer": func(d *slackpost.Deps) { d.Canvas = nil },
		"thread-mode case": func(d *slackpost.Deps) { d.DefaultThreadTS = "111.222" },
		"no workspace":     func(d *slackpost.Deps) { d.WorkspaceID = "" },
		"no case":          func(d *slackpost.Deps) { d.CaseID = 0 },
		"no channel":       func(d *slackpost.Deps) { d.ChannelID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			d := full
			mutate(&d)
			gt.Value(t, toolNames(d)).Equal([]string{"slack__post_to_case_channel"})
		})
	}

}

func canvasTool(t *testing.T, c *mockCanvas) interface {
	Run(context.Context, map[string]any) (map[string]any, error)
} {
	t.Helper()
	tools := slackpost.New(slackpost.Deps{
		Poster: &mockPoster{}, ChannelID: "C-CASE",
		Canvas: c, WorkspaceID: "ws-1", CaseID: 7,
	})
	gt.Array(t, tools).Length(2).Required()
	return tools[1]
}

func TestUpdateCaseCanvas_Run(t *testing.T) {
	t.Run("passes the run's case and the markdown", func(t *testing.T) {
		c := &mockCanvas{}
		out, err := canvasTool(t, c).Run(context.Background(), map[string]any{"markdown": "Step 2 done."})
		gt.NoError(t, err).Required()
		gt.Value(t, c.calls).Equal([]canvasCall{{workspaceID: "ws-1", caseID: 7, markdown: "Step 2 done."}})
		gt.Value(t, out).Equal(map[string]any{"channel_id": "C-CASE", "updated": true})
	})

	for name, args := range map[string]map[string]any{
		"missing":    {},
		"nil":        {"markdown": nil},
		"empty":      {"markdown": ""},
		"not string": {"markdown": 42},
	} {
		t.Run(name+" markdown is rejected", func(t *testing.T) {
			c := &mockCanvas{}
			_, err := canvasTool(t, c).Run(context.Background(), args)
			gt.Value(t, err).NotNil()
			gt.Array(t, c.calls).Length(0)
		})
	}

	t.Run("a failure keeps its cause", func(t *testing.T) {
		cause := errors.New("canvas failed")
		_, err := canvasTool(t, &mockCanvas{err: cause}).Run(context.Background(), map[string]any{"markdown": "x"})
		gt.Error(t, err).Is(cause)
	})
}
