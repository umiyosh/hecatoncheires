package usecase_test

import (
	"context"
	"testing"
	"time"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/gt"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/auth"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/config"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/types"
	"github.com/m-mizutani/hecatoncheires/pkg/i18n"
	"github.com/m-mizutani/hecatoncheires/pkg/repository/memory"
	"github.com/m-mizutani/hecatoncheires/pkg/service/slack"
	"github.com/m-mizutani/hecatoncheires/pkg/usecase"
)

const (
	canvasWS      = "ws-canvas"
	canvasChannel = "C-INC-123"
)

func canvasHeadingFor(lang i18n.Lang) string {
	return i18n.T(i18n.ContextWithWorkspaceLang(context.Background(), lang), i18n.MsgCaseCanvasBotHeading)
}

type canvasEdit struct {
	canvasID string
	change   slack.CanvasChange
}

// canvasFixture is a channel-mode workspace with one Case and a fake Slack
// that records every canvas call. channelCanvas is what conversations.info
// reports; sections maps a heading text to the section ids that contain it.
type canvasFixture struct {
	repo          interfaces.Repository
	uc            *usecase.CaseUseCase
	caseID        int64
	updatedAt     time.Time
	channelCanvas string
	sections      map[string][]string
	created       []string
	createErr     error
	lookups       []string
	edits         []canvasEdit
	// lookupErr answers every lookup on that canvas id.
	lookupErr map[string]error
	// editErr answers every edit of that canvas id.
	editErr map[string]error
	// staleChannelCanvas, when set, is what conversations.info keeps reporting
	// whatever is created: a deleted canvas Slack still names.
	staleChannelCanvas string
	infoCalls          int
}

func newCanvasFixture(t *testing.T, lang i18n.Lang, mutate func(*model.Case)) *canvasFixture {
	t.Helper()
	f := &canvasFixture{
		repo:      memory.New(),
		sections:  map[string][]string{},
		lookupErr: map[string]error{},
		editErr:   map[string]error{},
	}
	registry := registryFor(lang)
	svc := &mockSlackService{
		getChannelInfoFn: func(_ context.Context, channelID string) (*slack.ChannelInfo, error) {
			f.infoCalls++
			if f.staleChannelCanvas != "" {
				return &slack.ChannelInfo{ID: channelID, CanvasID: f.staleChannelCanvas}, nil
			}
			return &slack.ChannelInfo{ID: channelID, CanvasID: f.channelCanvas}, nil
		},
		createChannelCanvasFn: func(_ context.Context, channelID, markdown string) (string, error) {
			f.created = append(f.created, markdown)
			if f.createErr != nil {
				return "", f.createErr
			}
			f.channelCanvas = "F-CREATED"
			return f.channelCanvas, nil
		},
		lookupCanvasSectionsFn: func(_ context.Context, canvasID, containsText string) ([]string, error) {
			f.lookups = append(f.lookups, canvasID+"|"+containsText)
			if err := f.lookupErr[canvasID]; err != nil {
				return nil, err
			}
			return f.sections[containsText], nil
		},
		editCanvasFn: func(_ context.Context, canvasID string, change slack.CanvasChange) error {
			f.edits = append(f.edits, canvasEdit{canvasID: canvasID, change: change})
			return f.editErr[canvasID]
		},
	}
	f.uc = usecase.NewCaseUseCase(f.repo, registry, svc, nil, "")

	f.updatedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	c := &model.Case{
		Title:          "Sample case 1",
		Status:         types.CaseStatusOpen,
		ReporterID:     "U-REPORTER",
		SlackChannelID: canvasChannel,
		CreatedAt:      f.updatedAt,
		UpdatedAt:      f.updatedAt,
	}
	if mutate != nil {
		mutate(c)
	}
	created, err := f.repo.Case().Create(context.Background(), canvasWS, c)
	gt.NoError(t, err).Required()
	f.caseID = created.ID
	return f
}

func (f *canvasFixture) stored(t *testing.T) *model.Case {
	t.Helper()
	c, err := f.repo.Case().Get(context.Background(), canvasWS, f.caseID)
	gt.NoError(t, err).Required()
	return c
}

