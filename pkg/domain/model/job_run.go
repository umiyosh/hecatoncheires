package model

import (
	"time"

	"github.com/m-mizutani/goerr/v2"
)

// JobRunStatus enumerates the terminal outcome of the most recent Job run
// for a (workspace, case, job) tuple. It is set by JobRunRepository.RecordRun
// after the agent finishes (or fails). RUNNING is reserved for a future
// extension if we ever expose mid-flight observability — v1 does not write
// RUNNING; the in-flight signal is the lease_until column instead.
type JobRunStatus string

const (
	JobRunStatusSuccess JobRunStatus = "SUCCESS"
	JobRunStatusFailed  JobRunStatus = "FAILED"
)

// IsValid reports whether the status is a known enum member.
func (s JobRunStatus) IsValid() bool {
	switch s {
	case JobRunStatusSuccess, JobRunStatusFailed:
		return true
	default:
		return false
	}
}

// String returns the string form for logging.
func (s JobRunStatus) String() string { return string(s) }

// JobRunKey identifies a single (workspace, case, job) lock and run-record
// tuple. The tuple is the lock granularity for both lease acquisition and
// last-run bookkeeping.
type JobRunKey struct {
	WorkspaceID string
	CaseID      int64
	JobID       string
}

// Validate enforces that all three components are populated. Empty
// components produce ambiguous storage paths and corrupt the lock map.
func (k JobRunKey) Validate() error {
	if k.WorkspaceID == "" {
		return goerr.New("workspace id is empty")
	}
	if k.CaseID == 0 {
		return goerr.New("case id is zero")
	}
	if k.JobID == "" {
		return goerr.New("job id is empty")
	}
	return nil
}

// JobRun records the most recent state of a Job × Case pair: when it
// last ran, what happened, and (when in flight) the lease that prevents
// concurrent execution.
//
// The same document doubles as the lock record so a lease can be
// atomically taken or released in the same transaction that updates
// run history.
//
// Identifiers are flat top-level fields (no nested JobRunKey) so a
// Firestore doc viewed in isolation surfaces "which (workspace, case,
// job) is this?" without having to parse the document path, and a
// BigQuery export yields rows that JOIN directly on WorkspaceID /
// CaseID / JobID with JobRunLog / JobRunEvent.
type JobRun struct {
	WorkspaceID string
	CaseID      int64
	JobID       string

	LastRunAt   time.Time
	LastStatus  JobRunStatus
	LastError   string
	LastRunID   string
	LastTraceID string

	// RunCount is how many runs of this Job have succeeded on this Case
	// (RecordRun with SUCCESS). A run the condition kept away writes nothing,
	// and a failed run records FAILED, so neither is counted. A run condition
	// reads it as job.run_count to stop a repeating Job after N runs.
	RunCount int64

	// FailureStreak, LastFailedAt and Stopped are a rule Job's retry state on
	// this Case (JobRunRepository.RecordRuleFailure). FailureStreak counts the failed attempts
	// since the last success, or since the Job's cron schedule last fired
	// after a failure; LastFailedAt is the latest of them. Stopped is set when
	// an attempt failed in a way a retry cannot fix, or when the streak
	// reached the retry limit; the runner then leaves the pair alone until a
	// success, or, for a cron-scheduled Job, until the schedule fires again.
	// A SUCCESS clears all three.
	FailureStreak int64
	LastFailedAt  time.Time
	Stopped       bool

	// LeaseUntil is the wall-clock time at which the current run lock
	// expires. Zero value means no live lease (= idle). A lease may be
	// reclaimed by another acquirer once LeaseUntil < now (clock
	// agreement is assumed; lease durations are large enough to absorb
	// minor skew).
	LeaseUntil time.Time

	// SuspendedRunID, when non-empty, names a Run that is currently
	// suspended awaiting user input (Stage=AWAITING_INPUT in its
	// JobRunLog). While set, the scheduler/dispatcher MUST NOT start a new
	// Run for this (workspace, case, job) — the in-flight interactive Run
	// owns the slot until the user answers (resume clears it) or the
	// unanswered-run sweep expires it. The lease is released while
	// suspended (a human wait can outlast any lease), so SuspendedRunID is
	// the durable "do not double-start" signal, not the lease.
	SuspendedRunID string

	// SuspendedAt is when the current suspension began; the unanswered-run
	// sweep uses it to expire stale AWAITING_INPUT runs. Zero when not
	// suspended.
	SuspendedAt time.Time
}

