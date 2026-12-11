package job

import (
	"context"
	"errors"
	"time"

	"github.com/m-mizutani/goerr/v2"

	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/types"
	slacksvc "github.com/m-mizutani/hecatoncheires/pkg/service/slack"
)

// ChannelDescriber reads a Slack channel's current state. It is the slice of
// the Slack service a Job run condition needs to tell whether the Case's
// channel was archived.
type ChannelDescriber interface {
	GetChannelInfo(ctx context.Context, channelID string) (*slacksvc.ChannelInfo, error)
}

// conditionAllows evaluates the Job's run condition for the Case the event
// names. A Job without a condition, and a manual run, always pass. A failure
// to build the input or evaluate the policy is returned, and the caller does
// not run the Job: a condition exists to keep the Job away from Cases it must
// not touch, so it fails closed.
func (r *JobRunner) conditionAllows(ctx context.Context, j *model.Job, ev Event) (bool, error) {
	if j.Condition == nil || ev.Domain == model.JobEventDomainManual {
		return true, nil
	}
	in, err := r.buildConditionInput(ctx, j, ev)
	if err != nil {
		return false, goerr.Wrap(err, "build job condition input",
			goerr.V("job_id", j.ID), goerr.V("case_id", ev.CaseID))
	}
	var res model.JobConditionResult
	if err := j.Condition.Query(ctx, model.JobConditionQuery, in, &res); err != nil {
		return false, goerr.Wrap(err, "evaluate job condition",
			goerr.V("job_id", j.ID), goerr.V("case_id", ev.CaseID))
	}
	return res.Run, nil
}

// buildConditionInput assembles the document the condition policy reads.
func (r *JobRunner) buildConditionInput(ctx context.Context, j *model.Job, ev Event) (*model.JobConditionInput, error) {
	now := r.clock()

	c, err := r.deps.Repo.Case().Get(ctx, ev.WorkspaceID, ev.CaseID)
	if err != nil {
		return nil, goerr.Wrap(err, "load case")
	}

	lastRunAt, runCount, err := r.lastRun(ctx, j, ev)
	if err != nil {
		return nil, err
	}

	newMessages, err := r.countMessagesSince(ctx, ev.WorkspaceID, c.ID, lastRunAt)
	if err != nil {
		return nil, err
	}

	entry, err := r.deps.Registry.Get(ev.WorkspaceID)
	if err != nil {
		return nil, goerr.Wrap(err, "resolve workspace", goerr.V("workspace_id", ev.WorkspaceID))
	}
	cal := entry.Calendar

	in := &model.JobConditionInput{
		Now:   now.UTC().Format(time.RFC3339),
		Job:   model.JobConditionJob{ID: j.ID, SecondsSinceLastRun: -1, RunCount: runCount},
		Today: model.JobConditionToday{IsBusinessDay: cal.IsBusinessDay(now)},
		Event: model.JobConditionEvent{
			Domain:    string(ev.Domain),
			Lifecycle: string(ev.CaseLifecycle),
		},
		Case: conditionCase(c, cal, now),
	}
	in.Case.NewMessageCount = newMessages
	if !lastRunAt.IsZero() {
		in.Job.LastRunAt = lastRunAt.UTC().Format(time.RFC3339)
		in.Job.SecondsSinceLastRun = int64(now.Sub(lastRunAt) / time.Second)
	}

	if c.SlackChannelID != "" && r.deps.ChannelDescriber != nil {
		info, err := r.deps.ChannelDescriber.GetChannelInfo(ctx, c.SlackChannelID)
		if err != nil {
			return nil, goerr.Wrap(err, "describe case channel",
				goerr.V("channel_id", c.SlackChannelID))
		}
		in.Channel = &model.JobConditionChannel{
			ID:       info.ID,
			Name:     info.Name,
			Archived: info.IsArchived,
		}
	}
	return in, nil
}

// lastRun returns when the Job last ran on the Case (the zero time when it
// never did) and how many times it has run there. A scheduled event already
// carries both; a case event reads the run record.
func (r *JobRunner) lastRun(ctx context.Context, j *model.Job, ev Event) (time.Time, int64, error) {
	if ev.Domain == model.JobEventDomainScheduled {
		return ev.LastRunAt, ev.RunCount, nil
	}
	run, err := r.deps.Repo.JobRun().Get(ctx, model.JobRunKey{
		WorkspaceID: ev.WorkspaceID, CaseID: ev.CaseID, JobID: j.ID,
	})
	if errors.Is(err, interfaces.ErrJobRunNotFound) {
		return time.Time{}, 0, nil
	}
	if err != nil {
		return time.Time{}, 0, goerr.Wrap(err, "load job run")
	}
	if run == nil {
		return time.Time{}, 0, nil
	}
	return run.LastRunAt, run.RunCount, nil
}

// countMessagesSince counts the Case's stored channel messages created after
// since (every stored message when since is zero), up to
// model.NewMessageCountCap. One page is read: the repository returns newest
// first, so the page holds every message the cap could count.
func (r *JobRunner) countMessagesSince(ctx context.Context, workspaceID string, caseID int64, since time.Time) (int, error) {
	msgs, _, err := r.deps.Repo.CaseMessage().List(ctx, workspaceID, caseID, model.NewMessageCountCap, "")
	if err != nil {
		return 0, goerr.Wrap(err, "list case messages")
	}
	n := 0
	for _, m := range msgs {
		if m == nil {
			continue
		}
		if !since.IsZero() && !m.CreatedAt().After(since) {
			break
		}
		n++
	}
	return n, nil
}

// conditionCase renders the Case for the condition input.
func conditionCase(c *model.Case, cal *model.BusinessCalendar, now time.Time) model.JobConditionCase {
	assignees := c.AssigneeIDs
	if assignees == nil {
		assignees = []string{}
	}
	out := model.JobConditionCase{
		ID:                       c.ID,
		Title:                    c.Title,
		Status:                   c.Status.String(),
		BoardStatus:              c.BoardStatus,
		IsPrivate:                c.IsPrivate,
		IsTest:                   c.IsTest,
		ReporterID:               c.ReporterID,
		AssigneeIDs:              assignees,
		Fields:                   make(map[string]any, len(c.FieldValues)),
		CreatedAt:                c.CreatedAt.UTC().Format(time.RFC3339),
		SecondsSinceCreated:      int64(now.Sub(c.CreatedAt) / time.Second),
		BusinessDaysSinceCreated: cal.BusinessDaysSince(c.CreatedAt, now),
		BusinessDaysSinceDate:    map[string]int{},
	}
	for id, fv := range c.FieldValues {
		out.Fields[id] = conditionFieldValue(fv.Value)
		if fv.Type != types.FieldTypeDate {
			continue
		}
		if d, ok := dateFieldTime(fv.Value); ok {
			out.BusinessDaysSinceDate[id] = cal.BusinessDaysSince(d, now)
		}
	}
	return out
}

// conditionFieldValue renders a stored value in the JSON shape the policy
// reads: a date as RFC3339, everything else as stored.
func conditionFieldValue(v any) any {
	if t, ok := v.(time.Time); ok {
		return t.UTC().Format(time.RFC3339)
	}
	return v
}

// dateFieldTime reads a stored date field value, which is either a time.Time
// or an RFC3339 string.
func dateFieldTime(v any) (time.Time, bool) {
	switch d := v.(type) {
	case time.Time:
		return d, true
	case string:
		t, err := time.Parse(time.RFC3339, d)
		if err != nil {
			return time.Time{}, false
		}
		return t, true
	default:
		return time.Time{}, false
	}
}