func TestUpdateCaseCanvas_CreatesTheChannelCanvas(t *testing.T) {
	ctx := context.Background()
	f := newCanvasFixture(t, i18n.LangEN, nil)

	gt.NoError(t, f.uc.UpdateCaseCanvas(ctx, canvasWS, f.caseID, "Step 2 is in progress.\nNext: notify the owners.")).Required()

	heading := canvasHeadingFor(i18n.LangEN)
	gt.Value(t, f.created).Equal([]string{
		"**" + heading + "**  \nStep 2 is in progress.  \nNext: notify the owners.",
	})
	// The canvas was created with the section as its content, so nothing is
	// looked up or edited afterwards.
	gt.Array(t, f.lookups).Length(0)
	gt.Array(t, f.edits).Length(0)

	stored := f.stored(t)
	gt.Value(t, stored.SlackCanvasID).Equal("F-CREATED")
	gt.Bool(t, stored.UpdatedAt.Equal(f.updatedAt)).True()
}

func TestUpdateCaseCanvas_AppendsToAnExistingChannelCanvas(t *testing.T) {
	ctx := context.Background()
	f := newCanvasFixture(t, i18n.LangEN, nil)
	f.channelCanvas = "F-HUMAN"

	gt.NoError(t, f.uc.UpdateCaseCanvas(ctx, canvasWS, f.caseID, "All clear.")).Required()

	gt.Array(t, f.created).Length(0)
	// Every language's heading is searched.
	gt.Value(t, f.lookups).Equal([]string{
		"F-HUMAN|" + canvasHeadingFor(i18n.LangEN),
		"F-HUMAN|" + canvasHeadingFor(i18n.LangJA),
	})
	gt.Value(t, f.edits).Equal([]canvasEdit{{
		canvasID: "F-HUMAN",
		change: slack.CanvasChange{
			Operation: slack.CanvasOpInsertAtEnd,
			Markdown:  "**" + canvasHeadingFor(i18n.LangEN) + "**  \nAll clear.",
		},
	}})
	gt.Value(t, f.stored(t).SlackCanvasID).Equal("F-HUMAN")
}

func TestUpdateCaseCanvas_ReplacesTheBotSection(t *testing.T) {
	ctx := context.Background()
	f := newCanvasFixture(t, i18n.LangJA, func(c *model.Case) { c.SlackCanvasID = "F-RECORDED" })
	// The section was written while the workspace was in English; it is still
	// the one rewritten after the language changed.
	f.sections[canvasHeadingFor(i18n.LangEN)] = []string{"temp:C:7"}

	gt.NoError(t, f.uc.UpdateCaseCanvas(ctx, canvasWS, f.caseID, "Resolved.")).Required()

	// The recorded canvas is used without asking Slack for the channel's.
	gt.Value(t, f.edits).Equal([]canvasEdit{{
		canvasID: "F-RECORDED",
		change: slack.CanvasChange{
			Operation: slack.CanvasOpReplace,
			SectionID: "temp:C:7",
			Markdown:  "**" + canvasHeadingFor(i18n.LangJA) + "**  \nResolved.",
		},
	}})
	gt.Value(t, f.stored(t).SlackCanvasID).Equal("F-RECORDED")
}

func TestUpdateCaseCanvas_AmbiguousSectionWritesNothing(t *testing.T) {
	ctx := context.Background()
	f := newCanvasFixture(t, i18n.LangEN, func(c *model.Case) { c.SlackCanvasID = "F-RECORDED" })
	f.sections[canvasHeadingFor(i18n.LangEN)] = []string{"temp:C:1", "temp:C:2"}

	err := f.uc.UpdateCaseCanvas(ctx, canvasWS, f.caseID, "Resolved.")
	gt.Error(t, err).Is(usecase.ErrCanvasSectionAmbiguous)
	gt.Array(t, f.edits).Length(0)
}

