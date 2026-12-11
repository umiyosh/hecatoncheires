package job_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/m-mizutani/gt"

	"github.com/m-mizutani/hecatoncheires/pkg/adapter/policy"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/slack"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/types"
	"github.com/m-mizutani/hecatoncheires/pkg/repository/memory"
	slacksvc "github.com/m-mizutani/hecatoncheires/pkg/service/slack"
	jobagent "github.com/m-mizutani/hecatoncheires/pkg/usecase/agent/job"
	"github.com/m-mizutani/hecatoncheires/pkg/usecase/job"
)

// recordingCondition answers a fixed verdict (or error) and keeps the input
// documents it was asked about, decoded the way a Rego policy would see them.
type recordingCondition struct {
	run bool
	err error

	mu     sync.Mutex
	inputs []map[string]any
}

func (c *recordingCondition) Query(_ context.Context, query string, input, out any) error {
	if query != model.JobConditionQuery {
		return errors.New("unexpected query " + query)
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	c.mu.Lock()
	c.inputs = append(c.inputs, doc)
	c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	res, ok := out.(*model.JobConditionResult)
	if !ok {
		return errors.New("unexpected result type")
	}
	res.Run = c.run
	return nil
}

func (c *recordingCondition) seen() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.inputs...)
}

// fakeChannels answers GetChannelInfo from a fixed table and counts calls.
type fakeChannels struct {
	infos map[string]*slacksvc.ChannelInfo
	calls int
}

func (f *fakeChannels) GetChannelInfo(_ context.Context, channelID string) (*slacksvc.ChannelInfo, error) {
	f.calls++
	info, ok := f.infos[channelID]
	if !ok {
		return nil, errors.New("channel_not_found")
	}
	return info, nil
}

// conditionFixture is a workspace with one channel-mode Case, two stored
// channel messages, a business calendar and a fixed clock.
type conditionFixture struct {
	repo     interfaces.Repository
	c        *model.Case
	channels *fakeChannels
	exec     *recordingExecutor
	runner   *job.JobRunner

	mu  sync.Mutex
	now time.Time
}

// setNow moves the runner's clock.
func (f *conditionFixture) setNow(at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = at
}