// Key returns the composite JobRunKey for this run, reconstructed from
// the flat identifier fields. Kept for callers that still want to
// thread the composite around (scanner / runner helpers); the storage
// layer relies on the flat fields directly.
func (r *JobRun) Key() JobRunKey {
	if r == nil {
		return JobRunKey{}
	}
	return JobRunKey{WorkspaceID: r.WorkspaceID, CaseID: r.CaseID, JobID: r.JobID}
}

// IsLeased reports whether the JobRun currently holds a non-expired
// lease as of `now`. Used by acquirers to decide whether to take the
// lock or step aside.
func (r *JobRun) IsLeased(now time.Time) bool {
	if r == nil {
		return false
	}
	return now.Before(r.LeaseUntil)
}

// IsSuspended reports whether a Run is currently suspended awaiting user
// input for this (workspace, case, job). New triggers must step aside
// while this is true.
func (r *JobRun) IsSuspended() bool {
	return r != nil && r.SuspendedRunID != ""
}

// JobRunStage is the lifecycle stage of an individual Run (one invocation
// of a Job against a Case). Unlike JobRunStatus on the JobRun lock doc,
// JobRunStage includes RUNNING so a Run record exists while the agent is
// still executing — that way a crash mid-Run leaves a Stage=RUNNING log
// with the events captured up to that point.
type JobRunStage string

const (
	JobRunStageRunning JobRunStage = "RUNNING"
	JobRunStageSuccess JobRunStage = "SUCCESS"
	JobRunStageFailed  JobRunStage = "FAILED"
	// JobRunStageAwaitingInput marks an interactive Run that suspended to
	// ask the user a question. It is a non-terminal stage: EndedAt stays
	// zero and PendingInteraction carries the question so the resume path
	// can parse the answer and continue. Only interactive (planexec) Jobs
	// ever reach it.
	JobRunStageAwaitingInput JobRunStage = "AWAITING_INPUT"
)

// IsValid reports whether the stage is a known enum member.
func (s JobRunStage) IsValid() bool {
	switch s {
	case JobRunStageRunning, JobRunStageSuccess, JobRunStageFailed, JobRunStageAwaitingInput:
		return true
	default:
		return false
	}
}

// String returns the string form for logging.
func (s JobRunStage) String() string { return string(s) }

// MaxInlineBytes is the soft cap on any single string/JSON payload field
// stored in Firestore (well under the 1 MiB doc limit). Payloads longer
// than this are truncated from the tail before persisting; this log is
// for rough flow tracing, not exact reproduction.
const MaxInlineBytes = 800 * 1024

// ExecutorKind values recorded on JobRunLog.ExecutorKind. They identify
// which runtime drove a run so a consumer can tell a single-loop turn from
// a plan-execute one without re-deriving it.
const (
	// ExecutorKindSingleLoop is a single gollem ReAct loop (Job
	// strategy=simple, and the casebound mention host, which runs gollem
	// directly).
	ExecutorKindSingleLoop = "single_loop"
	// ExecutorKindPlanexec is the plan-and-execute runtime (Job
	// strategy=planexec, and the threadcase mention host).
	ExecutorKindPlanexec = "plan_execute"
	// ExecutorKindRule is a rule Job run: fixed actions, no LLM.
	ExecutorKindRule = "rule"
)

// EventTypeMention is the JobRunLog.EventType provenance value for a
// mention-triggered run (a Slack mention in an existing case, handled by the
// casebound / threadcase hosts). Such runs are NOT TOML-configured Jobs, but
// they persist through the same JobRunLog schema so the case agent page lists
// them alongside real Job runs. EventType is the discriminator that tells a
// mention run apart from the "case" / "scheduled" JobEventDomain values the
// Job runner writes — each mention turn gets its own fresh JobID, so there is
// no reserved sentinel to match on.
const EventTypeMention = "mention"

