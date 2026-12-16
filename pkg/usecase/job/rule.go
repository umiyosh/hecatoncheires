package job

import (
	"context"
	"time"

	"github.com/m-mizutani/goerr/v2"

	"github.com/m-mizutani/hecatoncheires/pkg/agent/runtrace"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	slacksvc "github.com/m-mizutani/hecatoncheires/pkg/service/slack"
	"github.com/m-mizutani/hecatoncheires/pkg/utils/errutil"
)

// ruleStrategyLabel is the strategy a rule run reports on its summary line.
const ruleStrategyLabel = "rule"

// runErrorStageAction labels the RUN_ERROR event of a rule run whose action
// failed.
const runErrorStageAction = "action"

// ruleRetryLimit is how many failed attempts in a row stop a rule Job on a
// Case. A trigger keeps a failed pair due (LastRunAt does not advance), so
// without a bound a post Slack keeps refusing is attempted on every tick.
const ruleRetryLimit = 3

// ruleRetry is a rule Job's retry state on one Case, as it stands for the
// attempt about to be made.
type ruleRetry struct {
	// streak is the number of failed attempts the next failure adds to.
	streak int64
	// stopped is set when the pair must not be attempted again.
	stopped bool
}

// ruleRetryOf reads the retry state off the run record. For a Job on a cron
// schedule, a failure from before the schedule last fired belongs to an
// earlier window and no longer counts: a daily Job that failed yesterday is
// attempted afresh today. Any other Job (an `every` schedule, a case event)
// has no next window, so its stop lasts until a success or a manual run.
func ruleRetryOf(j *model.Job, run *model.JobRun, now time.Time) ruleRetry {
	if run == nil || !failureCounts(j, run.LastFailedAt, now) {
		return ruleRetry{}
	}
	return ruleRetry{streak: run.FailureStreak, stopped: run.Stopped}
}

// failureCounts reports whether a failure at failedAt still counts at now: it
// does unless there is none, or a cron schedule has fired since.
//
// The schedule is read in UTC. A cron schedule with no zone of its own fires
// in the zone of the time it is asked about, so a failure time carrying
// another zone (the clock's, or the one a repository hands back) would move
// the window by that offset.
func failureCounts(j *model.Job, failedAt, now time.Time) bool {
	if failedAt.IsZero() {
		return false
	}
	if s := j.Events.Scheduled; s != nil && s.Cron != nil && !s.Cron.Next(failedAt.UTC()).After(now.UTC()) {
		return false
	}
	return true
}

// stoppedBySweep reports whether a scheduled trigger is for a pair the sweep
// read as stopped. Such a trigger is dropped before the condition and the
// lease, so a stopped pair costs no read and no write per tick. Run checks
// again under the lease, on the record as it is then, for a trigger raised
// before the pair stopped and for case events, which carry no record.
func stoppedBySweep(j *model.Job, ev Event, now time.Time) bool {
	return j.IsRule() && ev.Domain == model.JobEventDomainScheduled &&
		ev.Stopped && failureCounts(j, ev.LastFailedAt, now)
}

// ruleFailure is a failed rule attempt and whether retrying it can help.
type ruleFailure struct {
	err       error
	permanent bool
}

