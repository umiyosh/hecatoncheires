package env

import slacksvc "github.com/m-mizutani/hecatoncheires/pkg/service/slack"

// NewFakeSlackForTest exposes the eval harness's in-memory Slack.
func NewFakeSlackForTest() slacksvc.Service { return newFakeSlack() }

// FakeSlackCanvasForTest returns the sections of the canvas of channelID held
// by a fake built with NewFakeSlackForTest, nil when the channel has none.
func FakeSlackCanvasForTest(svc slacksvc.Service, channelID string) []string {
	f := svc.(*fakeSlack)
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.canvases[f.channelCanvas[channelID]]
	if !ok {
		return nil
	}
	return append([]string(nil), c.sections...)
}