func TestUpdateCaseCanvas_ASectionFoundUnderBothHeadingsIsOneSection(t *testing.T) {
	ctx := context.Background()
	f := newCanvasFixture(t, i18n.LangEN, func(c *model.Case) { c.SlackCanvasID = "F-RECORDED" })
	f.sections[canvasHeadingFor(i18n.LangEN)] = []string{"temp:C:1"}
	f.sections[canvasHeadingFor(i18n.LangJA)] = []string{"temp:C:1"}

	gt.NoError(t, f.uc.UpdateCaseCanvas(ctx, canvasWS, f.caseID, "Resolved.")).Required()
	gt.Array(t, f.edits).Length(1).Required()
	gt.Value(t, f.edits[0].change.SectionID).Equal("temp:C:1")
}

func TestUpdateCaseCanvas_ADeletedCanvasIsReplaced(t *testing.T) {
	ctx := context.Background()
	f := newCanvasFixture(t, i18n.LangEN, func(c *model.Case) { c.SlackCanvasID = "F-DELETED" })
	f.lookupErr["F-DELETED"] = goerr.Wrap(slack.ErrCanvasNotFound, "lookup")

	gt.NoError(t, f.uc.UpdateCaseCanvas(ctx, canvasWS, f.caseID, "Resolved.")).Required()

	gt.Array(t, f.created).Length(1)
	gt.Array(t, f.edits).Length(0)
	stored := f.stored(t)
	gt.Value(t, stored.SlackCanvasID).Equal("F-CREATED")
	gt.Bool(t, stored.UpdatedAt.Equal(f.updatedAt)).True()
}

// conversations.info can go on naming a channel canvas after it was deleted.
// With no canvas recorded on the Case yet, that stale id is the first one
// tried; finding it gone must lead to a new canvas, not to an error.
func TestUpdateCaseCanvas_ADeletedCanvasTheChannelStillNamesIsReplaced(t *testing.T) {
	heading := canvasHeadingFor(i18n.LangEN)
	section := "**" + heading + "**  \nResolved."

	t.Run("the lookup finds it gone", func(t *testing.T) {
		f := newCanvasFixture(t, i18n.LangEN, nil)
		f.staleChannelCanvas = "F-STALE"
		f.lookupErr["F-STALE"] = goerr.Wrap(slack.ErrCanvasNotFound, "lookup")

		gt.NoError(t, f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, "Resolved.")).Required()

		gt.Value(t, f.lookups).Equal([]string{"F-STALE|" + heading})
		gt.Array(t, f.edits).Length(0)
		gt.Value(t, f.created).Equal([]string{section})
		gt.Number(t, f.infoCalls).Equal(1)
		stored := f.stored(t)
		gt.Value(t, stored.SlackCanvasID).Equal("F-CREATED")
		gt.Bool(t, stored.UpdatedAt.Equal(f.updatedAt)).True()
	})

	t.Run("the edit finds it gone", func(t *testing.T) {
		f := newCanvasFixture(t, i18n.LangEN, nil)
		f.staleChannelCanvas = "F-STALE"
		f.editErr["F-STALE"] = goerr.Wrap(slack.ErrCanvasNotFound, "edit")

		gt.NoError(t, f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, "Resolved.")).Required()

		gt.Value(t, f.edits).Equal([]canvasEdit{{
			canvasID: "F-STALE",
			change:   slack.CanvasChange{Operation: slack.CanvasOpInsertAtEnd, Markdown: section},
		}})
		gt.Value(t, f.created).Equal([]string{section})
		gt.Number(t, f.infoCalls).Equal(1)
		gt.Value(t, f.stored(t).SlackCanvasID).Equal("F-CREATED")
	})
}

