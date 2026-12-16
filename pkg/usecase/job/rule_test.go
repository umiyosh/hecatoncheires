package job_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gollem-dev/gollem"
	"github.com/gollem-dev/gollem/mock"
	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/gt"
	"github.com/robfig/cron/v3"
	goslack "github.com/slack-go/slack"

	"github.com/m-mizutani/hecatoncheires/pkg/adapter/policy"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	jobagent "github.com/m-mizutani/hecatoncheires/pkg/usecase/agent/job"
	"github.com/m-mizutani/hecatoncheires/pkg/usecase/job"
	"github.com/m-mizutani/hecatoncheires/pkg/utils/async"
)

// ruleText deliberately looks like a template: a rule Job must post it as
// written, never render it.
const ruleText = "Please read the incident guideline: https://example.com/guide {{.Case.Title}}"

func ruleJob(cond model.JobConditionEvaluator) *model.Job {
	return &model.Job{
		ID: "guideline",
		Events: model.JobEvents{
			Scheduled: &model.ScheduledEventConfig{Every: time.Minute},
		},
		Condition: cond,
		Actions:   []model.JobAction{{Type: model.JobActionSlackPost, Text: ruleText}},
	}
}

// countingLLM records every session it is asked for and refuses it, so a test
// can assert a rule run never reached the model.
func countingLLM() *mock.LLMClientMock {
	return &mock.LLMClientMock{
		NewSessionFunc: func(_ context.Context, _ ...gollem.SessionOption) (gollem.Session, error) {
			return nil, errors.New("a rule job must not open an LLM session")
		},
	}
}

// ruleFixture is a runner over one Case with a recording poster, a separate
// recording operational notifier, a counting LLM, a recording executor and a
// settable clock.
type ruleFixture struct {
	repo     interfaces.Repository
	c        *model.Case
	registry *model.WorkspaceRegistry
	poster   *fakeNotifier
	notifier *fakeNotifier
	llm      *mock.LLMClientMock
	exec     *recordingExecutor
	runner   *job.JobRunner

	mu  sync.Mutex
	now time.Time
}

func (f *ruleFixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *ruleFixture) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func newRuleFixture(t *testing.T, j *model.Job, threadTS string) *ruleFixture {
	t.Helper()
	repo, c := setupCaseWithSlack(t, "ws", "C-INC", threadTS)
	registry := model.NewWorkspaceRegistry()
	registry.Register(&model.WorkspaceEntry{Workspace: model.Workspace{ID: "ws"}, Jobs: []*model.Job{j}})
	f := &ruleFixture{
		repo:     repo,
		c:        c,
		registry: registry,
		poster:   &fakeNotifier{rootTS: "posted-ts"},
		notifier: &fakeNotifier{},
		llm:      countingLLM(),
		exec:     &recordingExecutor{},
		now:      time.Now().UTC().Truncate(time.Second),
	}
	f.runner = job.NewJobRunner(job.RunnerDeps{
		Repo:          repo,
		Registry:      registry,
		LLMClient:     f.llm,
		Executors:     map[model.JobStrategy]jobagent.JobExecutor{model.JobStrategySimple: f.exec},
		SlackNotifier: f.notifier,
		RulePoster:    f.poster,
		Clock:         f.clock,
	})
	return f
}

// event is the scheduled trigger a sweep would raise now: it carries the run
// record as stored, the way the scanner reads it.
func (f *ruleFixture) event() job.Event {
	ev := job.Event{
		Domain:      model.JobEventDomainScheduled,
		WorkspaceID: "ws",
		CaseID:      f.c.ID,
		Timestamp:   f.clock(),
		ActorUserID: model.SystemActorID,
		JobID:       "guideline",
	}
	if run, err := f.repo.JobRun().Get(context.Background(), f.key()); err == nil {
		ev.LastRunAt, ev.RunCount = run.LastRunAt, run.RunCount
		ev.LastFailedAt, ev.Stopped = run.LastFailedAt, run.Stopped
	}
	return ev
}

// manualEvent is a run an operator started by hand.
func (f *ruleFixture) manualEvent() job.Event {
	return job.Event{
		Domain:      model.JobEventDomainManual,
		WorkspaceID: "ws",
		CaseID:      f.c.ID,
		Timestamp:   f.clock(),
		ActorUserID: "U-OPERATOR",
		JobID:       "guideline",
	}
}

func (f *ruleFixture) setPostErr(err error) {
	f.poster.mu.Lock()
	defer f.poster.mu.Unlock()
	f.poster.rootErr = err
}

func (f *ruleFixture) setNow(at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = at
}

func (f *ruleFixture) run(t *testing.T) *model.JobRun {
	t.Helper()
	run, err := f.repo.JobRun().Get(context.Background(), f.key())
	gt.NoError(t, err).Required()
	return run
}

func (f *ruleFixture) key() model.JobRunKey {
	return model.JobRunKey{WorkspaceID: "ws", CaseID: f.c.ID, JobID: "guideline"}
}

