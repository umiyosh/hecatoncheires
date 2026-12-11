package job

import (
	"context"
	"time"

	"github.com/m-mizutani/goerr/v2"

	"github.com/m-mizutani/hecatoncheires/pkg/agent/runtrace"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/utils/errutil"
)

// ruleStrategyLabel is the strategy a rule run reports on its summary line.
const ruleStrategyLabel = "rule"

// runErrorStageAction labels the RUN_ERROR event of a rule run whose action
// failed.
const runErrorStageAction = "action"

// runRule performs a rule Job's fixed actions on the Case and records the run.
// No LLM is involved, so there are no prompts, no tools and no operational
// session log: the action's own post is the only thing that reaches Slack.
//
// It is entered with the lease held and after the run condition allowed the
// pair. It is not subject to the scheduled concurrency limit, which exists to
// keep agent runs from hitting LLM rate limits; a rule run makes one Slack call.
//
// A failed run does NOT advance LastRunAt: it is recorded as FAILED with the
// previous LastRunAt (zero when the Job never ran on this Case), so a scheduled
// trigger finds it due again on the next tick and a condition reading
// `job.seconds_since_last_run == -1` still sees "never ran". A case-event
// trigger has no next tick; its failure stays recorded until a manual run.
func (r *JobRunner) runRule(ctx context.Context, j *model.Job, ev Event, key model.JobRunKey, prevLastRunAt time.Time, sum *runSummary) error {
	sum.strategy = ruleStrategyLabel
	sum.admitMs = max(r.clock().Sub(sum.startedAt).Milliseconds(), 0)
	stageAt := r.clock()

	c, err := r.deps.Repo.Case().Get(ctx, ev.WorkspaceID, ev.CaseID)
	if err != nil {
		return r.recordRuleFailure(ctx, key, prevLastRunAt, goerr.Wrap(err, "load case",
			goerr.V("workspace_id", ev.WorkspaceID), goerr.V("case_id", ev.CaseID)))
	}
	if r.deps.RulePoster == nil {
		return r.recordRuleFailure(ctx, key, prevLastRunAt, goerr.New("no slack poster is configured for rule jobs",
			goerr.V("job_id", j.ID)))
	}
	if c.SlackChannelID == "" {
		return r.recordRuleFailure(ctx, key, prevLastRunAt, goerr.New("case has no slack channel",
			goerr.V("job_id", j.ID), goerr.V("case_id", c.ID)))
	}

	runID := r.newRunID()
	traceID := r.newTraceID()
	logRec := &model.JobRunLog{
		WorkspaceID:    key.WorkspaceID,
		CaseID:         key.CaseID,
		JobID:          key.JobID,
		RunID:          runID,
		TraceID:        traceID,
		Stage:          model.JobRunStageRunning,
		StartedAt:      r.clock(),
		ExecutorKind:   model.ExecutorKindRule,
		EventType:      string(ev.Domain),
		EventTriggerAt: ev.Timestamp.UTC(),
	}
	if createErr := r.deps.Repo.JobRunLog().Create(ctx, logRec); createErr != nil {
		return r.recordRuleFailure(ctx, key, prevLastRunAt, goerr.Wrap(createErr, "create job run log",
			goerr.V("run_id", runID)))
	}
	sum.runID = runID
	sum.prepareMs = max(r.clock().Sub(stageAt).Milliseconds(), 0)

	stageAt = r.clock()
	actErr := r.performRuleActions(ctx, j, c)
	sum.executeMs = max(r.clock().Sub(stageAt).Milliseconds(), 0)

	stageAt = r.clock()
	defer func() { sum.finishMs = max(r.clock().Sub(stageAt).Milliseconds(), 0) }()

	endedAt := r.clock()
	logRec.EndedAt = endedAt
	status, lastRunAt := model.JobRunStatusSuccess, endedAt
	if actErr != nil {
		status, lastRunAt = model.JobRunStatusFailed, prevLastRunAt
		logRec.Stage = model.JobRunStageFailed
		logRec.Error = actErr.Error()
		handler := runtrace.NewHandler(r.deps.Repo.JobRunEvent(), runtrace.Routing{
			WorkspaceID: key.WorkspaceID,
			CaseID:      key.CaseID,
			JobID:       key.JobID,
			RunID:       runID,
			TraceID:     traceID,
		}, r.clock)
		if emitErr := handler.EmitRunError(ctx, runErrorStageAction, logRec.Error); emitErr != nil {
			errutil.Handle(ctx, emitErr, "job: append run_error event for rule run")
		}
	} else {
		logRec.Stage = model.JobRunStageSuccess
	}
	if finErr := r.deps.Repo.JobRunLog().Finish(ctx, logRec); finErr != nil {
		errutil.Handle(ctx, finErr, "job: finish rule job run log")
	}

	if recErr := r.deps.Repo.JobRun().RecordRun(ctx, key, status, lastRunAt, runID, traceID, logRec.Error); recErr != nil {
		sum.outcome = outcomeFailed
		if actErr != nil {
			return goerr.Wrap(actErr, "rule job failed (and record-run also failed)",
				goerr.V("record_run_error", recErr.Error()))
		}
		return goerr.Wrap(recErr, "record successful rule run")
	}
	if actErr != nil {
		sum.outcome = outcomeFailed
		return actErr
	}
	sum.outcome = outcomeCompleted
	return nil
}

// performRuleActions runs the Job's actions in order and stops at the first
// failure. A thread-mode Case is posted into its thread; a channel-mode Case
// gets a new message in its channel.
func (r *JobRunner) performRuleActions(ctx context.Context, j *model.Job, c *model.Case) error {
	for i, a := range j.Actions {
		switch a.Type {
		case model.JobActionSlackPost:
			var err error
			if c.SlackThreadTS != "" {
				_, err = r.deps.RulePoster.PostThreadReply(ctx, c.SlackChannelID, c.SlackThreadTS, a.Text)
			} else {
				_, err = r.deps.RulePoster.PostMessage(ctx, c.SlackChannelID, a.Text)
			}
			if err != nil {
				return goerr.Wrap(err, "post rule job text to slack",
					goerr.V("job_id", j.ID), goerr.V("action_index", i),
					goerr.V("channel_id", c.SlackChannelID), goerr.V("thread_ts", c.SlackThreadTS))
			}
		default:
			// Unreachable for a validated Job; refuse rather than skip so a new
			// type added to the model without a branch here fails loudly.
			return goerr.New("unsupported job action type",
				goerr.V("job_id", j.ID), goerr.V("type", string(a.Type)))
		}
	}
	return nil
}

// recordRuleFailure records a rule run that failed before its run log existed.
// Unlike recordPrepareFailure it keeps the previous LastRunAt, for the reason
// runRule gives.
func (r *JobRunner) recordRuleFailure(ctx context.Context, key model.JobRunKey, prevLastRunAt time.Time, cause error) error {
	if recErr := r.deps.Repo.JobRun().RecordRun(ctx, key, model.JobRunStatusFailed, prevLastRunAt, "", "", cause.Error()); recErr != nil {
		return goerr.Wrap(cause, "rule job failed before running (and record-run also failed)",
			goerr.V("record_run_error", recErr.Error()))
	}
	return cause
}