// The recorded canvas was deleted and conversations.info still names it: the
// retry must not stop at the same missing canvas.
func TestUpdateCaseCanvas_ADeletedRecordedCanvasTheChannelStillNamesIsReplaced(t *testing.T) {
	heading := canvasHeadingFor(i18n.LangEN)
	section := "**" + heading + "**  \nResolved."

	t.Run("the channel still names the recorded canvas", func(t *testing.T) {
		f := newCanvasFixture(t, i18n.LangEN, func(c *model.Case) { c.SlackCanvasID = "F-DELETED" })
		f.staleChannelCanvas = "F-DELETED"
		f.editErr["F-DELETED"] = goerr.Wrap(slack.ErrCanvasNotFound, "edit")

		gt.NoError(t, f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, "Resolved.")).Required()

		// The missing canvas is asked for once, not again under the channel's
		// name for it.
		gt.Value(t, f.edits).Equal([]canvasEdit{{
			canvasID: "F-DELETED",
			change:   slack.CanvasChange{Operation: slack.CanvasOpInsertAtEnd, Markdown: section},
		}})
		gt.Value(t, f.created).Equal([]string{section})
		gt.Number(t, f.infoCalls).Equal(1)
		stored := f.stored(t)
		gt.Value(t, stored.SlackCanvasID).Equal("F-CREATED")
		gt.Bool(t, stored.UpdatedAt.Equal(f.updatedAt)).True()
	})

	t.Run("the channel names another deleted canvas", func(t *testing.T) {
		f := newCanvasFixture(t, i18n.LangEN, func(c *model.Case) { c.SlackCanvasID = "F-DELETED" })
		f.staleChannelCanvas = "F-STALE"
		f.editErr["F-DELETED"] = goerr.Wrap(slack.ErrCanvasNotFound, "edit")
		f.lookupErr["F-STALE"] = goerr.Wrap(slack.ErrCanvasNotFound, "lookup")

		gt.NoError(t, f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, "Resolved.")).Required()

		gt.Array(t, f.edits).Length(1).Required()
		gt.Value(t, f.edits[0].canvasID).Equal("F-DELETED")
		gt.Value(t, f.created).Equal([]string{section})
		gt.Value(t, f.stored(t).SlackCanvasID).Equal("F-CREATED")
	})

	t.Run("the channel names a live canvas", func(t *testing.T) {
		f := newCanvasFixture(t, i18n.LangEN, func(c *model.Case) { c.SlackCanvasID = "F-DELETED" })
		f.channelCanvas = "F-HUMAN"
		f.lookupErr["F-DELETED"] = goerr.Wrap(slack.ErrCanvasNotFound, "lookup")

		gt.NoError(t, f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, "Resolved.")).Required()

		gt.Array(t, f.created).Length(0)
		gt.Value(t, f.edits).Equal([]canvasEdit{{
			canvasID: "F-HUMAN",
			change:   slack.CanvasChange{Operation: slack.CanvasOpInsertAtEnd, Markdown: section},
		}})
		gt.Value(t, f.stored(t).SlackCanvasID).Equal("F-HUMAN")
	})
}

// Slack says the channel has a canvas, and the only one it names is gone. The
// write ends there with the error instead of going round again.
func TestUpdateCaseCanvas_ACanvasSlackReportsButCannotFindIsAnError(t *testing.T) {
	f := newCanvasFixture(t, i18n.LangEN, nil)
	f.staleChannelCanvas = "F-STALE"
	f.lookupErr["F-STALE"] = goerr.Wrap(slack.ErrCanvasNotFound, "lookup")
	f.createErr = slack.ErrChannelCanvasExists

	err := f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, "Resolved.")
	gt.Error(t, err).Is(slack.ErrCanvasNotFound)

	gt.Array(t, f.created).Length(1)
	gt.Number(t, f.infoCalls).Equal(2)
	gt.Array(t, f.edits).Length(0)
	gt.Value(t, f.stored(t).SlackCanvasID).Equal("")
}

// An error other than "the canvas is gone" is not a reason to create a canvas.
func TestUpdateCaseCanvas_AFailedWriteCreatesNothing(t *testing.T) {
	failure := goerr.New("slack answered an error")

	t.Run("on the recorded canvas", func(t *testing.T) {
		f := newCanvasFixture(t, i18n.LangEN, func(c *model.Case) { c.SlackCanvasID = "F-RECORDED" })
		f.editErr["F-RECORDED"] = failure

		gt.Error(t, f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, "Resolved.")).Is(failure)
		gt.Array(t, f.created).Length(0)
		gt.Number(t, f.infoCalls).Equal(0)
		gt.Value(t, f.stored(t).SlackCanvasID).Equal("F-RECORDED")
	})

	t.Run("on the canvas the channel names", func(t *testing.T) {
		f := newCanvasFixture(t, i18n.LangEN, nil)
		f.channelCanvas = "F-HUMAN"
		f.editErr["F-HUMAN"] = failure

		gt.Error(t, f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, "Resolved.")).Is(failure)
		gt.Array(t, f.created).Length(0)
		gt.Value(t, f.stored(t).SlackCanvasID).Equal("")
	})
}