// assertNoAgent checks that nothing of the agent path ran: no LLM session, no
// executor call, and no operational marker.
func (f *ruleFixture) assertNoAgent(t *testing.T) {
	t.Helper()
	gt.Array(t, f.llm.NewSessionCalls()).Length(0)
	gt.Number(t, f.exec.calls.Load()).Equal(int32(0))
	gt.Array(t, f.notifier.snapshot()).Length(0)
}

func TestRuleJob_PostsTheTextVerbatim(t *testing.T) {
	ctx := context.Background()
	j := ruleJob(nil)
	f := newRuleFixture(t, j, "")

	gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()

	calls := f.poster.snapshot()
	gt.Array(t, calls).Length(1).Required()
	gt.String(t, calls[0].method).Equal("root")
	gt.String(t, calls[0].channelID).Equal("C-INC")
	gt.String(t, calls[0].text).Equal(ruleText)
	f.assertNoAgent(t)

	run, err := f.repo.JobRun().Get(ctx, f.key())
	gt.NoError(t, err).Required()
	gt.Value(t, run.LastStatus).Equal(model.JobRunStatusSuccess)
	gt.Bool(t, run.LastRunAt.Equal(f.clock())).True()
	gt.String(t, run.LastError).Equal("")
	gt.Bool(t, run.LeaseUntil.IsZero()).True()
	gt.Number(t, run.RunCount).Equal(1)

	logs, err := f.repo.JobRunLog().List(ctx, f.key(), 10)
	gt.NoError(t, err).Required()
	gt.Array(t, logs).Length(1).Required()
	gt.Value(t, logs[0].Stage).Equal(model.JobRunStageSuccess)
	gt.String(t, logs[0].ExecutorKind).Equal(model.ExecutorKindRule)
	gt.String(t, logs[0].RunID).Equal(run.LastRunID)
	gt.String(t, logs[0].EventType).Equal(string(model.JobEventDomainScheduled))
	gt.String(t, logs[0].SystemPrompt).Equal("")
}

func TestRuleJob_ThreadModePostsIntoTheThread(t *testing.T) {
	ctx := context.Background()
	j := ruleJob(nil)
	f := newRuleFixture(t, j, "1700000000.000100")

	gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()

	calls := f.poster.snapshot()
	gt.Array(t, calls).Length(1).Required()
	gt.String(t, calls[0].method).Equal("reply")
	gt.String(t, calls[0].channelID).Equal("C-INC")
	gt.String(t, calls[0].threadTS).Equal("1700000000.000100")
	gt.String(t, calls[0].text).Equal(ruleText)
	f.assertNoAgent(t)
}

func TestRuleJob_ConditionExcludesThePair(t *testing.T) {
	ctx := context.Background()
	cond := &recordingCondition{run: false}
	j := ruleJob(cond)
	f := newRuleFixture(t, j, "")

	gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()

	gt.Array(t, cond.seen()).Length(1)
	gt.Array(t, f.poster.snapshot()).Length(0)
	f.assertNoAgent(t)
	_, err := f.repo.JobRun().Get(ctx, f.key())
	gt.Error(t, err).Is(interfaces.ErrJobRunNotFound)
}

func TestRuleJob_NeverCallsTheLLM(t *testing.T) {
	ctx := context.Background()
	j := ruleJob(&recordingCondition{run: true})
	f := newRuleFixture(t, j, "")

	for range 3 {
		gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()
		f.advance(time.Minute)
	}

	gt.Array(t, f.poster.snapshot()).Length(3)
	f.assertNoAgent(t)
}

// TestRuleJob_SlackFailureIsRetriedOnTheNextTick drives the scheduled path end
// to end with the condition the "N minutes after filing" Jobs use: a failed
// post is recorded as FAILED without advancing LastRunAt, so the next sweep
// still sees "never ran" and posts again; once it succeeds, the Job stops.
func TestRuleJob_SlackFailureIsRetriedOnTheNextTick(t *testing.T) {
	ctx := context.Background()
	j := ruleJob(oncePolicy(t))
	f := newRuleFixture(t, j, "")
	uc := job.NewUseCase(f.registry, f.runner)
	scanner := job.NewScheduledScanner(job.ScannerDeps{Repo: f.repo, Registry: f.registry, Publisher: uc})

	// Tick 1: Slack refuses the post.
	f.poster.mu.Lock()
	f.poster.rootErr = errors.New("slack: internal_error")
	f.poster.mu.Unlock()
	gt.NoError(t, scanner.Scan(ctx)).Required()
	async.Wait()

	gt.Array(t, f.poster.snapshot()).Length(1)
	run, err := f.repo.JobRun().Get(ctx, f.key())
	gt.NoError(t, err).Required()
	gt.Value(t, run.LastStatus).Equal(model.JobRunStatusFailed)
	gt.Bool(t, run.LastRunAt.IsZero()).True()
	gt.Number(t, run.RunCount).Equal(0)
	gt.String(t, run.LastError).Contains("internal_error")
	gt.Number(t, run.FailureStreak).Equal(1)
	gt.Bool(t, run.Stopped).False()
	failedRunID := run.LastRunID

	logs, err := f.repo.JobRunLog().List(ctx, f.key(), 10)
	gt.NoError(t, err).Required()
	gt.Array(t, logs).Length(1).Required()
	gt.Value(t, logs[0].Stage).Equal(model.JobRunStageFailed)
	gt.String(t, logs[0].Error).Contains("internal_error")
	gt.String(t, logs[0].RunID).Equal(failedRunID)
	events, err := f.repo.JobRunEvent().List(ctx, f.key(), failedRunID)
	gt.NoError(t, err).Required()
	gt.Array(t, events).Length(1).Required()
	gt.Value(t, events[0].Kind).Equal(model.JobRunEventKindRunError)

	// Tick 2: Slack accepts it.
	f.poster.mu.Lock()
	f.poster.rootErr = nil
	f.poster.mu.Unlock()
	f.advance(time.Minute)
	gt.NoError(t, scanner.Scan(ctx)).Required()
	async.Wait()

	calls := f.poster.snapshot()
	gt.Array(t, calls).Length(2).Required()
	gt.String(t, calls[1].text).Equal(ruleText)
	run, err = f.repo.JobRun().Get(ctx, f.key())
	gt.NoError(t, err).Required()
	gt.Value(t, run.LastStatus).Equal(model.JobRunStatusSuccess)
	gt.Bool(t, run.LastRunAt.Equal(f.clock())).True()
	gt.Number(t, run.RunCount).Equal(1)
	gt.Number(t, run.FailureStreak).Equal(0)
	gt.Bool(t, run.LastFailedAt.IsZero()).True()

	// Tick 3: it ran, so the condition keeps it from posting again.
	f.advance(time.Minute)
	gt.NoError(t, scanner.Scan(ctx)).Required()
	async.Wait()
	gt.Array(t, f.poster.snapshot()).Length(2)
	f.assertNoAgent(t)
}

