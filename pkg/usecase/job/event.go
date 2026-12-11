// Package job hosts the event-driven Agent Job lifecycle: a usecase that
// publishes Events, matches them to workspace Jobs, and dispatches the
// Job runtime in a background goroutine. State that must survive across
// requests lives in the JobRunRepository (Firestore in production).
package job

import (
	"context"
	"time"

	"github.com/m-mizutani/goerr/v2"

	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
)

// Event is the runtime payload published by the EventPublisher when a
// case-lifecycle transition or a scheduled tick occurs. The payload
// carries publish-time facts only; static config (cron schedule, prompts)
// is resolved from the Job model at prompt-build time.
type Event struct {
	Domain      model.JobEventDomain
	WorkspaceID string
	CaseID      int64
	Timestamp   time.Time
	ActorUserID string

	// Domain == case
	CaseLifecycle model.CaseLifecycle

	// Domain == scheduled
	//
	// JobID names the single Job whose schedule came due. LastRunAt and
	// ScheduledFor are that Job's own values, so dispatching this event to
	// any other Job would hand it another Job's schedule.
	JobID        string
	LastRunAt    time.Time
	ScheduledFor time.Time
	// RunCount is the Job's JobRun.RunCount on this Case as the sweep read it,
	// carried for the run condition alongside LastRunAt.
	RunCount int64
	// LastFailedAt and Stopped are a rule Job's retry state on this Case as
	// the sweep read it (JobRun.LastFailedAt / Stopped). They let the runner
	// drop the trigger of a stopped pair before it reads or writes anything.
	LastFailedAt time.Time
	Stopped      bool
}

// validate enforces the per-domain invariants the dispatcher relies on. It is
// called at the dispatch entry point (UseCase.Publish); an event that fails is
// reported and dropped rather than broadcast. There are no sentinel errors
// because no caller discriminates — the only handling is report-and-drop.
func (e Event) validate() error {
	switch e.Domain {
	case model.JobEventDomainCase, model.JobEventDomainScheduled, model.JobEventDomainManual:
	default:
		return goerr.New("unknown job event domain",
			goerr.V("domain", string(e.Domain)))
	}
	if e.WorkspaceID == "" {
		return goerr.New("job event has no workspace id")
	}
	if e.CaseID <= 0 {
		return goerr.New("job event has no case id",
			goerr.V("case_id", e.CaseID))
	}
	if e.Domain == model.JobEventDomainCase && !e.CaseLifecycle.IsValid() {
		return goerr.New("job event has invalid case lifecycle",
			goerr.V("lifecycle", string(e.CaseLifecycle)))
	}
	// A scheduled event that names no Job would otherwise be matched against
	// every scheduled Job in the workspace, multiplying runs (issue #245).
	if e.Domain == model.JobEventDomainScheduled && e.JobID == "" {
		return goerr.New("scheduled job event has no job id")
	}
	return nil
}

// EventPublisher is the dispatch entry point exposed to upstream callers
// (CaseUseCase, ScheduledScanner). Publish is non-blocking; the actual
// Job runs in a background goroutine via async.Dispatch so the calling
// request returns immediately.
type EventPublisher interface {
	Publish(ctx context.Context, ev Event)
}

// jobActorContextKey is the private context.Value key used to mark a
// mutation as originating from a Job's tool. The publisher consults
// this so a Job that runs case_writer / action_writer cannot re-fire
// *itself* via a follow-up event for its own write — the canonical
// infinite-loop surface.
type jobActorContextKey struct{}

// JobActorMarker is the value stored under jobActorContextKey. It
// carries the originating job id, which the publisher compares against
// each candidate job: only the job whose ID matches is suppressed, so a
// Job whose agent triggers a lifecycle event (e.g. an on-created Job that
// closes the case) still fires the other Jobs listening on it (e.g. the
// on-closed Job).
//
// NOTE: per-JobID suppression prevents a Job from re-firing *itself*, but
// it does NOT make cross-Job loops structurally impossible. In thread mode
// the status tool can move a case out of and back into a closed status, so
// `closed` is not a one-way edge; two Jobs that both listen on the same
// lifecycle and whose agents reopen+re-close the case could ping-pong
// indefinitely. Loop-freedom therefore relies on agents not performing
// such reopen cycles, not on graph topology. Typical configurations (a
// summariser / notifier that only reads and posts) do not, which is why we
// accept this over a heavier topology-independent depth guard.
type JobActorMarker struct {
	JobID string
}

// WithJobActor attaches the JobActorMarker to ctx so downstream code
// (tools, repos, then back to EventPublisher.Publish) can recognise
// the call as Job-originated and skip event re-publication.
func WithJobActor(ctx context.Context, marker JobActorMarker) context.Context {
	return context.WithValue(ctx, jobActorContextKey{}, marker)
}

// jobActorFromContext returns the originating JobActorMarker and whether
// one is present. EventPublisher.Publish uses the marker's JobID to
// suppress only the originating Job's own re-fire, not every Job.
func jobActorFromContext(ctx context.Context) (JobActorMarker, bool) {
	if ctx == nil {
		return JobActorMarker{}, false
	}
	marker, ok := ctx.Value(jobActorContextKey{}).(JobActorMarker)
	return marker, ok
}

// jobQuietContextKey is the private context.Value key carrying the
// per-run "quiet" flag. JobRunner.Run stamps it once at the top of a run
// (mirroring WithJobActor) so the various operational-log post sites
// (starting marker, session-log thread, completion marker, tool-progress
// trace handler) can each self-gate via isQuiet without threading the
// flag through their constructors. It is deliberately unexported: the
// boundary that "quiet does NOT silence the agent's slack__post_message
// tool" is enforced structurally — that tool lives in another package and
// cannot read this key.
type jobQuietContextKey struct{}

// withQuiet returns a context carrying the given quiet flag.
func withQuiet(ctx context.Context, quiet bool) context.Context {
	return context.WithValue(ctx, jobQuietContextKey{}, quiet)
}

// isQuiet reports whether the context was marked quiet via withQuiet.
// Absent marker (or nil ctx) means not quiet.
func isQuiet(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	q, _ := ctx.Value(jobQuietContextKey{}).(bool)
	return q
}