// JobRunLog records ONE invocation of an agent against a Case. Stored at
// workspaces/{WorkspaceID}/cases/{CaseID}/jobRuns/{JobID}/logs/{RunID}.
//
// Despite the "Job" name it holds every case-scoped agent run, not only
// TOML-configured Job runs: mention-triggered runs (casebound / threadcase)
// persist here too, each under its own fresh per-turn JobID and with
// EventType=EventTypeMention, so the case agent page lists them alongside
// Job runs through the same read path.
//
// Every identifier is held as a TOP-LEVEL scalar field (no nested Key
// struct) so that a Firestore -> BigQuery export yields a flat row that
// joins directly on WorkspaceID / CaseID / JobID / RunID / TraceID.
type JobRunLog struct {
	// Identifiers (all flat, all required, all populated on every write).
	WorkspaceID string
	CaseID      int64
	JobID       string
	RunID       string
	TraceID     string

	// Lifecycle.
	Stage     JobRunStage
	StartedAt time.Time
	EndedAt   time.Time // zero while RUNNING
	Error     string    // empty unless Stage == FAILED

	// Runtime identification (forward-compatible with plan-execute).
	// v1 always writes ExecutorKind="single_loop".
	ExecutorKind    string
	ExecutorVersion string

	// Provenance — copied from the triggering Event so a single Get tells
	// you why this Run happened.
	EventType      string
	EventTriggerAt time.Time

	// SystemPrompt is held once per Run, here, rather than inside every
	// LLMRequest event (it doesn't change turn-to-turn within a Run).
	// Truncated from the tail to MaxInlineBytes if longer.
	SystemPrompt string

	// Totals for the whole Run, summed over everything the run did (planner,
	// sub-agents and reflection alike). The per-call figures live on the
	// JobRunEvent timeline; these totals are accumulated by runtrace.Handler
	// and stamped onto the log by the run's owner right before Suspend /
	// Finish, so a consumer (the BigQuery export, the run detail UI) gets the
	// run's cost and size without reading the timeline.
	//
	// They accumulate ACROSS turns of an interactive Run: the suspending
	// turn persists its own totals, and the resumed turn adds to them (see
	// runtrace.AddRunTotals). Runs recorded before these fields existed
	// stay at zero — there is no backfill.
	InputTokens  int64
	OutputTokens int64
	// CacheCreationInputTokens / CacheReadInputTokens split out the prompt-cache
	// share of InputTokens, which already includes both. They exist because the
	// hit rate is not derivable from InputTokens alone, and because the two
	// halves are billed at different rates than an uncached input token — a
	// cache read costs a fraction of it, a cache write a premium over it.
	// Providers that report no cache usage leave both at zero, which is
	// indistinguishable from "the cache never hit".
	CacheCreationInputTokens int64
	CacheReadInputTokens     int64
	// LLMCallCount is the number of LLM calls the run made. It makes a zero
	// token total interpretable: zero calls means the run never reached the
	// model, whereas calls with zero tokens means the provider reported no
	// usage.
	LLMCallCount int64
	// ToolCallCount is the number of tool executions the run performed.
	// Together with LLMCallCount it gives the run's step count without
	// reading the event timeline.
	ToolCallCount int64
	// CostNanoUSD is what the run spent, in 1e-9 USD, priced at the rate of the
	// model it generated through. It is STORED rather than derived from the token
	// counts at read time: the price of a model is configuration and may be
	// corrected later, and a past run's cost is a fact about that run. It is also
	// the figure the run's budget was judged against.
	//
	// Runs recorded before this field existed stay at zero — there is no
	// backfill, because the model those runs used was not recorded either.
	CostNanoUSD int64
	// Model is the provider's own name for the model the run generated through
	// (e.g. "gemini-3.7-flash"), not the reference name the configuration calls
	// it by: this is the value that can be matched against a provider's billing.
	// Empty for a run recorded before the field existed.
	Model string

	// PendingInteraction is set ONLY while Stage == AWAITING_INPUT: it holds
	// the question put to the user and the Slack message coordinates needed
	// to update the form in place on resume. It MUST be nil in every other
	// stage (the resume path clears it). It is the entire persisted state a
	// suspend needs — no planexec plan snapshot is stored, because the
	// gollem conversation history (keyed by RunID) already carries the
	// sub-agent observations and the resume re-enters planexec at the
	// replan branch with a fresh budget.
	PendingInteraction *PendingInteraction

	// AgentProcessID and AgentAwaitKey name the suspended agentkit Process and
	// the await its answer must be delivered to. They are set alongside
	// PendingInteraction for a run on the durable agent runtime, and are empty for
	// a run driven by the in-process executor, which resumes by re-entering the
	// loop rather than by responding to a Process.
	//
	// They live here rather than being derived because the resume arrives out of
	// band, on an instance that never saw the run start: without the pair there is
	// nothing to call Kernel.Respond on, and the run would wait forever.
	AgentProcessID string
	AgentAwaitKey  string
}

