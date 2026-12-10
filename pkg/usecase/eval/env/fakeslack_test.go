package env_test

import (
	"context"
	"testing"

	"github.com/m-mizutani/gt"

	slacksvc "github.com/m-mizutani/hecatoncheires/pkg/service/slack"
	"github.com/m-mizutani/hecatoncheires/pkg/usecase/eval/env"
)

func TestFakeSlack_Canvas(t *testing.T) {
	ctx := context.Background()
	svc := env.NewFakeSlackForTest()

	info, err := svc.GetChannelInfo(ctx, "C-CASE")
	gt.NoError(t, err).Required()
	gt.Value(t, info.CanvasID).Equal("")

	id, err := svc.CreateChannelCanvas(ctx, "C-CASE", "**Bot**  \nfirst")
	gt.NoError(t, err).Required()
	info, err = svc.GetChannelInfo(ctx, "C-CASE")
	gt.NoError(t, err).Required()
	gt.Value(t, info.CanvasID).Equal(id)

	_, err = svc.CreateChannelCanvas(ctx, "C-CASE", "again")
	gt.Error(t, err).Is(slacksvc.ErrChannelCanvasExists)

	gt.NoError(t, svc.EditCanvas(ctx, id, slacksvc.CanvasChange{
		Operation: slacksvc.CanvasOpInsertAtEnd, Markdown: "a person's notes",
	})).Required()
	ids, err := svc.LookupCanvasSections(ctx, id, "**Bot**")
	gt.NoError(t, err).Required()
	gt.Array(t, ids).Length(1).Required()

	gt.NoError(t, svc.EditCanvas(ctx, id, slacksvc.CanvasChange{
		Operation: slacksvc.CanvasOpReplace, SectionID: ids[0], Markdown: "**Bot**  \nsecond",
	})).Required()
	gt.Value(t, env.FakeSlackCanvasForTest(svc, "C-CASE")).Equal([]string{"**Bot**  \nsecond", "a person's notes"})

	_, err = svc.LookupCanvasSections(ctx, "F-MISSING", "x")
	gt.Error(t, err).Is(slacksvc.ErrCanvasNotFound)
	gt.Error(t, svc.EditCanvas(ctx, "F-MISSING", slacksvc.CanvasChange{Operation: slacksvc.CanvasOpInsertAtEnd})).Is(slacksvc.ErrCanvasNotFound)
}