func (f *conditionFixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func newConditionFixture(t *testing.T, j *model.Job, archived bool) *conditionFixture {
	t.Helper()
	ctx := context.Background()
	repo := memory.New()

	// 2027-01-04 is a Monday; the Case was created the Monday before.
	now := time.Date(2027, 1, 4, 9, 0, 0, 0, time.UTC)
	created := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

	c, err := repo.Case().Create(ctx, "ws", &model.Case{
		Title:          "Sample case 1",
		Status:         types.CaseStatusOpen,
		ReporterID:     "U-REP",
		AssigneeIDs:    []string{"U-A"},
		SlackChannelID: "C-INC",
		FieldValues: map[string]model.FieldValue{
			"done_steps":  {FieldID: "done_steps", Type: types.FieldTypeMultiSelect, Value: []string{"kickoff"}},
			"resolved_at": {FieldID: "resolved_at", Type: types.FieldTypeDate, Value: "2026-12-30T03:00:00Z"},
		},
		CreatedAt: created,
		UpdatedAt: created,
	})
	gt.NoError(t, err).Required()

	for i, at := range []time.Time{now.Add(-30 * time.Minute), now.Add(-5 * time.Minute)} {
		msg := slack.NewMessageFromData("m"+string(rune('1'+i)), "C-INC", "", "T1", "U-A", "alice", "status update", "", at, nil)
		gt.NoError(t, repo.CaseMessage().Put(ctx, "ws", c.ID, msg)).Required()
	}

	registry := model.NewWorkspaceRegistry()
	registry.Register(&model.WorkspaceEntry{
		Workspace: model.Workspace{ID: "ws"},
		Jobs:      []*model.Job{j},
		Calendar: &model.BusinessCalendar{
			Location: time.UTC,
			// 2026-12-31 is a Thursday.
			Holidays: map[string]struct{}{"2026-12-31": {}},
		},
	})

	channels := &fakeChannels{infos: map[string]*slacksvc.ChannelInfo{
		"C-INC": {ID: "C-INC", Name: "inc-123-db-outage", IsArchived: archived},
	}}
	exec := &recordingExecutor{}
	f := &conditionFixture{repo: repo, c: c, channels: channels, exec: exec, now: now}
	f.runner = job.NewJobRunner(job.RunnerDeps{
		Repo:             repo,
		Registry:         registry,
		LLMClient:        inertLLM(),
		Executors:        map[model.JobStrategy]jobagent.JobExecutor{model.JobStrategySimple: exec},
		ChannelDescriber: channels,
		Clock:            f.clock,
	})
	return f
}

func conditionJob(cond model.JobConditionEvaluator) *model.Job {
	return &model.Job{
		ID:     "progress",
		Prompt: "progress for {{.Case.Title}}",
		Events: model.JobEvents{
			Case:      &model.CaseEventConfig{On: []model.CaseLifecycle{model.CaseLifecycleCreated}},
			Scheduled: &model.ScheduledEventConfig{Every: 15 * time.Minute},
		},
		Condition: cond,
	}
}

func scheduledEvent(f *conditionFixture, lastRunAt time.Time) job.Event {
	return job.Event{
		Domain:      model.JobEventDomainScheduled,
		WorkspaceID: "ws",
		CaseID:      f.c.ID,
		Timestamp:   f.now,
		ActorUserID: model.SystemActorID,
		JobID:       "progress",
		LastRunAt:   lastRunAt,
	}
}

func TestJobCondition_InputDocument(t *testing.T) {
	cond := &recordingCondition{run: true}
	f := newConditionFixture(t, conditionJob(cond), true)

	lastRun := f.now.Add(-15 * time.Minute)
	ev := scheduledEvent(f, lastRun)
	ev.RunCount = 3
	gt.NoError(t, f.runner.Run(context.Background(), conditionJob(cond), ev)).Required()

	inputs := cond.seen()
	gt.Array(t, inputs).Length(1).Required()
	in := inputs[0]

	gt.Value(t, in["now"]).Equal("2027-01-04T09:00:00Z")

	jobDoc := in["job"].(map[string]any)
	gt.Value(t, jobDoc["id"]).Equal("progress")
	gt.Value(t, jobDoc["last_run_at"]).Equal("2027-01-04T08:45:00Z")
	gt.Value(t, jobDoc["seconds_since_last_run"]).Equal(float64(900))
	// A scheduled event carries the count the sweep read.
	gt.Value(t, jobDoc["run_count"]).Equal(float64(3))

	evDoc := in["event"].(map[string]any)
	gt.Value(t, evDoc["domain"]).Equal("scheduled")
	gt.Value(t, evDoc["lifecycle"]).Equal("")

	// 2027-01-04 is a Monday and not a listed holiday.
	gt.Value(t, in["today"]).Equal(map[string]any{"is_business_day": true})

	c := in["case"].(map[string]any)
	gt.Value(t, c["id"]).Equal(float64(f.c.ID))
	gt.Value(t, c["title"]).Equal("Sample case 1")
	gt.Value(t, c["status"]).Equal("OPEN")
	gt.Value(t, c["is_private"]).Equal(false)
	gt.Value(t, c["reporter_id"]).Equal("U-REP")
	gt.Value(t, c["assignee_ids"]).Equal([]any{"U-A"})
	gt.Value(t, c["created_at"]).Equal("2026-12-28T09:00:00Z")
	gt.Value(t, c["seconds_since_created"]).Equal(float64(7 * 24 * 3600))
	// Mon 12-28 -> Mon 01-04: Tue, Wed, (Thu holiday), Fri, Mon.
	gt.Value(t, c["business_days_since_created"]).Equal(float64(4))
	fields := c["fields"].(map[string]any)
	gt.Value(t, fields["done_steps"]).Equal([]any{"kickoff"})
	gt.Value(t, fields["resolved_at"]).Equal("2026-12-30T03:00:00Z")
	// Wed 12-30 -> Mon 01-04: (Thu holiday), Fri, Mon.
	gt.Value(t, c["business_days_since_date"]).Equal(map[string]any{"resolved_at": float64(2)})
	// Only the message 5 minutes ago is newer than the last run.
	gt.Value(t, c["new_message_count"]).Equal(float64(1))

	ch := in["channel"].(map[string]any)
	gt.Value(t, ch["id"]).Equal("C-INC")
	gt.Value(t, ch["name"]).Equal("inc-123-db-outage")
	gt.Value(t, ch["archived"]).Equal(true)
}

func TestJobCondition_NeverRunCountsEveryMessage(t *testing.T) {
	cond := &recordingCondition{run: true}
	f := newConditionFixture(t, conditionJob(cond), false)

	// A case event reads the last run from the run record; there is none.
	gt.NoError(t, f.runner.Run(context.Background(), conditionJob(cond), job.Event{
		Domain:        model.JobEventDomainCase,
		WorkspaceID:   "ws",
		CaseID:        f.c.ID,
		Timestamp:     f.now,
		CaseLifecycle: model.CaseLifecycleCreated,
	})).Required()

	inputs := cond.seen()
	gt.Array(t, inputs).Length(1).Required()
	jobDoc := inputs[0]["job"].(map[string]any)
	gt.Value(t, jobDoc["last_run_at"]).Equal("")
	gt.Value(t, jobDoc["seconds_since_last_run"]).Equal(float64(-1))
	gt.Value(t, jobDoc["run_count"]).Equal(float64(0))
	gt.Value(t, inputs[0]["event"].(map[string]any)["lifecycle"]).Equal("created")
	gt.Value(t, inputs[0]["case"].(map[string]any)["new_message_count"]).Equal(float64(2))
	gt.Number(t, f.exec.calls.Load()).Equal(int32(1))
}

func TestJobCondition_ExcludedPairWritesNothing(t *testing.T) {
	cond := &recordingCondition{run: false}
	f := newConditionFixture(t, conditionJob(cond), false)

	gt.NoError(t, f.runner.Run(context.Background(), conditionJob(cond), scheduledEvent(f, time.Time{}))).Required()

	gt.Number(t, f.exec.calls.Load()).Equal(int32(0))
	key := model.JobRunKey{WorkspaceID: "ws", CaseID: f.c.ID, JobID: "progress"}
	_, err := f.repo.JobRun().Get(context.Background(), key)
	gt.Error(t, err).Is(interfaces.ErrJobRunNotFound)
	logs, err := f.repo.JobRunLog().List(context.Background(), key, 0)
	gt.NoError(t, err).Required()
	gt.Array(t, logs).Length(0)
}

func TestJobCondition_AllowedPairRuns(t *testing.T) {
	cond := &recordingCondition{run: true}
	f := newConditionFixture(t, conditionJob(cond), false)

	gt.NoError(t, f.runner.Run(context.Background(), conditionJob(cond), scheduledEvent(f, time.Time{}))).Required()

	gt.Number(t, f.exec.calls.Load()).Equal(int32(1))
	run, err := f.repo.JobRun().Get(context.Background(), model.JobRunKey{WorkspaceID: "ws", CaseID: f.c.ID, JobID: "progress"})
	gt.NoError(t, err).Required()
	gt.Value(t, run.LastStatus).Equal(model.JobRunStatusSuccess)
}

func TestJobCondition_ManualRunIsNotSubjectToIt(t *testing.T) {
	cond := &recordingCondition{run: false}
	j := conditionJob(cond)
	f := newConditionFixture(t, j, false)

	gt.NoError(t, f.runner.RunManual(context.Background(), "ws", f.c.ID, j.ID, "U-OPERATOR")).Required()

	gt.Array(t, cond.seen()).Length(0)
	gt.Number(t, f.exec.calls.Load()).Equal(int32(1))
}

func TestJobCondition_EvaluationErrorFailsClosed(t *testing.T) {
	cond := &recordingCondition{err: errors.New("policy blew up")}
	f := newConditionFixture(t, conditionJob(cond), false)

	err := f.runner.Run(context.Background(), conditionJob(cond), scheduledEvent(f, time.Time{}))
	gt.Value(t, err).NotNil()
	gt.Number(t, f.exec.calls.Load()).Equal(int32(0))
	_, getErr := f.repo.JobRun().Get(context.Background(), model.JobRunKey{WorkspaceID: "ws", CaseID: f.c.ID, JobID: "progress"})
	gt.Error(t, getErr).Is(interfaces.ErrJobRunNotFound)
}

func TestJobCondition_ChannelLookupFailureFailsClosed(t *testing.T) {
	cond := &recordingCondition{run: true}
	f := newConditionFixture(t, conditionJob(cond), false)
	f.channels.infos = map[string]*slacksvc.ChannelInfo{}

	err := f.runner.Run(context.Background(), conditionJob(cond), scheduledEvent(f, time.Time{}))
	gt.Value(t, err).NotNil()
	gt.Array(t, cond.seen()).Length(0)
	gt.Number(t, f.exec.calls.Load()).Equal(int32(0))
}

// TestJobCondition_RegoPolicy runs the stop conditions an incident-progress Job
// would use through the real Rego engine: no new message, an archived channel,
// a private case, or more than 72 hours since creation each keep the Job away.
func TestJobCondition_RegoPolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "progress.rego")
	gt.NoError(t, os.WriteFile(path, []byte(`package job

default run := false

run if {
	input.case.new_message_count > 0
	not input.case.is_private
	not input.channel.archived
	input.case.seconds_since_created <= 72 * 3600
}
`), 0o600)).Required()
	pc, err := policy.New([]string{path})
	gt.NoError(t, err).Required()

	t.Run("old case is excluded", func(t *testing.T) {
		f := newConditionFixture(t, conditionJob(pc), false)
		gt.NoError(t, f.runner.Run(context.Background(), conditionJob(pc), scheduledEvent(f, time.Time{}))).Required()
		// The fixture's case is seven days old.
		gt.Number(t, f.exec.calls.Load()).Equal(int32(0))
	})

	newRecentFixture := func(t *testing.T, archived bool) *conditionFixture {
		f := newConditionFixture(t, conditionJob(pc), archived)
		f.c.CreatedAt = f.now.Add(-2 * time.Hour)
		_, err := f.repo.Case().Update(context.Background(), "ws", f.c)
		gt.NoError(t, err).Required()
		return f
	}

	t.Run("recent case with new messages runs", func(t *testing.T) {
		f := newRecentFixture(t, false)
		gt.NoError(t, f.runner.Run(context.Background(), conditionJob(pc), scheduledEvent(f, f.now.Add(-15*time.Minute)))).Required()
		gt.Number(t, f.exec.calls.Load()).Equal(int32(1))
	})

	t.Run("no message since the last run is excluded", func(t *testing.T) {
		f := newRecentFixture(t, false)
		gt.NoError(t, f.runner.Run(context.Background(), conditionJob(pc), scheduledEvent(f, f.now.Add(-time.Minute)))).Required()
		gt.Number(t, f.exec.calls.Load()).Equal(int32(0))
	})

	t.Run("archived channel is excluded", func(t *testing.T) {
		f := newRecentFixture(t, true)
		gt.NoError(t, f.runner.Run(context.Background(), conditionJob(pc), scheduledEvent(f, f.now.Add(-15*time.Minute)))).Required()
		gt.Number(t, f.exec.calls.Load()).Equal(int32(0))
	})
}