func TestUpdateCaseCanvas_ACanvasCreatedConcurrentlyIsUsed(t *testing.T) {
	ctx := context.Background()
	f := newCanvasFixture(t, i18n.LangEN, nil)
	f.createErr = slack.ErrChannelCanvasExists
	calls := 0
	// conversations.info names no canvas the first time and the one someone
	// else just created the second time.
	f.uc = usecase.NewCaseUseCase(f.repo, registryFor(i18n.LangEN), &mockSlackService{
		getChannelInfoFn: func(_ context.Context, channelID string) (*slack.ChannelInfo, error) {
			calls++
			if calls == 1 {
				return &slack.ChannelInfo{ID: channelID}, nil
			}
			return &slack.ChannelInfo{ID: channelID, CanvasID: "F-RACE"}, nil
		},
		createChannelCanvasFn: func(context.Context, string, string) (string, error) {
			return "", slack.ErrChannelCanvasExists
		},
		lookupCanvasSectionsFn: func(context.Context, string, string) ([]string, error) { return nil, nil },
		editCanvasFn: func(_ context.Context, canvasID string, change slack.CanvasChange) error {
			f.edits = append(f.edits, canvasEdit{canvasID: canvasID, change: change})
			return nil
		},
	}, nil, "")

	gt.NoError(t, f.uc.UpdateCaseCanvas(ctx, canvasWS, f.caseID, "Resolved.")).Required()
	gt.Array(t, f.edits).Length(1).Required()
	gt.Value(t, f.edits[0].canvasID).Equal("F-RACE")
	gt.Value(t, f.edits[0].change.Operation).Equal(slack.CanvasOpInsertAtEnd)
	gt.Value(t, f.stored(t).SlackCanvasID).Equal("F-RACE")
}

func TestUpdateCaseCanvas_RefusesAThreadModeCase(t *testing.T) {
	ctx := context.Background()
	f := newCanvasFixture(t, i18n.LangEN, func(c *model.Case) { c.SlackThreadTS = "1700000000.000100" })

	err := f.uc.UpdateCaseCanvas(ctx, canvasWS, f.caseID, "Resolved.")
	gt.Error(t, err).Is(usecase.ErrInvalidArgument)
	gt.Array(t, f.created).Length(0)
	gt.Array(t, f.lookups).Length(0)
	gt.Array(t, f.edits).Length(0)
}

func TestUpdateCaseCanvas_PrivateCaseAccess(t *testing.T) {
	newPrivate := func(t *testing.T) *canvasFixture {
		return newCanvasFixture(t, i18n.LangEN, func(c *model.Case) {
			c.IsPrivate = true
			c.ChannelUserIDs = []string{"U-MEMBER"}
		})
	}

	t.Run("a non-member is denied and nothing is written", func(t *testing.T) {
		f := newPrivate(t)
		ctx := auth.ContextWithToken(context.Background(), &auth.Token{Sub: "U-OUTSIDER"})
		err := f.uc.UpdateCaseCanvas(ctx, canvasWS, f.caseID, "Resolved.")
		gt.Error(t, err).Is(usecase.TestErrAccessDenied)
		gt.Array(t, f.created).Length(0)
		gt.Array(t, f.edits).Length(0)
	})

	t.Run("a member writes", func(t *testing.T) {
		f := newPrivate(t)
		ctx := auth.ContextWithToken(context.Background(), &auth.Token{Sub: "U-MEMBER"})
		gt.NoError(t, f.uc.UpdateCaseCanvas(ctx, canvasWS, f.caseID, "Resolved.")).Required()
		gt.Array(t, f.created).Length(1)
	})

	t.Run("a context with no token (the Job agent) writes", func(t *testing.T) {
		f := newPrivate(t)
		gt.NoError(t, f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, "Resolved.")).Required()
		gt.Array(t, f.created).Length(1)
	})
}

