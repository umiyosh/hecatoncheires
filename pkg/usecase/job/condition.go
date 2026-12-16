package job

import (
	"context"
	"errors"
	"hash/fnv"
	"sync"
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

// conditionVerdict is what a run condition decided, and the run record it
// decided on.
type conditionVerdict struct {
	// evaluated is false when the Job has no condition or the run is manual:
	// nothing was judged, and allowed is true.
	evaluated bool
	allowed   bool
	// lastRunAt and runCount are the run record the condition read.
	lastRunAt time.Time
	runCount  int64
	// c is the Case the input was built from. Nil when nothing was evaluated.
	c *model.Case
}

// judgedOn reports whether run is the run record the verdict was reached on.
// A nil run is the record of a Job that never ran on the Case.
func (v conditionVerdict) judgedOn(run *model.JobRun) bool {
	if run == nil {
		return v.lastRunAt.IsZero() && v.runCount == 0
	}
	return run.LastRunAt.Equal(v.lastRunAt) && run.RunCount == v.runCount
}

// runState is a run record a condition is judged on, given explicitly instead
// of read from the event or the repository.
type runState struct {
	lastRunAt time.Time
	runCount  int64
}

// runStateOf returns the state run records; the zero state for nil.
func runStateOf(run *model.JobRun) *runState {
	if run == nil {
		return &runState{}
	}
	return &runState{lastRunAt: run.LastRunAt, runCount: run.RunCount}
}

// checkCondition evaluates the Job's run condition for the Case the event
// names. A Job without a condition, and a manual run, always pass. state, when
// non-nil, is the run record to judge on; nil reads it from the event (a
// scheduled sweep already carries it) or the repository. A failure to build
// the input or evaluate the policy is returned, and the caller does not run
// the Job: a condition exists to keep the Job away from Cases it must not
// touch, so it fails closed.
func (r *JobRunner) checkCondition(ctx context.Context, j *model.Job, ev Event, state *runState) (conditionVerdict, error) {
	if j.Condition == nil || ev.Domain == model.JobEventDomainManual {
		return conditionVerdict{allowed: true}, nil
	}
	if state == nil {
		lastRunAt, runCount, err := r.lastRun(ctx, j, ev)
		if err != nil {
			return conditionVerdict{}, goerr.Wrap(err, "build job condition input",
				goerr.V("job_id", j.ID), goerr.V("case_id", ev.CaseID))
		}
		state = &runState{lastRunAt: lastRunAt, runCount: runCount}
	}
	in, c, err := r.buildConditionInput(ctx, j, ev, *state)
	if err != nil {
		return conditionVerdict{}, goerr.Wrap(err, "build job condition input",
			goerr.V("job_id", j.ID), goerr.V("case_id", ev.CaseID))
	}
	var res model.JobConditionResult
	if err := j.Condition.Query(ctx, model.JobConditionQuery, in, &res); err != nil {
		return conditionVerdict{}, goerr.Wrap(err, "evaluate job condition",
			goerr.V("job_id", j.ID), goerr.V("case_id", ev.CaseID))
	}
	return conditionVerdict{
		evaluated: true,
		allowed:   res.Run,
		lastRunAt: state.lastRunAt,
		runCount:  state.runCount,
		c:         c,
	}, nil
}

// buildConditionInput assembles the document the condition policy reads, and
// returns the Case it was built from. The parts that cost a call of their own
// — the channel (a Slack request) and the new message count (a query) — are
// built only when the policy refers to them (model.Job.ConditionReads).
func (r *JobRunner) buildConditionInput(ctx context.Context, j *model.Job, ev Event, state runState) (*model.JobConditionInput, *model.Case, error) {
	now := r.clock()

	c, err := r.deps.Repo.Case().Get(ctx, ev.WorkspaceID, ev.CaseID)
	if err != nil {
		return nil, nil, goerr.Wrap(err, "load case")
	}

	entry, err := r.deps.Registry.Get(ev.WorkspaceID)
	if err != nil {
		return nil, nil, goerr.Wrap(err, "resolve workspace", goerr.V("workspace_id", ev.WorkspaceID))
	}
	cal := entry.Calendar

	in := &model.JobConditionInput{
		Now:   now.UTC().Format(time.RFC3339),
		Job:   model.JobConditionJob{ID: j.ID, SecondsSinceLastRun: -1, RunCount: state.runCount},
		Today: model.JobConditionToday{IsBusinessDay: cal.IsBusinessDay(now)},
		Event: model.JobConditionEvent{
			Domain:    string(ev.Domain),
			Lifecycle: string(ev.CaseLifecycle),
		},
		Case: conditionCase(c, cal, now),
	}
	if !state.lastRunAt.IsZero() {
		in.Job.LastRunAt = state.lastRunAt.UTC().Format(time.RFC3339)
		in.Job.SecondsSinceLastRun = elapsedSeconds(state.lastRunAt, now)
	}

	reads := j.ConditionReads
	if reads == nil || reads.NewMessageCount {
		n, err := r.countMessagesSince(ctx, ev.WorkspaceID, c.ID, state.lastRunAt)
		if err != nil {
			return nil, nil, err
		}
		in.Case.NewMessageCount = n
	}

	if (reads == nil || reads.Channel) && c.SlackChannelID != "" && r.deps.ChannelDescriber != nil {
		ch, err := channelCacheFrom(ctx).describe(c.SlackChannelID, func() (model.JobConditionChannel, error) {
			return r.channelState(ctx, ev.WorkspaceID, c.SlackChannelID)
		})
		if err != nil {
			return nil, nil, goerr.Wrap(err, "describe case channel",
				goerr.V("channel_id", c.SlackChannelID))
		}
		in.Channel = &ch
	}
	return in, c, nil
}

// channelState returns the channel's state: the one this process read within
// RunnerDeps.ChannelStateTTL, otherwise Slack's answer, which is then kept for
// the sweeps that follow.
func (r *JobRunner) channelState(ctx context.Context, workspaceID, channelID string) (model.JobConditionChannel, error) {
	now := r.clock()
	ttl := r.deps.ChannelStateTTL
	if ch, ok := r.channels.get(workspaceID, channelID, now); ok && ttl > 0 {
		return ch, nil
	}
	info, err := r.deps.ChannelDescriber.GetChannelInfo(ctx, channelID)
	if err != nil {
		return model.JobConditionChannel{}, err
	}
	ch := model.JobConditionChannel{ID: channelID, Name: info.Name, Archived: info.IsArchived}
	if ttl > 0 {
		r.channels.put(workspaceID, channelID, ch, now.Add(channelStateLifetime(channelID, ttl)))
	}
	return ch, nil
}

// channelStateCache keeps the conversations.info answers run conditions read,
// so the sweeps that follow within the TTL do not ask Slack again. Every
// minute's sweep would otherwise ask once per open Case channel, which the
// Slack app's shared rate limit cannot absorb.
//
// It is process memory on purpose. It holds a copy of what Slack said about
// a channel, never state another request or instance depends on: a miss, an
// expired entry or a fresh process costs one more Slack call and nothing
// else, and two instances simply keep two copies. What a condition can see is
// at most ChannelStateTTL old either way. Entries are never removed, only
// replaced; there is one per Case channel this process has judged, a few
// dozen bytes each.
type channelStateCache struct {
	entries sync.Map // channelStateKey -> cachedChannelState
}

type channelStateKey struct {
	workspaceID string
	channelID   string
}

type cachedChannelState struct {
	channel   model.JobConditionChannel
	expiresAt time.Time
}

// get returns the kept state while it has not expired. Anything else — no
// entry, an expired one, a value of an unexpected type — is a miss, which
// sends the caller to Slack.
func (c *channelStateCache) get(workspaceID, channelID string, now time.Time) (model.JobConditionChannel, bool) {
	v, ok := c.entries.Load(channelStateKey{workspaceID: workspaceID, channelID: channelID})
	if !ok {
		return model.JobConditionChannel{}, false
	}
	e, ok := v.(cachedChannelState)
	if !ok || !now.Before(e.expiresAt) {
		return model.JobConditionChannel{}, false
	}
	return e.channel, true
}

func (c *channelStateCache) put(workspaceID, channelID string, ch model.JobConditionChannel, expiresAt time.Time) {
	c.entries.Store(channelStateKey{workspaceID: workspaceID, channelID: channelID},
		cachedChannelState{channel: ch, expiresAt: expiresAt})
}

// channelStateLifetime is how long a channel's state is kept: between half of
// ttl and ttl, the exact span fixed per channel ID, so channels first read in
// the same sweep do not all fall due again in one later sweep.
func channelStateLifetime(channelID string, ttl time.Duration) time.Duration {
	half := ttl / 2
	h := fnv.New32a()
	_, _ = h.Write([]byte(channelID)) // hash.Hash.Write never returns an error
	return half + time.Duration(h.Sum32())%(ttl-half)
}

// channelCacheKey is the context key a sweep's channel cache is stored under.
type channelCacheKey struct{}

// channelCache holds the channel states one sweep has looked up, so the
// (Job, Case) pairs of one tick that look at the same channel cost one lookup
// between them. It lives in the sweep's context and is gone with it; what
// outlives a sweep is JobRunner.channels.
type channelCache struct {
	mu      sync.Mutex
	entries map[string]*channelCacheEntry
}

// channelCacheEntry is one channel's answer. once makes the concurrent runs of
// a tick wait for the first request instead of each sending their own.
type channelCacheEntry struct {
	once  sync.Once
	state model.JobConditionChannel
	err   error
}

// withChannelCache attaches a fresh, empty channel cache to ctx.
func withChannelCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, channelCacheKey{}, &channelCache{entries: map[string]*channelCacheEntry{}})
}