// TestJobCondition_ScheduledSweepHonoursIt drives the scheduled path end to
// end: the scanner raises the due pair, the use case dispatches it, and the
// runner's condition keeps the Job from running.
func TestJobCondition_ScheduledSweepHonoursIt(t *testing.T) {
	for _, allow := range []bool{false, true} {
		cond := &recordingCondition{run: allow}
		j := conditionJob(cond)
		f := newConditionFixture(t, j, false)
		registry := model.NewWorkspaceRegistry()
		registry.Register(&model.WorkspaceEntry{Workspace: model.Workspace{ID: "ws"}, Jobs: []*model.Job{j}})
		uc := job.NewUseCase(registry, f.runner)
		scanner := job.NewScheduledScanner(job.ScannerDeps{Repo: f.repo, Registry: registry, Publisher: uc})

		gt.NoError(t, scanner.Scan(context.Background())).Required()

		gt.Array(t, cond.seen()).Length(1)
		want := int32(0)
		if allow {
			want = 1
		}
		gt.Number(t, f.exec.calls.Load()).Equal(want)
	}
}

// A case event has no sweep to carry the run count, so the runner reads it from
// the run record.
func TestJobCondition_CaseEventReadsTheRunCount(t *testing.T) {
	ctx := context.Background()
	cond := &recordingCondition{run: false}
	f := newConditionFixture(t, conditionJob(cond), false)
	key := model.JobRunKey{WorkspaceID: "ws", CaseID: f.c.ID, JobID: "progress"}
	for i := range 2 {
		gt.NoError(t, f.repo.JobRun().RecordRun(ctx, key, model.JobRunStatusSuccess,
			f.now.Add(time.Duration(i-3)*time.Hour), "run", "trace", "", true)).Required()
	}

	gt.NoError(t, f.runner.Run(ctx, conditionJob(cond), job.Event{
		Domain:        model.JobEventDomainCase,
		WorkspaceID:   "ws",
		CaseID:        f.c.ID,
		Timestamp:     f.now,
		CaseLifecycle: model.CaseLifecycleClosed,
	})).Required()

	inputs := cond.seen()
	gt.Array(t, inputs).Length(1).Required()
	gt.Value(t, inputs[0]["job"].(map[string]any)["run_count"]).Equal(float64(2))
}