func TestUpdateCaseCanvas_RendersOneParagraph(t *testing.T) {
	heading := "**" + canvasHeadingFor(i18n.LangEN) + "**"
	cases := []struct {
		name     string
		markdown string
		want     string
	}{
		{
			name:     "mentions are removed and labels kept",
			markdown: "Ask <@U1|alice> and <@U2>, cc <!here> <!subteam^S1|@oncall> ![](@U3) ![](!channel) done",
			want:     heading + "  \nAsk alice and , cc  oncall   done",
		},
		{
			name:     "blocks are flattened into lines",
			markdown: "# Status\n\n- first\n* second\n1. one\n2) two\n> quoted\n> - quoted item\n---\n```\ncode\n```\n| a | b |\n|---|---|\n| 1 | 2 |",
			want:     heading + "  \n**Status**  \n• first  \n• second  \n(1) one  \n(2) two  \nquoted  \n• quoted item  \ncode  \n| a | b |  \n| 1 | 2 |",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCanvasFixture(t, i18n.LangEN, nil)
			gt.NoError(t, f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, tc.markdown)).Required()
			gt.Value(t, f.created).Equal([]string{tc.want})
		})
	}

	t.Run("markdown with nothing to write is refused", func(t *testing.T) {
		f := newCanvasFixture(t, i18n.LangEN, nil)
		err := f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, "\n---\n<!here>\n```\n")
		gt.Error(t, err).Is(usecase.ErrInvalidArgument)
		gt.Array(t, f.created).Length(0)
	})
}

// Removing a mention joins the text around it, which can spell another one.
func TestUpdateCaseCanvas_RemovesNestedMentions(t *testing.T) {
	heading := "**" + canvasHeadingFor(i18n.LangEN) + "**"
	cases := []struct {
		name     string
		markdown string
		want     string
	}{
		{
			name:     "a mention as the label of another",
			markdown: "a <@U1|<@U2>> b",
			want:     heading + "  \na  b",
		},
		{
			name:     "a mention inside the id of another",
			markdown: "a <<@U9>@U2> b",
			want:     heading + "  \na  b",
		},
		{
			name:     "a canvas mention inside another",
			markdown: "a !![](@x)[](@U2) b",
			want:     heading + "  \na  b",
		},
		{
			name:     "a canvas mention inside another, both placeholders",
			markdown: "a !![](@x)[](@y) b",
			want:     heading + "  \na  b",
		},
		{
			name:     "three levels",
			markdown: "a <<<@U1>@U2>@U3> b",
			want:     heading + "  \na  b",
		},
		{
			name:     "a mention as the label of a broadcast",
			markdown: "a <!here|<@U1>> b",
			want:     heading + "  \na  b",
		},
		{
			name:     "the innermost label is kept",
			markdown: "a <@U1|<@U2|bob>> b",
			want:     heading + "  \na bob b",
		},
		{
			name:     "a label that completes a canvas mention",
			markdown: "a ![](<@U1|@@U2>) b",
			want:     heading + "  \na  b",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCanvasFixture(t, i18n.LangEN, nil)
			gt.NoError(t, f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, tc.markdown)).Required()
			gt.Array(t, f.created).Length(1).Required()
			gt.String(t, f.created[0]).ContainsNone("<@", "<!", "![](@")
			gt.String(t, f.created[0]).Equal(tc.want)
		})
	}

	t.Run("markdown that is nothing but nested mentions is refused", func(t *testing.T) {
		f := newCanvasFixture(t, i18n.LangEN, nil)
		err := f.uc.UpdateCaseCanvas(context.Background(), canvasWS, f.caseID, "<<<@U1>@U2>@U3>\n!![](@x)[](@U2)")
		gt.Error(t, err).Is(usecase.ErrInvalidArgument)
		gt.Array(t, f.created).Length(0)
	})
}

func registryFor(lang i18n.Lang) *model.WorkspaceRegistry {
	registry := model.NewWorkspaceRegistry()
	registry.Register(&model.WorkspaceEntry{
		Workspace:   model.Workspace{ID: canvasWS},
		FieldSchema: &config.FieldSchema{},
		CaseMode:    model.CaseModeChannel,
		Language:    lang,
	})
	return registry
}