// Validate enforces invariants on a JobRunLog. The repository calls this
// before every write (Create / Finish) so that a usecase bug that forgets
// to populate an identifier fails loudly at the first write instead of
// silently producing unattributable data.
func (l *JobRunLog) Validate() error {
	if l == nil {
		return goerr.New("job run log is nil")
	}
	if l.WorkspaceID == "" {
		return goerr.New("workspace id is empty")
	}
	if l.CaseID == 0 {
		return goerr.New("case id is zero")
	}
	if l.JobID == "" {
		return goerr.New("job id is empty")
	}
	if l.RunID == "" {
		return goerr.New("run id is empty")
	}
	if l.TraceID == "" {
		return goerr.New("trace id is empty")
	}
	if !l.Stage.IsValid() {
		return goerr.New("invalid stage", goerr.V("stage", string(l.Stage)))
	}
	if l.StartedAt.IsZero() {
		return goerr.New("started at is zero")
	}
	if l.ExecutorKind == "" {
		return goerr.New("executor kind is empty")
	}
	switch l.Stage {
	case JobRunStageRunning:
		if !l.EndedAt.IsZero() {
			return goerr.New("ended at must be zero while running")
		}
	case JobRunStageSuccess:
		if l.EndedAt.IsZero() {
			return goerr.New("ended at must be set on success")
		}
		if l.Error != "" {
			return goerr.New("error must be empty on success")
		}
	case JobRunStageFailed:
		if l.EndedAt.IsZero() {
			return goerr.New("ended at must be set on failure")
		}
	case JobRunStageAwaitingInput:
		if !l.EndedAt.IsZero() {
			return goerr.New("ended at must be zero while awaiting input")
		}
		if l.PendingInteraction == nil {
			return goerr.New("pending interaction is required while awaiting input")
		}
		if err := l.PendingInteraction.Validate(); err != nil {
			return goerr.Wrap(err, "pending interaction invalid")
		}
	}
	// PendingInteraction is meaningful only while suspended; carrying it in
	// any other stage signals a resume that forgot to clear it.
	if l.Stage != JobRunStageAwaitingInput && l.PendingInteraction != nil {
		return goerr.New("pending interaction must be nil unless awaiting input",
			goerr.V("stage", string(l.Stage)))
	}
	if len(l.SystemPrompt) > MaxInlineBytes {
		return goerr.New("system prompt exceeds MaxInlineBytes (truncate before save)",
			goerr.V("len", len(l.SystemPrompt)))
	}
	// The run totals are monotonic counters; a negative value means an
	// accumulator was mis-wired (e.g. a subtraction, or a provider figure
	// coerced from an unsigned type that wrapped).
	if l.InputTokens < 0 {
		return goerr.New("input tokens is negative", goerr.V("input_tokens", l.InputTokens))
	}
	if l.OutputTokens < 0 {
		return goerr.New("output tokens is negative", goerr.V("output_tokens", l.OutputTokens))
	}
	if l.CacheCreationInputTokens < 0 {
		return goerr.New("cache creation input tokens is negative",
			goerr.V("cache_creation_input_tokens", l.CacheCreationInputTokens))
	}
	if l.CostNanoUSD < 0 {
		return goerr.New("cost is negative", goerr.V("cost_nano_usd", l.CostNanoUSD))
	}
	if l.CacheReadInputTokens < 0 {
		return goerr.New("cache read input tokens is negative",
			goerr.V("cache_read_input_tokens", l.CacheReadInputTokens))
	}
	if l.LLMCallCount < 0 {
		return goerr.New("llm call count is negative", goerr.V("llm_call_count", l.LLMCallCount))
	}
	if l.ToolCallCount < 0 {
		return goerr.New("tool call count is negative", goerr.V("tool_call_count", l.ToolCallCount))
	}
	return nil
}