// A failure after an earlier success keeps the earlier LastRunAt.
func TestRuleJob_FailureKeepsThePreviousLastRunAt(t *testing.T) {
	ctx := context.Background()
	j := ruleJob(nil)
	f := newRuleFixture(t, j, "")

	gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()
	firstAt := f.clock()

	f.advance(time.Hour)
	f.poster.mu.Lock()
	f.poster.rootErr = errors.New("slack: ratelimited")
	f.poster.mu.Unlock()
	gt.Value(t, f.runner.Run(ctx, j, f.event())).NotNil()

	run, err := f.repo.JobRun().Get(ctx, f.key())
	gt.NoError(t, err).Required()
	gt.Value(t, run.LastStatus).Equal(model.JobRunStatusFailed)
	gt.Bool(t, run.LastRunAt.Equal(firstAt)).True()
	gt.Number(t, run.RunCount).Equal(1)
}

func TestRuleJob_WithoutAPosterFailsWithoutAdvancing(t *testing.T) {
	ctx := context.Background()
	j := ruleJob(nil)
	f := newRuleFixture(t, j, "")
	runner := job.NewJobRunner(job.RunnerDeps{
		Repo: f.repo, Registry: f.registry, LLMClient: f.llm,
		Executors: map[model.JobStrategy]jobagent.JobExecutor{model.JobStrategySimple: f.exec},
		Clock:     f.clock,
	})

	gt.Value(t, runner.Run(ctx, j, f.event())).NotNil()

	run, err := f.repo.JobRun().Get(ctx, f.key())
	gt.NoError(t, err).Required()
	gt.Value(t, run.LastStatus).Equal(model.JobRunStatusFailed)
	gt.Bool(t, run.LastRunAt.IsZero()).True()
	gt.Number(t, run.RunCount).Equal(0)
	gt.String(t, run.LastError).Contains("no slack poster")
	// Nothing a retry can do supplies a poster: the pair is stopped at once.
	gt.Bool(t, run.Stopped).True()
	gt.Number(t, run.FailureStreak).Equal(1)
	f.assertNoAgent(t)
}

// The deployment-wide slot limit bounds agent runs; a rule run is not held
// back by it even when every slot is taken.
func TestRuleJob_IsNotHeldBackByTheConcurrencyLimit(t *testing.T) {
	ctx := context.Background()
	j := ruleJob(nil)
	f := newRuleFixture(t, j, "")
	// A gate of one over the fixture's repository, with its only slot taken.
	limiter, err := job.NewConcurrencyLimiter(job.ConcurrencyLimiterDeps{
		Repo:          f.repo.JobSlot(),
		Limit:         1,
		TTL:           30 * time.Second,
		RenewInterval: 10 * time.Second,
		MaxHold:       time.Hour,
	})
	gt.NoError(t, err).Required()
	hold, err := job.AcquireSlotForTest(ctx, limiter, model.JobRunKey{WorkspaceID: "ws", CaseID: 999, JobID: "agent"})
	gt.NoError(t, err).Required()
	gt.Value(t, hold).NotNil().Required()
	defer job.ReleaseSlotForTest(ctx, hold)

	runner := job.NewJobRunner(job.RunnerDeps{
		Repo: f.repo, Registry: f.registry, LLMClient: f.llm,
		Executors:   map[model.JobStrategy]jobagent.JobExecutor{model.JobStrategySimple: f.exec},
		RulePoster:  f.poster,
		SlotLimiter: limiter,
		Clock:       f.clock,
	})

	gt.NoError(t, runner.Run(ctx, j, f.event())).Required()

	gt.Array(t, f.poster.snapshot()).Length(1)
	run, err := f.repo.JobRun().Get(ctx, f.key())
	gt.NoError(t, err).Required()
	gt.Value(t, run.LastStatus).Equal(model.JobRunStatusSuccess)
}