// channelCacheFrom returns the sweep's channel cache, or nil outside a sweep.
func channelCacheFrom(ctx context.Context) *channelCache {
	c, _ := ctx.Value(channelCacheKey{}).(*channelCache)
	return c
}

// describe returns the channel's state, calling fetch only the first time a
// channel is named. A failed lookup is remembered too: every pair on that
// channel fails closed for this tick rather than repeating a request Slack
// just refused. A nil cache calls fetch every time.
func (c *channelCache) describe(channelID string, fetch func() (model.JobConditionChannel, error)) (model.JobConditionChannel, error) {
	if c == nil {
		return fetch()
	}
	c.mu.Lock()
	e, ok := c.entries[channelID]
	if !ok {
		e = &channelCacheEntry{}
		c.entries[channelID] = e
	}
	c.mu.Unlock()
	e.once.Do(func() {
		e.state, e.err = fetch()
	})
	return e.state, e.err
}

// lastRun returns when the Job last ran on the Case (the zero time when it
// never did) and how many of its runs there succeeded. A scheduled event
// already carries both; a case event reads the run record.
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

// elapsedSeconds is the whole seconds from since to now, and 0 when since is
// after now. A record stamped by an instance whose clock runs ahead of this
// one would otherwise read as a negative age, and a second or so of skew
// truncates to -1: the value seconds_since_last_run reports for a Job that
// never ran.
func elapsedSeconds(since, now time.Time) int64 {
	return max(int64(0), int64(now.Sub(since)/time.Second))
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
		SecondsSinceCreated:      elapsedSeconds(c.CreatedAt, now),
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