// pendingInteractionItemType enumerates the answer-control types a
// PendingInteractionItem may carry. They mirror the host-neutral
// interaction.ItemType values; the persisted form is a plain string so the
// domain layer does not depend on pkg/agent/interaction.
const (
	pendingInteractionSelect      = "select"
	pendingInteractionMultiSelect = "multi_select"
	pendingInteractionFreeText    = "free_text"
)

// PendingInteraction is the persisted snapshot of a question put to the
// user while an interactive Run is suspended. It lives on the run's
// JobRunLog (Stage=AWAITING_INPUT). The shape mirrors the host-neutral
// interaction.Request, but is defined here (domain layer) so persistence
// does not depend on pkg/agent/interaction; the Job host converts at the
// boundary.
type PendingInteraction struct {
	// PostedChannelID / PostedMessageTS locate the Slack question form so
	// the resume path can update it in place to an "answered" view.
	PostedChannelID string
	PostedMessageTS string

	// Reason is the shared rationale rendered once above the items.
	Reason string

	// Items is the ordered list of questions (1..5).
	Items []PendingInteractionItem
}

// PendingInteractionItem is one question within a PendingInteraction.
type PendingInteractionItem struct {
	ID      string
	Text    string
	Type    string // select | multi_select | free_text
	Options []string
}

// Validate enforces the same invariants the host-neutral interaction.Request
// enforces, so a snapshot that round-trips through Firestore stays well
// formed. Slack coordinates are required because the resume path must locate
// the form to update it.
func (p *PendingInteraction) Validate() error {
	if p == nil {
		return goerr.New("pending interaction is nil")
	}
	if p.PostedChannelID == "" {
		return goerr.New("pending interaction posted channel id is empty")
	}
	if p.PostedMessageTS == "" {
		return goerr.New("pending interaction posted message ts is empty")
	}
	if len(p.Items) == 0 {
		return goerr.New("pending interaction has no items")
	}
	if len(p.Items) > 5 {
		return goerr.New("pending interaction has too many items",
			goerr.V("items", len(p.Items)))
	}
	seen := make(map[string]struct{}, len(p.Items))
	for i := range p.Items {
		it := p.Items[i]
		if it.ID == "" {
			return goerr.New("pending interaction item id is empty", goerr.V("index", i))
		}
		if _, dup := seen[it.ID]; dup {
			return goerr.New("duplicate pending interaction item id", goerr.V("id", it.ID))
		}
		seen[it.ID] = struct{}{}
		if it.Text == "" {
			return goerr.New("pending interaction item text is empty", goerr.V("id", it.ID))
		}
		switch it.Type {
		case pendingInteractionSelect, pendingInteractionMultiSelect:
			if len(it.Options) < 2 {
				return goerr.New("select item needs at least two options", goerr.V("id", it.ID))
			}
		case pendingInteractionFreeText:
			// Options ignored for free_text.
		default:
			return goerr.New("invalid pending interaction item type",
				goerr.V("id", it.ID), goerr.V("type", it.Type))
		}
	}
	return nil
}

// JobRunEventKind enumerates the per-call event types appended during a
// Run. Each maps to a specific gollem trace.Handler hook boundary:
//
//   - LLM_REQUEST  : input snapshot captured at EndLLMCall
//   - LLM_RESPONSE : output snapshot captured at EndLLMCall
//   - TOOL_CALL    : single tool execution captured at EndToolExec
//   - RUN_ERROR    : terminal failure emitted by JobRunner via EmitRunError
type JobRunEventKind string