// runRule performs a rule Job's fixed actions on the Case and records the run.
// No LLM is involved, so there are no prompts, no tools and no operational
// session log: the action's own post is the only thing that reaches Slack.
//
// It is entered with the lease held, after the run condition allowed the pair
// and after Run dropped every trigger but a manual one for a pair that
// stopped. It is not subject to the scheduled concurrency limit, which exists to
// keep agent runs from hitting LLM rate limits; a rule run makes one Slack call.
//
// A failed run does NOT advance LastRunAt: it is recorded as FAILED with the
// previous LastRunAt (zero when the Job never ran on this Case), so a scheduled
// trigger finds it due again on the next tick and a condition reading
// `job.seconds_since_last_run == -1` still sees "never ran". A case-event
// trigger has no next tick; its failure stays recorded until a manual run.
//
// Retries are bounded (ruleRetryOf / failureAfter). A failure no retry can
// fix — no Slack channel on the Case, no poster configured, a channel the bot
// cannot post to, a token or scope Slack refuses — stops the pair at once; any
// other failure stops it after ruleRetryLimit in a row. A stopped pair is
// skipped without a record until a manual run, or, for a cron-scheduled Job,
// until the schedule fires again. A success clears the count.
//
// c is the Case the run condition was judged on; nil when the Job has no
// condition or the run is manual, and then it is loaded here.
func (r *JobRunner) runRule(ctx context.Context, j *model.Job, ev Event, key model.JobRunKey, existing *model.JobRun, c *model.Case, sum *runSummary) error {
	sum.strategy = ruleStrategyLabel
	sum.admitMs = max(r.clock().Sub(sum.startedAt).Milliseconds(), 0)
	stageAt := r.clock()

	prevLastRunAt := lastRunAtOf(existing)
	retry := ruleRetryOf(j, existing, stageAt)
	fail := func(f ruleFailure) error {
		return r.recordRuleFailure(ctx, key, prevLastRunAt, retry, f)
	}

	if c == nil {
		loaded, err := r.deps.Repo.Case().Get(ctx, ev.WorkspaceID, ev.CaseID)
		if err != nil {
			return fail(ruleFailure{err: goerr.Wrap(err, "load case",
				goerr.V("workspace_id", ev.WorkspaceID), goerr.V("case_id", ev.CaseID))})
		}
		c = loaded
	}
	if r.deps.RulePoster == nil {
		return fail(ruleFailure{permanent: true, err: goerr.New("no slack poster is configured for rule jobs",
			goerr.V("job_id", j.ID))})
	}
	if c.SlackChannelID == "" {
		return fail(ruleFailure{permanent: true, err: goerr.New("case has no slack channel",
			goerr.V("job_id", j.ID), goerr.V("case_id", c.ID))})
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
		return fail(ruleFailure{err: goerr.Wrap(createErr, "create job run log",
			goerr.V("run_id", runID))})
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

	if actErr != nil {
		sum.outcome = outcomeFailed
		f := ruleFailure{err: actErr, permanent: slacksvc.IsPermanentPostError(actErr)}
		if recErr := r.deps.Repo.JobRun().RecordRuleFailure(ctx, key, lastRunAt, runID, traceID, logRec.Error, r.failureAfter(retry, f)); recErr != nil {
			return goerr.Wrap(actErr, "rule job failed (and record-run also failed)",
				goerr.V("record_run_error", recErr.Error()))
		}
		return actErr
	}
	if recErr := r.deps.Repo.JobRun().RecordRun(ctx, key, status, lastRunAt, runID, traceID, logRec.Error); recErr != nil {
		sum.outcome = outcomeFailed
		return goerr.Wrap(recErr, "record successful rule run")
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
func (r *JobRunner) recordRuleFailure(ctx context.Context, key model.JobRunKey, prevLastRunAt time.Time, retry ruleRetry, f ruleFailure) error {
	if recErr := r.deps.Repo.JobRun().RecordRuleFailure(ctx, key, prevLastRunAt, "", "", f.err.Error(), r.failureAfter(retry, f)); recErr != nil {
		return goerr.Wrap(f.err, "rule job failed before running (and record-run also failed)",
			goerr.V("record_run_error", recErr.Error()))
	}
	return f.err
}

// failureAfter is the pair's retry state once f is added to it: one more
// failed attempt, stopped when the failure is permanent or the streak reaches
// ruleRetryLimit. It is stored in the same write as the FAILED outcome, while
// this run still holds the lease (JobRunRepository.RecordRuleFailure).
func (r *JobRunner) failureAfter(retry ruleRetry, f ruleFailure) model.JobRunFailure {
	streak := retry.streak + 1
	return model.JobRunFailure{
		Streak:  streak,
		At:      r.clock(),
		Stopped: f.permanent || streak >= ruleRetryLimit,
	}
}