// slackErr is a Slack API refusal as the Slack client returns it: wrapped,
// with the response in the chain.
func slackErr(code string) error {
	return goerr.Wrap(goslack.SlackErrorResponse{Err: code}, "failed to post Slack message")
}

// oncePolicy is the "has not run on this Case yet" condition the one-time
// Jobs use.
func oncePolicy(t *testing.T) model.JobConditionEvaluator {
	t.Helper()
	path := filepath.Join(t.TempDir(), "once.rego")
	gt.NoError(t, os.WriteFile(path, []byte(`package job

default run := false

run if {
	input.job.seconds_since_last_run == -1
}
`), 0o600)).Required()
	pc, err := policy.New([]string{path})
	gt.NoError(t, err).Required()
	return pc
}

// Several triggers for the same pair — sweeps on two instances reading the
// same run record, a created event delivered twice — run at once and post the
// text once.
func TestRuleJob_DuplicateTriggersPostOnce(t *testing.T) {
	ctx := context.Background()
	j := ruleJob(oncePolicy(t))
	f := newRuleFixture(t, j, "")
	ev := f.event()
	created := job.Event{
		Domain: model.JobEventDomainCase, CaseLifecycle: model.CaseLifecycleCreated,
		WorkspaceID: "ws", CaseID: f.c.ID, Timestamp: f.clock(), JobID: "guideline",
	}

	var wg sync.WaitGroup
	for i := range 6 {
		trigger := ev
		if i%2 == 1 {
			trigger = created
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			gt.NoError(t, f.runner.Run(ctx, j, trigger))
		}()
	}
	wg.Wait()

	gt.Array(t, f.poster.snapshot()).Length(1)
	gt.Number(t, f.run(t).RunCount).Equal(1)

	// Triggers raised from the same stale reading after the run finished are
	// dropped too.
	gt.NoError(t, f.runner.Run(ctx, j, ev)).Required()
	gt.NoError(t, f.runner.Run(ctx, j, created)).Required()
	gt.Array(t, f.poster.snapshot()).Length(1)
}

// A post Slack refuses for good stops the pair after one attempt.
func TestRuleJob_PermanentPostFailureStopsThePair(t *testing.T) {
	for _, code := range []string{"not_in_channel", "is_archived", "channel_not_found", "missing_scope", "invalid_auth"} {
		t.Run(code, func(t *testing.T) {
			ctx := context.Background()
			j := ruleJob(nil)
			f := newRuleFixture(t, j, "")
			f.setPostErr(slackErr(code))

			gt.Value(t, f.runner.Run(ctx, j, f.event())).NotNil()
			run := f.run(t)
			gt.Value(t, run.LastStatus).Equal(model.JobRunStatusFailed)
			gt.Bool(t, run.Stopped).True()
			gt.Number(t, run.FailureStreak).Equal(1)
			gt.Bool(t, run.LastFailedAt.Equal(f.clock())).True()
			gt.Bool(t, run.LastRunAt.IsZero()).True()

			// Later triggers are skipped without a post and without a record.
			for range 3 {
				f.advance(time.Minute)
				gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()
			}
			gt.Array(t, f.poster.snapshot()).Length(1)
			logs, err := f.repo.JobRunLog().List(ctx, f.key(), 10)
			gt.NoError(t, err).Required()
			gt.Array(t, logs).Length(1)
			gt.Bool(t, f.run(t).LastFailedAt.Equal(f.clock().Add(-3*time.Minute))).True()
		})
	}
}

// A Case with no Slack channel cannot be posted to by retrying either.
func TestRuleJob_CaseWithoutAChannelStopsThePair(t *testing.T) {
	ctx := context.Background()
	j := ruleJob(nil)
	f := newRuleFixture(t, j, "")
	f.c.SlackChannelID = ""
	_, err := f.repo.Case().Update(ctx, "ws", f.c)
	gt.NoError(t, err).Required()

	gt.Value(t, f.runner.Run(ctx, j, f.event())).NotNil()
	run := f.run(t)
	gt.String(t, run.LastError).Contains("no slack channel")
	gt.Bool(t, run.Stopped).True()

	f.advance(time.Minute)
	gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()
	gt.Array(t, f.poster.snapshot()).Length(0)
	gt.Number(t, f.run(t).FailureStreak).Equal(1)
}