const (
	JobRunEventKindLLMRequest  JobRunEventKind = "LLM_REQUEST"
	JobRunEventKindLLMResponse JobRunEventKind = "LLM_RESPONSE"
	JobRunEventKindToolCall    JobRunEventKind = "TOOL_CALL"
	JobRunEventKindRunError    JobRunEventKind = "RUN_ERROR"
)

// IsValid reports whether the kind is a known enum member.
func (k JobRunEventKind) IsValid() bool {
	switch k {
	case JobRunEventKindLLMRequest,
		JobRunEventKindLLMResponse,
		JobRunEventKindToolCall,
		JobRunEventKindRunError:
		return true
	default:
		return false
	}
}

// String returns the string form for logging.
func (k JobRunEventKind) String() string { return string(k) }

// JobRunEvent is one entry in the per-Run timeline. Stored at
// jobRuns/{JobID}/logs/{RunID}/events/{Sequence}. Identifiers are flat
// for BigQuery-friendliness; TraceID is duplicated here so trace-level
// analytics can group events without joining back to the log.
type JobRunEvent struct {
	// Identifiers (flat, all populated on every write).
	WorkspaceID string
	CaseID      int64
	JobID       string
	RunID       string
	TraceID     string

	// EventID is the doc ID of this event. It is a UUIDv7 string,
	// chosen for Firestore-console readability (the doc ID surfaces a
	// millisecond timestamp prefix) and global uniqueness. doc IDs are
	// NOT relied on for strict ordering — `Sequence` is the
	// authoritative monotonic order.
	EventID string

	// Position.
	// Sequence is the authoritative monotonic order within a Run. It is
	// int64 (not uint64) because the Firestore SDK rejects uint64. The
	// value space is still effectively unbounded for this workload
	// (max int64 = 9.2e18 events per Run). List queries MUST OrderBy
	// "Sequence" — doc ID order may diverge under clock skew.
	Sequence int64
	// OccurredAt is the time of the traced call BOUNDARY, taken from the
	// runtrace handler's clock — not the time the record was appended, and
	// NOT the time the call started. Every kind stamps the moment the handler
	// observed the call finish, so LLM_REQUEST and LLM_RESPONSE for one call
	// carry the SAME completion timestamp.
	//
	// Latency analysis therefore must NOT use the gap between those two
	// records: it only measures how long the two appends took. The measured
	// call latency lives in the payloads — LLMResponsePayload.DurationMs, and
	// ToolCallPayload.StartedAt / EndedAt.
	OccurredAt time.Time
	Kind       JobRunEventKind

	// ParentSequence links a child event to its parent. Currently used
	// by ToolCall events to point back at the LLMResponse whose tool_use
	// they implement. Zero means top-level (LLMRequest / LLMResponse /
	// RunError are always top-level).
	ParentSequence int64

	// Forward-compatible runtime tagging. v1 SingleLoopJobExecutor emits
	// Phase="execute" and AgentLabel="" for every event. A future
	// plan-execute runtime may emit Phase="plan" / "execute" / "review"
	// and AgentLabel="planner" / "executor" / etc.
	Phase      string
	AgentLabel string

	// ProcessID names the agentkit Process whose claim recorded this event.
	//
	// It is what makes a sub-agent's calls distinguishable from the planner's. On
	// the durable runtime each sub-agent is a separate Process driven by its own
	// claim, and every claim installs its own Handler — so a run's timeline
	// interleaves the planner's calls with those of up to five children and,
	// without this, carries nothing to tell them apart. AgentLabel was meant to
	// (see the comment above) but no production path ever set it: the label is a
	// property the handler would have to be told, while the Process id is one the
	// claim already holds.
	//
	// With it, what one sub-agent actually cost is the sum over its events, which
	// is the figure an operator needs to judge whether a task's budget allocation
	// was reasonable.
	//
	// Empty for an event written before this field existed, and for the
	// in-process Job executor, which drives no child Processes.
	ProcessID string

	// Payload (exactly one is non-nil and matches Kind).
	LLMRequest  *LLMRequestPayload
	LLMResponse *LLMResponsePayload
	ToolCall    *ToolCallPayload
	RunError    *RunErrorPayload
}