// today.is_business_day follows the workspace calendar, holidays included.
func TestJobCondition_TodayFollowsTheCalendar(t *testing.T) {
	cases := map[string]struct {
		at   time.Time
		want bool
	}{
		"listed holiday": {time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC), false},
		"saturday":       {time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC), false},
		"friday":         {time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC), true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cond := &recordingCondition{run: false}
			f := newConditionFixture(t, conditionJob(cond), false)
			f.setNow(tc.at)
			ev := scheduledEvent(f, time.Time{})
			ev.Timestamp = tc.at

			gt.NoError(t, f.runner.Run(context.Background(), conditionJob(cond), ev)).Required()

			inputs := cond.seen()
			gt.Array(t, inputs).Length(1).Required()
			gt.Value(t, inputs[0]["today"]).Equal(map[string]any{"is_business_day": tc.want})
		})
	}
}

// postmortemNudgePolicy is the shape of a "remind until the postmortem is
// written" Job: it repeats on weekday mornings in Asia/Tokyo while the case is in
// its postmortem column, stops once the postmortem field is filled or after 20
// runs, and reads the time of day from input.now. The time check is what keeps a
// Job that never ran from firing at the first tick: a never-run scheduled Job is
// due immediately, whatever its cron says.
const postmortemNudgePolicy = `package job

default run := false

now_ns := time.parse_rfc3339_ns(input.now)

morning_in_tokyo if {
	[hour, _, _] := time.clock([now_ns, "Asia/Tokyo"])
	hour >= 9
	hour < 11
}

postmortem_missing if not input.case.fields.postmortem_url

postmortem_missing if input.case.fields.postmortem_url == ""

run if {
	input.case.board_status == "postmortem"
	postmortem_missing
	input.job.run_count < 20
	input.today.is_business_day
	morning_in_tokyo
}
`