// A transient failure is retried on the next trigger, up to three attempts in a
// row; then the pair stops. An `every` Job has no later window, so it stays
// stopped however much time passes, until someone runs it by hand.
func TestRuleJob_RepeatedTransientFailuresStopAfterThree(t *testing.T) {
	ctx := context.Background()
	j := ruleJob(nil)
	f := newRuleFixture(t, j, "")
	f.setPostErr(slackErr("internal_error"))

	for i := range 3 {
		gt.Value(t, f.runner.Run(ctx, j, f.event())).NotNil()
		run := f.run(t)
		gt.Number(t, run.FailureStreak).Equal(int64(i + 1))
		gt.Value(t, run.Stopped).Equal(i == 2)
		f.advance(time.Minute)
	}
	gt.Array(t, f.poster.snapshot()).Length(3)

	f.advance(24 * time.Hour)
	gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()
	gt.Array(t, f.poster.snapshot()).Length(3)

	// A manual run is attempted regardless, and its success clears the stop.
	f.setPostErr(nil)
	gt.NoError(t, f.runner.Run(ctx, j, f.manualEvent())).Required()
	gt.Array(t, f.poster.snapshot()).Length(4)
	run := f.run(t)
	gt.Value(t, run.LastStatus).Equal(model.JobRunStatusSuccess)
	gt.Bool(t, run.Stopped).False()
	gt.Number(t, run.FailureStreak).Equal(0)
	gt.Number(t, run.RunCount).Equal(1)
}

// A success in the middle of a streak resets it, so only failures in a row
// count toward the limit.
func TestRuleJob_SuccessResetsTheFailureStreak(t *testing.T) {
	ctx := context.Background()
	j := ruleJob(nil)
	f := newRuleFixture(t, j, "")

	for _, step := range []bool{false, false, true, false, false} {
		if step {
			f.setPostErr(nil)
			gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()
		} else {
			f.setPostErr(slackErr("internal_error"))
			gt.Value(t, f.runner.Run(ctx, j, f.event())).NotNil()
		}
		f.advance(time.Minute)
	}

	run := f.run(t)
	gt.Number(t, run.FailureStreak).Equal(2)
	gt.Bool(t, run.Stopped).False()
	gt.Array(t, f.poster.snapshot()).Length(5)
}

// A Job on a cron schedule stops only for the current window: once the
// schedule fires again, the streak starts over.
func TestRuleJob_CronJobRetriesAgainInTheNextWindow(t *testing.T) {
	ctx := context.Background()
	daily, err := cron.ParseStandard("0 0 * * *")
	gt.NoError(t, err).Required()
	j := ruleJob(nil)
	j.Events.Scheduled = &model.ScheduledEventConfig{Cron: daily, CronExpr: "0 0 * * *"}
	f := newRuleFixture(t, j, "")
	f.setNow(time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC))
	f.setPostErr(slackErr("internal_error"))

	for range 3 {
		gt.Value(t, f.runner.Run(ctx, j, f.event())).NotNil()
		f.advance(time.Minute)
	}
	gt.Bool(t, f.run(t).Stopped).True()

	// Later the same day: still stopped.
	f.setNow(time.Date(2026, 12, 14, 23, 59, 0, 0, time.UTC))
	gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()
	gt.Array(t, f.poster.snapshot()).Length(3)

	// The next day's window: attempted again, and the failure starts a new
	// streak of one instead of adding to the stopped one.
	f.setNow(time.Date(2026, 12, 15, 0, 1, 0, 0, time.UTC))
	gt.Value(t, f.runner.Run(ctx, j, f.event())).NotNil()
	gt.Array(t, f.poster.snapshot()).Length(4)
	run := f.run(t)
	gt.Number(t, run.FailureStreak).Equal(1)
	gt.Bool(t, run.Stopped).False()

	f.setPostErr(nil)
	f.advance(time.Minute)
	gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()
	gt.Array(t, f.poster.snapshot()).Length(5)
	gt.Number(t, f.run(t).FailureStreak).Equal(0)
}

// countingCaseRepo counts Case reads.
type countingCaseRepo struct {
	interfaces.CaseRepository
	gets *atomic.Int32
}

func (r countingCaseRepo) Get(ctx context.Context, workspaceID string, id int64) (*model.Case, error) {
	r.gets.Add(1)
	return r.CaseRepository.Get(ctx, workspaceID, id)
}

type caseCountingRepo struct {
	interfaces.Repository
	gets atomic.Int32
}

func (r *caseCountingRepo) Case() interfaces.CaseRepository {
	return countingCaseRepo{CaseRepository: r.Repository.Case(), gets: &r.gets}
}

// The Case the condition was judged on is the one posted to: a run reads it
// once, not once for the condition and again for the post.
func TestRuleJob_ReadsTheCaseOnce(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		cond model.JobConditionEvaluator
	}{
		{"with a condition", &recordingCondition{run: true}},
		{"without a condition", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := ruleJob(tc.cond)
			f := newRuleFixture(t, j, "")
			repo := &caseCountingRepo{Repository: f.repo}
			runner := job.NewJobRunner(job.RunnerDeps{
				Repo: repo, Registry: f.registry, LLMClient: f.llm,
				Executors:  map[model.JobStrategy]jobagent.JobExecutor{model.JobStrategySimple: f.exec},
				RulePoster: f.poster,
				Clock:      f.clock,
			})

			gt.NoError(t, runner.Run(ctx, j, f.event())).Required()
			gt.Array(t, f.poster.snapshot()).Length(1)
			gt.Number(t, repo.gets.Load()).Equal(int32(1))
		})
	}
}

