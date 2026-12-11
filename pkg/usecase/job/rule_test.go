package job_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gollem-dev/gollem"
	"github.com/gollem-dev/gollem/mock"
	"github.com/m-mizutani/gt"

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

func (f *ruleFixture) event() job.Event {
	return job.Event{
		Domain:      model.JobEventDomainScheduled,
		WorkspaceID: "ws",
		CaseID:      f.c.ID,
		Timestamp:   f.clock(),
		ActorUserID: model.SystemActorID,
		JobID:       "guideline",
	}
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
	dir := t.TempDir()
	path := filepath.Join(dir, "once.rego")
	gt.NoError(t, os.WriteFile(path, []byte(`package job

default run := false

run if {
	input.job.seconds_since_last_run == -1
}
`), 0o600)).Required()
	pc, err := policy.New([]string{path})
	gt.NoError(t, err).Required()

	j := ruleJob(pc)
	f := newRuleFixture(t, j, "")
	uc := job.NewUseCase(f.registry, f.runner)
	scanner := job.NewScheduledScanner(job.ScannerDeps{Repo: f.repo, Registry: f.registry, Publisher: uc})

	// Tick 1: Slack refuses the post.
	f.poster.mu.Lock()
	f.poster.rootErr = errors.New("slack: channel_not_found")
	f.poster.mu.Unlock()
	gt.NoError(t, scanner.Scan(ctx)).Required()
	async.Wait()

	gt.Array(t, f.poster.snapshot()).Length(1)
	run, err := f.repo.JobRun().Get(ctx, f.key())
	gt.NoError(t, err).Required()
	gt.Value(t, run.LastStatus).Equal(model.JobRunStatusFailed)
	gt.Bool(t, run.LastRunAt.IsZero()).True()
	gt.Number(t, run.RunCount).Equal(0)
	gt.String(t, run.LastError).Contains("channel_not_found")
	failedRunID := run.LastRunID

	logs, err := f.repo.JobRunLog().List(ctx, f.key(), 10)
	gt.NoError(t, err).Required()
	gt.Array(t, logs).Length(1).Required()
	gt.Value(t, logs[0].Stage).Equal(model.JobRunStageFailed)
	gt.String(t, logs[0].Error).Contains("channel_not_found")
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
