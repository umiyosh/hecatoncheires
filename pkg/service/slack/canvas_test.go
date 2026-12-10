package slack_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/m-mizutani/gt"

	"github.com/m-mizutani/hecatoncheires/pkg/service/slack"
)

// canvasServer answers the three canvas methods and records each request's
// form, so a test can assert what reached Slack.
type canvasServer struct {
	requests map[string][]url.Values
	reply    map[string]string
}

func newCanvasServer(t *testing.T, reply map[string]string) (*canvasServer, slack.Service) {
	t.Helper()
	cs := &canvasServer{requests: map[string][]url.Values{}, reply: reply}
	mux := http.NewServeMux()
	for _, method := range []string{"conversations.canvases.create", "canvases.sections.lookup", "canvases.edit"} {
		mux.HandleFunc("/"+method, func(w http.ResponseWriter, r *http.Request) {
			gt.NoError(t, r.ParseForm()).Required()
			cs.requests[method] = append(cs.requests[method], r.Form)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(cs.reply[method]))
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	svc, err := slack.NewWithAPIURLForTest("xoxb-test", srv.URL+"/")
	gt.NoError(t, err).Required()
	return cs, svc
}

func TestCreateChannelCanvas(t *testing.T) {
	ctx := context.Background()

	t.Run("sends the markdown and returns the canvas id", func(t *testing.T) {
		cs, svc := newCanvasServer(t, map[string]string{
			"conversations.canvases.create": `{"ok":true,"canvas_id":"F0NEW"}`,
		})
		id, err := svc.CreateChannelCanvas(ctx, "C1", "**Bot**  \nline")
		gt.NoError(t, err).Required()
		gt.Value(t, id).Equal("F0NEW")

		req := cs.requests["conversations.canvases.create"]
		gt.Array(t, req).Length(1).Required()
		gt.Value(t, req[0].Get("channel_id")).Equal("C1")
		var content map[string]string
		gt.NoError(t, json.Unmarshal([]byte(req[0].Get("document_content")), &content)).Required()
		gt.Value(t, content).Equal(map[string]string{"type": "markdown", "markdown": "**Bot**  \nline"})
	})

	t.Run("an existing channel canvas is ErrChannelCanvasExists", func(t *testing.T) {
		_, svc := newCanvasServer(t, map[string]string{
			"conversations.canvases.create": `{"ok":false,"error":"channel_canvas_already_exists"}`,
		})
		_, err := svc.CreateChannelCanvas(ctx, "C1", "x")
		gt.Error(t, err).Is(slack.ErrChannelCanvasExists)
	})

	t.Run("other errors are returned as they are", func(t *testing.T) {
		_, svc := newCanvasServer(t, map[string]string{
			"conversations.canvases.create": `{"ok":false,"error":"missing_scope"}`,
		})
		_, err := svc.CreateChannelCanvas(ctx, "C1", "x")
		gt.Value(t, err).NotNil().Required()
		gt.Bool(t, errors.Is(err, slack.ErrChannelCanvasExists)).False()
	})
}

func TestLookupCanvasSections(t *testing.T) {
	ctx := context.Background()

	t.Run("searches by text across section types", func(t *testing.T) {
		cs, svc := newCanvasServer(t, map[string]string{
			"canvases.sections.lookup": `{"ok":true,"sections":[{"id":"temp:C:1"},{"id":"temp:C:2"}]}`,
		})
		ids, err := svc.LookupCanvasSections(ctx, "F1", "Status summary")
		gt.NoError(t, err).Required()
		gt.Value(t, ids).Equal([]string{"temp:C:1", "temp:C:2"})

		req := cs.requests["canvases.sections.lookup"]
		gt.Array(t, req).Length(1).Required()
		gt.Value(t, req[0].Get("canvas_id")).Equal("F1")
		var criteria map[string]any
		gt.NoError(t, json.Unmarshal([]byte(req[0].Get("criteria")), &criteria)).Required()
		gt.Value(t, criteria).Equal(map[string]any{"contains_text": "Status summary"})
	})

	for _, code := range []string{"canvas_not_found", "canvas_deleted"} {
		t.Run(code+" is ErrCanvasNotFound", func(t *testing.T) {
			_, svc := newCanvasServer(t, map[string]string{
				"canvases.sections.lookup": `{"ok":false,"error":"` + code + `"}`,
			})
			_, err := svc.LookupCanvasSections(ctx, "F1", "x")
			gt.Error(t, err).Is(slack.ErrCanvasNotFound)
		})
	}
}

func TestEditCanvas(t *testing.T) {
	ctx := context.Background()

	t.Run("sends one change", func(t *testing.T) {
		cs, svc := newCanvasServer(t, map[string]string{"canvases.edit": `{"ok":true}`})
		gt.NoError(t, svc.EditCanvas(ctx, "F1", slack.CanvasChange{
			Operation: slack.CanvasOpReplace, SectionID: "temp:C:1", Markdown: "**Bot**  \nnew",
		})).Required()

		req := cs.requests["canvases.edit"]
		gt.Array(t, req).Length(1).Required()
		gt.Value(t, req[0].Get("canvas_id")).Equal("F1")
		var changes []map[string]any
		gt.NoError(t, json.Unmarshal([]byte(req[0].Get("changes")), &changes)).Required()
		gt.Value(t, changes).Equal([]map[string]any{{
			"operation":        "replace",
			"section_id":       "temp:C:1",
			"document_content": map[string]any{"type": "markdown", "markdown": "**Bot**  \nnew"},
		}})
	})

	t.Run("insert_at_end names no section", func(t *testing.T) {
		cs, svc := newCanvasServer(t, map[string]string{"canvases.edit": `{"ok":true}`})
		gt.NoError(t, svc.EditCanvas(ctx, "F1", slack.CanvasChange{
			Operation: slack.CanvasOpInsertAtEnd, Markdown: "x",
		})).Required()
		var changes []map[string]any
		gt.NoError(t, json.Unmarshal([]byte(cs.requests["canvases.edit"][0].Get("changes")), &changes)).Required()
		gt.Value(t, changes[0]["operation"]).Equal("insert_at_end")
		_, named := changes[0]["section_id"]
		gt.Bool(t, named).False()
	})

	t.Run("a deleted canvas is ErrCanvasNotFound", func(t *testing.T) {
		_, svc := newCanvasServer(t, map[string]string{"canvases.edit": `{"ok":false,"error":"canvas_deleted"}`})
		err := svc.EditCanvas(ctx, "F1", slack.CanvasChange{Operation: slack.CanvasOpInsertAtEnd, Markdown: "x"})
		gt.Error(t, err).Is(slack.ErrCanvasNotFound)
	})
}