// storageCountingRepo counts the reads and writes a run makes before it can
// post: the Case read, and the lease and run-record calls.
type storageCountingRepo struct {
	interfaces.Repository
	caseGets atomic.Int32
	jobRuns  atomic.Int32
}

func (r *storageCountingRepo) Case() interfaces.CaseRepository {
	return countingCaseRepo{CaseRepository: r.Repository.Case(), gets: &r.caseGets}
}

func (r *storageCountingRepo) JobRun() interfaces.JobRunRepository {
	return countingJobRunRepo{JobRunRepository: r.Repository.JobRun(), calls: &r.jobRuns}
}

type countingJobRunRepo struct {
	interfaces.JobRunRepository
	calls *atomic.Int32
}

func (r countingJobRunRepo) Get(ctx context.Context, key model.JobRunKey) (*model.JobRun, error) {
	r.calls.Add(1)
	return r.JobRunRepository.Get(ctx, key)
}

func (r countingJobRunRepo) TryAcquireLease(ctx context.Context, key model.JobRunKey, now time.Time, d time.Duration) (bool, error) {
	r.calls.Add(1)
	return r.JobRunRepository.TryAcquireLease(ctx, key, now, d)
}

func (r countingJobRunRepo) ReleaseLease(ctx context.Context, key model.JobRunKey) error {
	r.calls.Add(1)
	return r.JobRunRepository.ReleaseLease(ctx, key)
}

// A scheduled trigger for a stopped pair is dropped on the record the sweep
// read: no Case read, no lease, no run-record read, nothing written. Without
// this a stopped pair cost four storage calls on every tick.
func TestRuleJob_AStoppedPairCostsNoStorageCalls(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		cond model.JobConditionEvaluator
	}{
		{"with a condition", &recordingCondition{run: true}},
		{"without a condition", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := ruleJob(tc.cond)
			f := newRuleFixture(t, j, "")
			f.setPostErr(slackErr("not_in_channel"))
			gt.Value(t, f.runner.Run(ctx, j, f.event())).NotNil()
			gt.Bool(t, f.run(t).Stopped).True()

			repo := &storageCountingRepo{Repository: f.repo}
			runner := job.NewJobRunner(job.RunnerDeps{
				Repo: repo, Registry: f.registry, LLMClient: f.llm,
				Executors:  map[model.JobStrategy]jobagent.JobExecutor{model.JobStrategySimple: f.exec},
				RulePoster: f.poster,
				Clock:      f.clock,
			})
			f.advance(time.Minute)
			ev := f.event()
			gt.NoError(t, runner.Run(ctx, j, ev)).Required()

			gt.Number(t, repo.caseGets.Load()).Equal(int32(0))
			gt.Number(t, repo.jobRuns.Load()).Equal(int32(0))
			gt.Array(t, f.poster.snapshot()).Length(1)
			// A manual run is not dropped this way: it is how a stop is lifted.
			f.setPostErr(nil)
			gt.NoError(t, runner.Run(ctx, j, f.manualEvent())).Required()
			gt.Array(t, f.poster.snapshot()).Length(2)
			gt.Bool(t, f.run(t).Stopped).False()
		})
	}
}

// judgedOnceCondition allows the pair the first time it is asked, calling race
// while it does, and fails every judgement after that.
type judgedOnceCondition struct {
	race  func()
	asked atomic.Int32
}

func (c *judgedOnceCondition) Query(_ context.Context, _ string, _, out any) error {
	if c.asked.Add(1) > 1 {
		return errors.New("the condition was judged again")
	}
	c.race()
	res, ok := out.(*model.JobConditionResult)
	if !ok {
		return errors.New("unexpected result type")
	}
	res.Run = true
	return nil
}

// breakableCaseRepo counts Case reads and fails them once broken is set.
type breakableCaseRepo struct {
	interfaces.CaseRepository
	gets   *atomic.Int32
	broken *atomic.Bool
}

func (r breakableCaseRepo) Get(ctx context.Context, workspaceID string, id int64) (*model.Case, error) {
	r.gets.Add(1)
	if r.broken.Load() {
		return nil, errors.New("case read failed")
	}
	return r.CaseRepository.Get(ctx, workspaceID, id)
}

type caseBreakingRepo struct {
	interfaces.Repository
	gets   atomic.Int32
	broken atomic.Bool
}

func (r *caseBreakingRepo) Case() interfaces.CaseRepository {
	return breakableCaseRepo{CaseRepository: r.Repository.Case(), gets: &r.gets, broken: &r.broken}
}