func TestJobCondition_PostmortemNudgeRegoPolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "postmortem_nudge.rego")
	gt.NoError(t, os.WriteFile(path, []byte(postmortemNudgePolicy), 0o600)).Required()
	pc, err := policy.New([]string{path})
	gt.NoError(t, err).Required()

	tokyo, err := time.LoadLocation("Asia/Tokyo")
	gt.NoError(t, err).Required()

	// 2027-01-04 is a Monday; 2027-01-11 is a Monday listed as a holiday.
	cases := map[string]struct {
		at         time.Time
		board      string
		postmortem string
		runCount   int64
		want       bool
	}{
		"monday 09:30 in tokyo, never ran":         {time.Date(2027, 1, 4, 9, 30, 0, 0, tokyo), "postmortem", "", 0, true},
		"monday 10:59 in tokyo after 19 runs":      {time.Date(2027, 1, 4, 10, 59, 0, 0, tokyo), "postmortem", "", 19, true},
		"after 20 runs":                            {time.Date(2027, 1, 4, 9, 30, 0, 0, tokyo), "postmortem", "", 20, false},
		"monday 08:59 in tokyo (still sunday utc)": {time.Date(2027, 1, 4, 8, 59, 0, 0, tokyo), "postmortem", "", 0, false},
		"monday 12:00 in tokyo":                    {time.Date(2027, 1, 4, 12, 0, 0, 0, tokyo), "postmortem", "", 0, false},
		"saturday morning in tokyo":                {time.Date(2027, 1, 2, 9, 30, 0, 0, tokyo), "postmortem", "", 0, false},
		"holiday morning in tokyo":                 {time.Date(2027, 1, 11, 9, 30, 0, 0, tokyo), "postmortem", "", 0, false},
		"postmortem already written":               {time.Date(2027, 1, 4, 9, 30, 0, 0, tokyo), "postmortem", "https://example.com/pm/1", 0, false},
		"case not in its postmortem column":        {time.Date(2027, 1, 4, 9, 30, 0, 0, tokyo), "investigating", "", 0, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			j := conditionJob(pc)
			f := newConditionFixture(t, j, false)

			f.c.BoardStatus = tc.board
			if tc.postmortem != "" {
				f.c.FieldValues["postmortem_url"] = model.FieldValue{FieldID: "postmortem_url", Type: types.FieldTypeURL, Value: tc.postmortem}
			}
			_, err := f.repo.Case().Update(ctx, "ws", f.c)
			gt.NoError(t, err).Required()

			// The workspace judges business days in Tokyo.
			registry := model.NewWorkspaceRegistry()
			registry.Register(&model.WorkspaceEntry{
				Workspace: model.Workspace{ID: "ws"},
				Jobs:      []*model.Job{j},
				Calendar: &model.BusinessCalendar{
					Location: tokyo,
					Holidays: map[string]struct{}{"2027-01-11": {}},
				},
			})
			at := tc.at.UTC()
			runner := job.NewJobRunner(job.RunnerDeps{
				Repo:             f.repo,
				Registry:         registry,
				LLMClient:        inertLLM(),
				Executors:        map[model.JobStrategy]jobagent.JobExecutor{model.JobStrategySimple: f.exec},
				ChannelDescriber: f.channels,
				Clock:            func() time.Time { return at },
			})
			// A scheduled event for a Job that never ran (zero LastRunAt): due at
			// once regardless of cron, so only the condition holds it back.
			ev := scheduledEvent(f, time.Time{})
			ev.Timestamp = at
			ev.RunCount = tc.runCount

			gt.NoError(t, runner.Run(ctx, j, ev)).Required()

			want := int32(0)
			if tc.want {
				want = 1
			}
			gt.Number(t, f.exec.calls.Load()).Equal(want)
		})
	}
}