const phaseLabelMaxLen = 64

// Validate enforces invariants on a JobRunEvent. The sink calls this
// before every Append so that a payload-kind mismatch surfaces as an
// error at the boundary instead of producing unreadable docs.
func (e *JobRunEvent) Validate() error {
	if e == nil {
		return goerr.New("job run event is nil")
	}
	if e.WorkspaceID == "" {
		return goerr.New("workspace id is empty")
	}
	if e.CaseID == 0 {
		return goerr.New("case id is zero")
	}
	if e.JobID == "" {
		return goerr.New("job id is empty")
	}
	if e.RunID == "" {
		return goerr.New("run id is empty")
	}
	if e.TraceID == "" {
		return goerr.New("trace id is empty")
	}
	if e.EventID == "" {
		return goerr.New("event id is empty")
	}
	if e.Sequence == 0 {
		return goerr.New("sequence is zero")
	}
	if e.OccurredAt.IsZero() {
		return goerr.New("occurred at is zero")
	}
	if !e.Kind.IsValid() {
		return goerr.New("invalid kind", goerr.V("kind", string(e.Kind)))
	}
	if len(e.Phase) > phaseLabelMaxLen {
		return goerr.New("phase exceeds cap", goerr.V("len", len(e.Phase)))
	}
	if len(e.AgentLabel) > phaseLabelMaxLen {
		return goerr.New("agent label exceeds cap", goerr.V("len", len(e.AgentLabel)))
	}

	// Kind <-> payload pointer exclusivity. Exactly one payload must be
	// populated and it must match the declared Kind.
	populated := 0
	if e.LLMRequest != nil {
		populated++
	}
	if e.LLMResponse != nil {
		populated++
	}
	if e.ToolCall != nil {
		populated++
	}
	if e.RunError != nil {
		populated++
	}
	if populated != 1 {
		return goerr.New("exactly one payload pointer must be set",
			goerr.V("populated", populated),
			goerr.V("kind", string(e.Kind)))
	}
	switch e.Kind {
	case JobRunEventKindLLMRequest:
		if e.LLMRequest == nil {
			return goerr.New("LLMRequest payload required for kind LLM_REQUEST")
		}
	case JobRunEventKindLLMResponse:
		if e.LLMResponse == nil {
			return goerr.New("LLMResponse payload required for kind LLM_RESPONSE")
		}
	case JobRunEventKindToolCall:
		if e.ToolCall == nil {
			return goerr.New("ToolCall payload required for kind TOOL_CALL")
		}
		if e.ParentSequence == 0 {
			return goerr.New("ToolCall must reference a parent LLMResponse via ParentSequence")
		}
		if e.ParentSequence >= e.Sequence {
			return goerr.New("ParentSequence must be earlier than Sequence",
				goerr.V("parent", e.ParentSequence), goerr.V("seq", e.Sequence))
		}
	case JobRunEventKindRunError:
		if e.RunError == nil {
			return goerr.New("RunError payload required for kind RUN_ERROR")
		}
	}
	return nil
}

// LLMRequestPayload captures the input sent to the LLM API in one call,
// except the system prompt (which lives on JobRunLog because it doesn't
// change turn-to-turn). Maps to gollem trace.LLMRequest + LLMCallData.Model.
type LLMRequestPayload struct {
	Model string // LLMCallData.Model
	// ConversationID identifies the conversation this call was made in. Every
	// LLM_REQUEST of one conversation carries the same value, which is what
	// lets a consumer group the partial Messages below back into one list. It
	// is empty on records written before the field existed, and on those
	// Messages is always the whole request, so nothing needs grouping.
	ConversationID string
	// MessagesPrefixLen is how many leading messages of this conversation were
	// already recorded by earlier events. Messages holds only what follows.
	//
	// A conversation grows by appending, so recording the whole message list on
	// every call stores the same messages once per call: an investigation of N
	// calls stores O(N^2) bytes, and job_run_events is by far the largest table
	// the BigQuery export produces. A consumer that wants the full request
	// concatenates, in Sequence order, the Messages of the earlier events
	// carrying the same ConversationID.
	//
	// Zero means Messages is the whole request — either the conversation's
	// first call, or one whose history no longer extended what was recorded
	// (the recorder detects that and re-records in full rather than emitting a
	// diff that would lose messages).
	MessagesPrefixLen int
	Messages          []LLMMessage // LLMRequest.Messages (see MessagesPrefixLen)
	// Tools is recorded on the first event of a conversation and left empty on
	// the following ones, which re-send the same set unchanged. It is recorded
	// again whenever the set actually differs.
	Tools []LLMToolSpec // LLMRequest.Tools (name + description only)
}