// A lifecycle trigger is judged before its lease. If the pair ran and then
// stopped in between, the record read under the lease no longer matches the
// one the trigger was judged on. The stop settles it there: the condition is
// not judged again and the Case is not read again, so neither can fail a
// trigger that has nothing left to do.
func TestRuleJob_AStoppedPairIsDroppedBeforeItsConditionIsJudgedAgain(t *testing.T) {
	ctx := context.Background()
	cond := &judgedOnceCondition{}
	j := ruleJob(cond)
	j.Events = model.JobEvents{
		Case: &model.CaseEventConfig{On: []model.CaseLifecycle{model.CaseLifecycleCreated}},
	}
	f := newRuleFixture(t, j, "")
	repo := &caseBreakingRepo{Repository: f.repo}
	runner := job.NewJobRunner(job.RunnerDeps{
		Repo: repo, Registry: f.registry, LLMClient: f.llm,
		Executors:  map[model.JobStrategy]jobagent.JobExecutor{model.JobStrategySimple: f.exec},
		RulePoster: f.poster,
		Clock:      f.clock,
	})

	// While this trigger is being judged, another instance runs the pair: its
	// post succeeds, then the next one is refused for good and stops the pair.
	ranAt := f.clock()
	cond.race = func() {
		gt.NoError(t, f.repo.JobRun().RecordRun(ctx, f.key(), model.JobRunStatusSuccess, ranAt, "run-1", "trace-1", "")).Required()
		gt.NoError(t, f.repo.JobRun().RecordRuleFailure(ctx, f.key(), ranAt, "run-2", "trace-2", "not_in_channel",
			model.JobRunFailure{Streak: 1, At: ranAt, Stopped: true})).Required()
		repo.broken.Store(true)
	}

	logCtx, out := jsonLogContext(ctx)
	gt.NoError(t, runner.Run(logCtx, j, job.Event{
		Domain:        model.JobEventDomainCase,
		WorkspaceID:   "ws",
		CaseID:        f.c.ID,
		Timestamp:     f.clock(),
		CaseLifecycle: model.CaseLifecycleCreated,
	})).Required()

	rec := requireRunSummary(t, out)
	gt.String(t, logString(t, rec, "outcome")).Equal(job.OutcomeSkippedStoppedForTest)
	// Judged once, before the lease, on one Case read; nothing after it.
	gt.Number(t, cond.asked.Load()).Equal(int32(1))
	gt.Number(t, repo.gets.Load()).Equal(int32(1))
	gt.Array(t, f.poster.snapshot()).Length(0)
	f.assertNoAgent(t)

	// The record is as the other instance left it.
	run := f.run(t)
	gt.Number(t, run.RunCount).Equal(int64(1))
	gt.Bool(t, run.LastRunAt.Equal(ranAt)).True()
	gt.String(t, run.LastRunID).Equal("run-2")
	gt.Number(t, run.FailureStreak).Equal(int64(1))
	gt.Bool(t, run.Stopped).True()

	// A manual run is how a stop is lifted, so it is not dropped.
	repo.broken.Store(false)
	gt.NoError(t, runner.Run(ctx, j, f.manualEvent())).Required()
	gt.Array(t, f.poster.snapshot()).Length(1)
	gt.Bool(t, f.run(t).Stopped).False()
}

// A lifecycle trigger for a pair that is already stopped ends as stopped, not
// as a run.
func TestRuleJob_ACaseEventOnAStoppedPairIsSkipped(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		cond model.JobConditionEvaluator
	}{
		{"with a condition", &recordingCondition{run: true}},
		{"without a condition", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := ruleJob(tc.cond)
			j.Events = model.JobEvents{
				Case: &model.CaseEventConfig{On: []model.CaseLifecycle{model.CaseLifecycleCreated}},
			}
			f := newRuleFixture(t, j, "")
			ev := job.Event{
				Domain:        model.JobEventDomainCase,
				WorkspaceID:   "ws",
				CaseID:        f.c.ID,
				Timestamp:     f.clock(),
				CaseLifecycle: model.CaseLifecycleCreated,
			}

			// The pair ran once, then a later post was refused for good.
			gt.NoError(t, f.runner.Run(ctx, j, ev)).Required()
			f.setPostErr(slackErr("not_in_channel"))
			gt.Value(t, f.runner.Run(ctx, j, ev)).NotNil()
			before := f.run(t)
			gt.Number(t, before.RunCount).Equal(int64(1))
			gt.Bool(t, before.Stopped).True()
			gt.Array(t, f.poster.snapshot()).Length(2)

			f.advance(time.Minute)
			logCtx, out := jsonLogContext(ctx)
			gt.NoError(t, f.runner.Run(logCtx, j, ev)).Required()

			rec := requireRunSummary(t, out)
			gt.String(t, logString(t, rec, "outcome")).Equal(job.OutcomeSkippedStoppedForTest)
			gt.Array(t, f.poster.snapshot()).Length(2)
			after := f.run(t)
			gt.Number(t, after.FailureStreak).Equal(before.FailureStreak)
			gt.String(t, after.LastRunID).Equal(before.LastRunID)
			gt.Bool(t, after.Stopped).True()
		})
	}
}