// LLMResponsePayload captures one assistant response. gollem returns
// texts and function calls as separate arrays (no interleaving order
// info), so this payload mirrors that shape rather than fabricating an
// ordering we cannot observe.
type LLMResponsePayload struct {
	Model         string            // echoed back (LLMCallData.Model)
	Texts         []string          // LLMResponse.Texts
	FunctionCalls []LLMFunctionCall // LLMResponse.FunctionCalls
	InputTokens   int64             // LLMCallData.InputTokens (total, cache included)
	OutputTokens  int64             // LLMCallData.OutputTokens
	// Prompt-cache share of InputTokens for this one call. Zero when the
	// provider reported no cache usage. See JobRunLog for why the split is
	// kept rather than derived.
	CacheCreationInputTokens int64 // LLMCallData.CacheCreationInputTokens
	CacheReadInputTokens     int64 // LLMCallData.CacheReadInputTokens
	// DurationMs is the measured wall-clock of the provider call, taken
	// around it by the runtrace handler (StartLLMCall → EndLLMCall). This is
	// the authoritative latency of the call; the event's OccurredAt is a
	// completion timestamp and cannot be differenced to obtain it.
	DurationMs int64
}

// LLMFunctionCall mirrors gollem trace.FunctionCall.
type LLMFunctionCall struct {
	ID            string // provider-issued id
	Name          string
	ArgumentsJSON string // raw JSON of trace.FunctionCall.Arguments
}

// LLMMessage models one turn in the conversation history sent to the LLM.
// Mirrors gollem trace.Message.
type LLMMessage struct {
	Role     string
	Contents []LLMContentBlock
}

// LLMContentBlock is one chunk inside a message. Mirrors gollem
// trace.MessageContent — fields are populated only when relevant to Type.
type LLMContentBlock struct {
	Type string // "text" / "tool_call" / "tool_response" / "reasoning" / "image" / etc.

	Text string // text / reasoning

	// tool_call
	ID            string
	Name          string
	ArgumentsJSON string

	// tool_response
	ToolCallID string
	ResultJSON string

	// image / pdf / document / file
	MediaType string
	URL       string
	Title     string
}

// LLMToolSpec mirrors gollem trace.ToolSpec.
type LLMToolSpec struct {
	Name        string
	Description string
}

// ToolCallPayload is the full record of one tool execution. Maps to
// gollem trace.ToolExecData plus wall-clock timestamps captured by the
// handler at Start/End boundaries.
type ToolCallPayload struct {
	ToolName string

	ArgumentsJSON string // raw JSON of trace.ToolExecData.Args
	ResultJSON    string // raw JSON of trace.ToolExecData.Result; empty on pure error

	IsError      bool
	ErrorMessage string // trace.ToolExecData.Error when IsError

	// StartedAt / EndedAt bracket the tool execution itself, measured by the
	// runtrace handler (StartToolExec → EndToolExec). Their difference is the
	// execution's real latency; the event's OccurredAt equals EndedAt and
	// carries no separate information.
	StartedAt time.Time
	EndedAt   time.Time
}

// RunErrorPayload is the terminal log entry on a FAILED Run, emitted by
// JobRunner via the handler's EmitRunError API.
type RunErrorPayload struct {
	Stage   string // "prepare" / "execute" / "finish"
	Message string
}

// JobRunFailure is a rule Job's retry state after a failed attempt, stored by
// JobRunRepository.RecordRuleFailure together with the FAILED outcome. See
// JobRun.FailureStreak for what each field means.
type JobRunFailure struct {
	Streak  int64
	At      time.Time
	Stopped bool
}