// How long a stop lasts for a cron Job is read off the schedule in UTC, whatever
// zone the failure time carries. A daily schedule read in the zone of a clock
// nine hours ahead would hold the stop until that zone's next midnight.
func TestRuleJob_CronWindowDoesNotFollowTheZoneOfTheFailureTime(t *testing.T) {
	ctx := context.Background()
	daily, err := cron.ParseStandard("0 0 * * *")
	gt.NoError(t, err).Required()
	j := ruleJob(nil)
	j.Events.Scheduled = &model.ScheduledEventConfig{Cron: daily, CronExpr: "0 0 * * *"}
	f := newRuleFixture(t, j, "")
	ahead := time.FixedZone("UTC+9", 9*60*60)

	// 2026-12-13T23:30Z, told by a clock nine hours ahead.
	f.setNow(time.Date(2026, 12, 14, 8, 30, 0, 0, ahead))
	f.setPostErr(slackErr("not_in_channel"))
	gt.Value(t, f.runner.Run(ctx, j, f.event())).NotNil()
	gt.Bool(t, f.run(t).Stopped).True()
	gt.Array(t, f.poster.snapshot()).Length(1)

	// 23:55Z the same day: the schedule has not fired since, so still stopped.
	f.setNow(time.Date(2026, 12, 14, 8, 55, 0, 0, ahead))
	gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()
	gt.Array(t, f.poster.snapshot()).Length(1)

	// 00:05Z the next day: it fired at 00:00Z, and the pair is attempted again.
	f.setNow(time.Date(2026, 12, 14, 9, 5, 0, 0, ahead))
	f.setPostErr(nil)
	gt.NoError(t, f.runner.Run(ctx, j, f.event())).Required()
	gt.Array(t, f.poster.snapshot()).Length(2)
	run := f.run(t)
	gt.Bool(t, run.Stopped).False()
	gt.Number(t, run.FailureStreak).Equal(int64(0))
}

// failureWriteProbe checks, at the moment a rule failure is stored, that the
// failing run still holds the lease, and then lets a manual run succeed right
// after the write, as an operator could the instant the lease is free.
type failureWriteProbe struct {
	interfaces.JobRunRepository
	t          *testing.T
	at         time.Time
	afterWrite func()
	writes     atomic.Int32
}

func (p *failureWriteProbe) RecordRuleFailure(ctx context.Context, key model.JobRunKey, lastRunAt time.Time, runID, traceID, errMsg string, failure model.JobRunFailure) error {
	acquired, err := p.TryAcquireLease(ctx, key, p.at, time.Minute)
	gt.NoError(p.t, err).Required()
	gt.Bool(p.t, acquired).False()
	if err := p.JobRunRepository.RecordRuleFailure(ctx, key, lastRunAt, runID, traceID, errMsg, failure); err != nil {
		return err
	}
	p.writes.Add(1)
	p.afterWrite()
	return nil
}

func (p *failureWriteProbe) RecordRun(ctx context.Context, key model.JobRunKey, status model.JobRunStatus, lastRunAt time.Time, runID, traceID, errMsg string) error {
	gt.Value(p.t, status).NotEqual(model.JobRunStatusFailed)
	return p.JobRunRepository.RecordRun(ctx, key, status, lastRunAt, runID, traceID, errMsg)
}

type probedRepo struct {
	interfaces.Repository
	jobRun interfaces.JobRunRepository
}

func (r *probedRepo) JobRun() interfaces.JobRunRepository { return r.jobRun }

// A failed attempt stores its outcome and the retry state in the write that
// releases the lease. A manual run that succeeds the moment the lease is free
// therefore has the last word: the stop it lifted is not written back over it.
func TestRuleJob_AFailureIsStoredBeforeTheLeaseIsFreed(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		prep func(f *ruleFixture)
	}{
		{"after the post failed", func(f *ruleFixture) { f.setPostErr(slackErr("not_in_channel")) }},
		{"before the post", func(f *ruleFixture) {
			f.c.SlackChannelID = ""
			_, err := f.repo.Case().Update(ctx, "ws", f.c)
			gt.NoError(t, err).Required()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := ruleJob(nil)
			f := newRuleFixture(t, j, "")
			tc.prep(f)
			probe := &failureWriteProbe{JobRunRepository: f.repo.JobRun(), t: t, at: f.clock()}
			probe.afterWrite = func() {
				acquired, err := f.repo.JobRun().TryAcquireLease(ctx, f.key(), f.clock(), time.Minute)
				gt.NoError(t, err).Required()
				gt.Bool(t, acquired).True()
				gt.NoError(t, f.repo.JobRun().RecordRun(ctx, f.key(), model.JobRunStatusSuccess, f.clock(), "manual", "tr-manual", "")).Required()
			}
			runner := job.NewJobRunner(job.RunnerDeps{
				Repo: &probedRepo{Repository: f.repo, jobRun: probe}, Registry: f.registry, LLMClient: f.llm,
				Executors:  map[model.JobStrategy]jobagent.JobExecutor{model.JobStrategySimple: f.exec},
				RulePoster: f.poster,
				Clock:      f.clock,
			})

			gt.Value(t, runner.Run(ctx, j, f.event())).NotNil()
			gt.Number(t, probe.writes.Load()).Equal(int32(1))
			run := f.run(t)
			gt.Value(t, run.LastStatus).Equal(model.JobRunStatusSuccess)
			gt.String(t, run.LastRunID).Equal("manual")
			gt.Bool(t, run.Stopped).False()
			gt.Number(t, run.FailureStreak).Equal(0)
			gt.Bool(t, run.LastFailedAt.IsZero()).True()
		})
	}
}
