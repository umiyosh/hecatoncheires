package firestore

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/m-mizutani/goerr/v2"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
)

const (
	jobRunsCollection      = "jobRuns"
	jobRunLogsCollection   = "logs"
	jobRunEventsCollection = "events"
	// jobRunCountersCollection holds a run's storage-only counters as a
	// subcollection, rather than encoding them into a document name.
	jobRunCountersCollection = "counters"
	// jobRunEventCounterDoc is the JobRunEvent Sequence allocator.
	jobRunEventCounterDoc = "events"
)

type jobRunRepository struct {
	client *firestore.Client
}

var _ interfaces.JobRunRepository = &jobRunRepository{}

func newJobRunRepository(client *firestore.Client) *jobRunRepository {
	return &jobRunRepository{client: client}
}

func (r *jobRunRepository) doc(key model.JobRunKey) *firestore.DocumentRef {
	return r.client.
		Collection("workspaces").Doc(key.WorkspaceID).
		Collection("cases").Doc(fmt.Sprintf("%d", key.CaseID)).
		Collection(jobRunsCollection).Doc(key.JobID)
}

func (r *jobRunRepository) Get(ctx context.Context, key model.JobRunKey) (*model.JobRun, error) {
	if err := key.Validate(); err != nil {
		return nil, goerr.Wrap(err, "invalid job run key")
	}
	snap, err := r.doc(key).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, goerr.Wrap(interfaces.ErrJobRunNotFound, "job run not found",
				goerr.V("workspace_id", key.WorkspaceID),
				goerr.V("case_id", key.CaseID),
				goerr.V("job_id", key.JobID))
		}
		return nil, goerr.Wrap(err, "failed to get job run",
			goerr.V("workspace_id", key.WorkspaceID),
			goerr.V("case_id", key.CaseID),
			goerr.V("job_id", key.JobID))
	}
	var run model.JobRun
	if err := snap.DataTo(&run); err != nil {
		return nil, goerr.Wrap(err, "failed to decode job run")
	}
	// Identity fields are restored from path so they survive even if a
	// historical doc was written before the model was flattened.
	run.WorkspaceID = key.WorkspaceID
	run.CaseID = key.CaseID
	run.JobID = key.JobID
	return &run, nil
}

func (r *jobRunRepository) ListByCase(ctx context.Context, workspaceID string, caseID int64) ([]*model.JobRun, error) {
	if workspaceID == "" {
		return nil, goerr.New("workspace id is empty")
	}
	if caseID == 0 {
		return nil, goerr.New("case id is zero")
	}
	// A single Firestore subcollection query — the storage layout
	// (workspaces/{ws}/cases/{c}/jobRuns) already gives us a natural
	// per-case scope. The scanner calls this once per OPEN case; cross-
	// case access patterns simply do not exist for JobRun.
	caseDoc := r.client.
		Collection("workspaces").Doc(workspaceID).
		Collection("cases").Doc(fmt.Sprintf("%d", caseID))
	iter := caseDoc.Collection(jobRunsCollection).Documents(ctx)
	defer iter.Stop()

	var runs []*model.JobRun
	for {
		snap, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, goerr.Wrap(err, "failed to iterate job runs",
				goerr.V("workspace_id", workspaceID),
				goerr.V("case_id", caseID))
		}
		var run model.JobRun
		if err := snap.DataTo(&run); err != nil {
			return nil, goerr.Wrap(err, "failed to decode job run",
				goerr.V("doc_path", snap.Ref.Path))
		}
		run.WorkspaceID = workspaceID
		run.CaseID = caseID
		run.JobID = snap.Ref.ID
		runs = append(runs, &run)
	}
	return runs, nil
}

func (r *jobRunRepository) TryAcquireLease(ctx context.Context, key model.JobRunKey, now time.Time, leaseDuration time.Duration) (bool, error) {
	if err := key.Validate(); err != nil {
		return false, goerr.Wrap(err, "invalid job run key")
	}
	if leaseDuration <= 0 {
		return false, goerr.New("lease duration must be positive",
			goerr.V("lease_duration", leaseDuration))
	}
	docRef := r.doc(key)
	var acquired bool
	err := r.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		acquired = false
		snap, err := tx.Get(docRef)
		if err != nil && status.Code(err) != codes.NotFound {
			return goerr.Wrap(err, "tx get job run")
		}
		var run model.JobRun
		if err == nil {
			if err := snap.DataTo(&run); err != nil {
				return goerr.Wrap(err, "decode existing job run")
			}
			if run.IsLeased(now) {
				return nil
			}
		}
		// Always stamp identity onto the doc — covers both fresh creates
		// and re-acquires of historical docs that were written before
		// the model was flattened.
		run.WorkspaceID = key.WorkspaceID
		run.CaseID = key.CaseID
		run.JobID = key.JobID
		run.LeaseUntil = now.Add(leaseDuration)
		if err := tx.Set(docRef, &run); err != nil {
			return goerr.Wrap(err, "tx set job run")
		}
		acquired = true
		return nil
	})
	if err != nil {
		return false, goerr.Wrap(err, "TryAcquireLease",
			goerr.V("workspace_id", key.WorkspaceID),
			goerr.V("case_id", key.CaseID),
			goerr.V("job_id", key.JobID))
	}
	return acquired, nil
}

func (r *jobRunRepository) ReleaseLease(ctx context.Context, key model.JobRunKey) error {
	if err := key.Validate(); err != nil {
		return goerr.Wrap(err, "invalid job run key")
	}
	docRef := r.doc(key)
	return r.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(docRef)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return nil
			}
			return goerr.Wrap(err, "tx get job run")
		}
		var run model.JobRun
		if err := snap.DataTo(&run); err != nil {
			return goerr.Wrap(err, "decode existing job run")
		}
		run.WorkspaceID = key.WorkspaceID
		run.CaseID = key.CaseID
		run.JobID = key.JobID
		run.LeaseUntil = time.Time{}
		if err := tx.Set(docRef, &run); err != nil {
			return goerr.Wrap(err, "tx set job run")
		}
		return nil
	})
}

func (r *jobRunRepository) RecordRun(ctx context.Context, key model.JobRunKey, status_ model.JobRunStatus, lastRunAt time.Time, runID, traceID, errMsg string) error {
	if err := key.Validate(); err != nil {
		return goerr.Wrap(err, "invalid job run key")
	}
	if !status_.IsValid() {
		return goerr.New("invalid job run status",
			goerr.V("status", string(status_)))
	}
	docRef := r.doc(key)
	return r.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(docRef)
		var run model.JobRun
		switch {
		case err == nil:
			if decErr := snap.DataTo(&run); decErr != nil {
				return goerr.Wrap(decErr, "decode existing job run")
			}
		case status.Code(err) == codes.NotFound:
			// fresh record
		default:
			return goerr.Wrap(err, "tx get job run")
		}
		run.WorkspaceID = key.WorkspaceID
		run.CaseID = key.CaseID
		run.JobID = key.JobID
		run.LastRunAt = lastRunAt
		run.LastStatus = status_
		run.LastError = errMsg
		run.LastRunID = runID
		run.LastTraceID = traceID
		if status_ == model.JobRunStatusSuccess {
			// Read and written in one transaction, so two runs finishing at
			// once cannot both add to the same starting value.
			run.RunCount++
			run.FailureStreak = 0
			run.LastFailedAt = time.Time{}
			run.Stopped = false
		}
		run.LeaseUntil = time.Time{}
		// A terminal run is no longer awaiting input; clear any suspension.
		run.SuspendedRunID = ""
		run.SuspendedAt = time.Time{}
		if err := tx.Set(docRef, &run); err != nil {
			return goerr.Wrap(err, "tx set job run")
		}
		return nil
	})
}

func (r *jobRunRepository) SetFailureStreak(ctx context.Context, key model.JobRunKey, streak int64, lastFailedAt time.Time, stopped bool) error {
	if err := key.Validate(); err != nil {
		return goerr.Wrap(err, "invalid job run key")
	}
	docRef := r.doc(key)
	return r.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(docRef)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return goerr.Wrap(interfaces.ErrJobRunNotFound, "job run not found")
			}
			return goerr.Wrap(err, "tx get job run")
		}
		var run model.JobRun
		if decErr := snap.DataTo(&run); decErr != nil {
			return goerr.Wrap(decErr, "decode existing job run")
		}
		run.FailureStreak = streak
		run.LastFailedAt = lastFailedAt
		run.Stopped = stopped
		if err := tx.Set(docRef, &run); err != nil {
			return goerr.Wrap(err, "tx set job run")
		}
		return nil
	})
}

func (r *jobRunRepository) Suspend(ctx context.Context, key model.JobRunKey, runID string, suspendedAt time.Time) error {
	if err := key.Validate(); err != nil {
		return goerr.Wrap(err, "invalid job run key")
	}
	if runID == "" {
		return goerr.New("run id is empty")
	}
	docRef := r.doc(key)
	return r.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(docRef)
		var run model.JobRun
		switch {
		case err == nil:
			if decErr := snap.DataTo(&run); decErr != nil {
				return goerr.Wrap(decErr, "decode existing job run")
			}
		case status.Code(err) == codes.NotFound:
			// fresh record
		default:
			return goerr.Wrap(err, "tx get job run")
		}
		run.WorkspaceID = key.WorkspaceID
		run.CaseID = key.CaseID
		run.JobID = key.JobID
		run.SuspendedRunID = runID
		run.SuspendedAt = suspendedAt
		// Release the lease: a human wait can outlast any lease, so the
		// suspension marker (not the lease) guards against double-starting.
		run.LeaseUntil = time.Time{}
		if err := tx.Set(docRef, &run); err != nil {
			return goerr.Wrap(err, "tx set job run")
		}
		return nil
	})
}

// --- JobRunLog ---------------------------------------------------------

type jobRunLogRepository struct {
	client *firestore.Client
}

var _ interfaces.JobRunLogRepository = &jobRunLogRepository{}

func newJobRunLogRepository(client *firestore.Client) *jobRunLogRepository {
	return &jobRunLogRepository{client: client}
}

func (r *jobRunLogRepository) doc(key model.JobRunKey, runID string) *firestore.DocumentRef {
	return r.client.
		Collection("workspaces").Doc(key.WorkspaceID).
		Collection("cases").Doc(fmt.Sprintf("%d", key.CaseID)).
		Collection(jobRunsCollection).Doc(key.JobID).
		Collection(jobRunLogsCollection).Doc(runID)
}

func (r *jobRunLogRepository) Create(ctx context.Context, log *model.JobRunLog) error {
	if err := log.Validate(); err != nil {
		return goerr.Wrap(err, "invalid job run log")
	}
	key := model.JobRunKey{WorkspaceID: log.WorkspaceID, CaseID: log.CaseID, JobID: log.JobID}
	if _, err := r.doc(key, log.RunID).Create(ctx, log); err != nil {
		if status.Code(err) == codes.AlreadyExists {
			return goerr.Wrap(interfaces.ErrJobRunLogExists, "job run log already exists",
				goerr.V("workspace_id", log.WorkspaceID),
				goerr.V("case_id", log.CaseID),
				goerr.V("job_id", log.JobID),
				goerr.V("run_id", log.RunID))
		}
		return goerr.Wrap(err, "create job run log",
			goerr.V("run_id", log.RunID))
	}
	return nil
}

// setExistingLog writes log only if its document already exists, returning
// ErrJobRunLogNotFound otherwise. Finish / Suspend / Resume all transition a
// log that Create must have written first; a plain Set (upsert) would silently
// resurrect a run that was never created (or was deleted) instead of failing
// loudly, which is exactly how the memory and Firestore backends diverged. The
// existence check and the write run in one transaction so they stay atomic
// against a concurrent delete.
func (r *jobRunLogRepository) setExistingLog(ctx context.Context, log *model.JobRunLog, op string) error {
	key := model.JobRunKey{WorkspaceID: log.WorkspaceID, CaseID: log.CaseID, JobID: log.JobID}
	ref := r.doc(key, log.RunID)
	return r.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		if _, err := tx.Get(ref); err != nil {
			if status.Code(err) == codes.NotFound {
				return goerr.Wrap(interfaces.ErrJobRunLogNotFound, "job run log not found",
					goerr.V("op", op), goerr.V("run_id", log.RunID))
			}
			return goerr.Wrap(err, "get job run log", goerr.V("op", op), goerr.V("run_id", log.RunID))
		}
		if err := tx.Set(ref, log); err != nil {
			return goerr.Wrap(err, "write job run log", goerr.V("op", op), goerr.V("run_id", log.RunID))
		}
		return nil
	})
}

func (r *jobRunLogRepository) Finish(ctx context.Context, log *model.JobRunLog) error {
	if err := log.Validate(); err != nil {
		return goerr.Wrap(err, "invalid job run log")
	}
	if log.Stage == model.JobRunStageRunning {
		return goerr.New("Finish must transition out of RUNNING")
	}
	return r.setExistingLog(ctx, log, "Finish")
}

func (r *jobRunLogRepository) Suspend(ctx context.Context, log *model.JobRunLog) error {
	if err := log.Validate(); err != nil {
		return goerr.Wrap(err, "invalid job run log")
	}
	if log.Stage != model.JobRunStageAwaitingInput {
		return goerr.New("Suspend requires stage AWAITING_INPUT",
			goerr.V("stage", string(log.Stage)))
	}
	return r.setExistingLog(ctx, log, "Suspend")
}

func (r *jobRunLogRepository) Resume(ctx context.Context, log *model.JobRunLog) error {
	if err := log.Validate(); err != nil {
		return goerr.Wrap(err, "invalid job run log")
	}
	if log.Stage != model.JobRunStageRunning {
		return goerr.New("Resume requires stage RUNNING",
			goerr.V("stage", string(log.Stage)))
	}
	return r.setExistingLog(ctx, log, "Resume")
}

func (r *jobRunLogRepository) Get(ctx context.Context, key model.JobRunKey, runID string) (*model.JobRunLog, error) {
	if err := key.Validate(); err != nil {
		return nil, goerr.Wrap(err, "invalid job run key")
	}
	if runID == "" {
		return nil, goerr.New("run id is empty")
	}
	snap, err := r.doc(key, runID).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, goerr.Wrap(interfaces.ErrJobRunLogNotFound, "job run log not found",
				goerr.V("workspace_id", key.WorkspaceID),
				goerr.V("case_id", key.CaseID),
				goerr.V("job_id", key.JobID),
				goerr.V("run_id", runID))
		}
		return nil, goerr.Wrap(err, "get job run log",
			goerr.V("run_id", runID))
	}
	var log model.JobRunLog
	if err := snap.DataTo(&log); err != nil {
		return nil, goerr.Wrap(err, "decode job run log")
	}
	// Identity from path (defensive; the doc itself should carry them too).
	log.WorkspaceID = key.WorkspaceID
	log.CaseID = key.CaseID
	log.JobID = key.JobID
	log.RunID = runID
	return &log, nil
}

func (r *jobRunLogRepository) List(ctx context.Context, key model.JobRunKey, limit int) ([]*model.JobRunLog, error) {
	if err := key.Validate(); err != nil {
		return nil, goerr.Wrap(err, "invalid job run key")
	}
	q := r.client.
		Collection("workspaces").Doc(key.WorkspaceID).
		Collection("cases").Doc(fmt.Sprintf("%d", key.CaseID)).
		Collection(jobRunsCollection).Doc(key.JobID).
		Collection(jobRunLogsCollection).
		OrderBy("StartedAt", firestore.Desc)
	if limit > 0 {
		q = q.Limit(limit)
	}
	iter := q.Documents(ctx)
	defer iter.Stop()

	var out []*model.JobRunLog
	for {
		snap, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, goerr.Wrap(err, "iterate job run logs",
				goerr.V("workspace_id", key.WorkspaceID),
				goerr.V("case_id", key.CaseID),
				goerr.V("job_id", key.JobID))
		}
		var log model.JobRunLog
		if err := snap.DataTo(&log); err != nil {
			return nil, goerr.Wrap(err, "decode job run log",
				goerr.V("doc_path", snap.Ref.Path))
		}
		log.WorkspaceID = key.WorkspaceID
		log.CaseID = key.CaseID
		log.JobID = key.JobID
		log.RunID = snap.Ref.ID
		out = append(out, &log)
	}
	return out, nil
}

// --- JobRunEvent -------------------------------------------------------

type jobRunEventRepository struct {
	client *firestore.Client
}

var _ interfaces.JobRunEventRepository = &jobRunEventRepository{}

func newJobRunEventRepository(client *firestore.Client) *jobRunEventRepository {
	return &jobRunEventRepository{client: client}
}

// doc returns the DocumentRef for one JobRunEvent, keyed by eventID
// (a UUIDv7 supplied by the caller via JobRunEvent.EventID). doc IDs
// are NOT used for ordering — List queries OrderBy("Sequence").
func (r *jobRunEventRepository) doc(key model.JobRunKey, runID, eventID string) *firestore.DocumentRef {
	return r.client.
		Collection("workspaces").Doc(key.WorkspaceID).
		Collection("cases").Doc(fmt.Sprintf("%d", key.CaseID)).
		Collection(jobRunsCollection).Doc(key.JobID).
		Collection(jobRunLogsCollection).Doc(runID).
		Collection(jobRunEventsCollection).Doc(eventID)
}

func (r *jobRunEventRepository) Append(ctx context.Context, ev *model.JobRunEvent) error {
	if err := ev.Validate(); err != nil {
		return goerr.Wrap(err, "invalid job run event")
	}
	key := model.JobRunKey{WorkspaceID: ev.WorkspaceID, CaseID: ev.CaseID, JobID: ev.JobID}
	if _, err := r.doc(key, ev.RunID, ev.EventID).Create(ctx, ev); err != nil {
		if status.Code(err) == codes.AlreadyExists {
			return goerr.Wrap(interfaces.ErrJobRunEventExists, "job run event already exists",
				goerr.V("run_id", ev.RunID),
				goerr.V("event_id", ev.EventID))
		}
		return goerr.Wrap(err, "append job run event",
			goerr.V("run_id", ev.RunID),
			goerr.V("event_id", ev.EventID),
			goerr.V("sequence", ev.Sequence))
	}
	return nil
}

// eventCounter is the per-run Sequence allocator's stored state.
//
// It is NOT a mirror of a domain model — there is no JobRunEvent counter in the
// domain — so it carries no converter and no risk of drifting from one. It is
// storage-only state, which is why it lives here rather than as a field on
// JobRunLog: putting it on the log would make every log write a contender for
// the same document as every event append.
type eventCounter struct {
	Next int64
}

// eventSeqDoc is the run's Sequence counter. A subcollection under the run log
// rather than an underscore-joined name, per the Firestore naming policy.
func (r *jobRunEventRepository) eventSeqDoc(key model.JobRunKey, runID string) *firestore.DocumentRef {
	return r.client.
		Collection("workspaces").Doc(key.WorkspaceID).
		Collection("cases").Doc(fmt.Sprintf("%d", key.CaseID)).
		Collection(jobRunsCollection).Doc(key.JobID).
		Collection(jobRunLogsCollection).Doc(runID).
		Collection(jobRunCountersCollection).Doc(jobRunEventCounterDoc)
}

// eventsQuery is the run's event collection, which both List and the
// highest-Sequence lookup read.
func (r *jobRunEventRepository) eventsQuery(key model.JobRunKey, runID string) firestore.Query {
	return r.client.
		Collection("workspaces").Doc(key.WorkspaceID).
		Collection("cases").Doc(fmt.Sprintf("%d", key.CaseID)).
		Collection(jobRunsCollection).Doc(key.JobID).
		Collection(jobRunLogsCollection).Doc(runID).
		Collection(jobRunEventsCollection).
		Query
}

// highestSequenceInTx returns the largest Sequence already stored for the run, or
// 0 when it has no events.
//
// Ordering on Sequence alone uses the automatic single-field index, so this adds
// no composite index (which the project's Firestore policy prohibits).
func (r *jobRunEventRepository) highestSequenceInTx(
	tx *firestore.Transaction, key model.JobRunKey, runID string,
) (int64, error) {
	iter := tx.Documents(r.eventsQuery(key, runID).OrderBy("Sequence", firestore.Desc).Limit(1))
	defer iter.Stop()

	snap, err := iter.Next()
	if err == iterator.Done {
		return 0, nil
	}
	if err != nil {
		return 0, goerr.Wrap(err, "read the highest job run event sequence",
			goerr.V("run_id", runID))
	}
	var ev model.JobRunEvent
	if derr := snap.DataTo(&ev); derr != nil {
		return 0, goerr.Wrap(derr, "decode the highest job run event",
			goerr.V("run_id", runID))
	}
	return ev.Sequence, nil
}

// AppendNext allocates the Sequence and writes the event in one transaction, so
// two instances appending to the same run cannot receive the same number.
//
// Firestore requires every read in a transaction to precede every write, which
// is why the counter is read first and both documents are written after.
func (r *jobRunEventRepository) AppendNext(ctx context.Context, ev *model.JobRunEvent) error {
	if ev == nil {
		return goerr.New("job run event is nil")
	}
	key := model.JobRunKey{WorkspaceID: ev.WorkspaceID, CaseID: ev.CaseID, JobID: ev.JobID}
	if err := key.Validate(); err != nil {
		return goerr.Wrap(err, "invalid job run key")
	}
	if ev.RunID == "" {
		return goerr.New("run id is empty")
	}

	counterRef := r.eventSeqDoc(key, ev.RunID)
	err := r.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		var next int64
		snap, err := tx.Get(counterRef)
		switch {
		case err == nil:
			var c eventCounter
			if derr := snap.DataTo(&c); derr != nil {
				return goerr.Wrap(derr, "read the job run event counter")
			}
			next = c.Next + 1
		case status.Code(err) == codes.NotFound:
			// No counter yet. That is either a run's first event, or a run whose
			// events were written before the counter existed — a suspended run
			// resuming across the deploy that introduced it. Starting at 1 in the
			// second case would re-issue numbers the run already used, and since
			// each event has its own id the duplicate would be written without
			// complaint, leaving List with no defined order between them.
			//
			// Seeding from the highest Sequence already stored is what the removed
			// high-water scan used to do for the same data.
			highest, herr := r.highestSequenceInTx(tx, key, ev.RunID)
			if herr != nil {
				return herr
			}
			next = highest + 1
		default:
			return goerr.Wrap(err, "load the job run event counter")
		}

		ev.Sequence = next
		if verr := ev.Validate(); verr != nil {
			return goerr.Wrap(verr, "invalid job run event")
		}
		if serr := tx.Set(counterRef, eventCounter{Next: next}); serr != nil {
			return goerr.Wrap(serr, "advance the job run event counter")
		}
		// Create, not Set: a duplicate EventID must surface rather than
		// overwrite an event that is already part of the timeline.
		if cerr := tx.Create(r.doc(key, ev.RunID, ev.EventID), ev); cerr != nil {
			return goerr.Wrap(cerr, "append the job run event")
		}
		return nil
	})
	if err != nil {
		if status.Code(err) == codes.AlreadyExists {
			return goerr.Wrap(interfaces.ErrJobRunEventExists, "job run event already exists",
				goerr.V("run_id", ev.RunID),
				goerr.V("event_id", ev.EventID))
		}
		return goerr.Wrap(err, "append job run event with an allocated sequence",
			goerr.V("run_id", ev.RunID),
			goerr.V("event_id", ev.EventID))
	}
	return nil
}

// LatestLLMResponseSequence walks the run's events newest-first and returns the
// first LLM_RESPONSE it finds.
//
// It scans rather than filtering on Kind because a Kind + Sequence query needs a
// composite index, which this project does not add. The scan is short in practice:
// an LLM_RESPONSE is followed only by the tool calls it asked for, so the newest
// one is a few documents from the top, and the iterator reads lazily.
func (r *jobRunEventRepository) LatestLLMResponseSequence(ctx context.Context, key model.JobRunKey, runID string) (int64, error) {
	if err := key.Validate(); err != nil {
		return 0, goerr.Wrap(err, "invalid job run key")
	}
	if runID == "" {
		return 0, goerr.New("run id is empty")
	}

	iter := r.eventsQuery(key, runID).OrderBy("Sequence", firestore.Desc).Documents(ctx)
	defer iter.Stop()
	for {
		snap, err := iter.Next()
		if err == iterator.Done {
			return 0, nil
		}
		if err != nil {
			return 0, goerr.Wrap(err, "scan for the latest llm response",
				goerr.V("run_id", runID))
		}
		var ev model.JobRunEvent
		if derr := snap.DataTo(&ev); derr != nil {
			return 0, goerr.Wrap(derr, "decode a job run event",
				goerr.V("run_id", runID))
		}
		if ev.Kind == model.JobRunEventKindLLMResponse {
			return ev.Sequence, nil
		}
	}
}

func (r *jobRunEventRepository) List(ctx context.Context, key model.JobRunKey, runID string) ([]*model.JobRunEvent, error) {
	if err := key.Validate(); err != nil {
		return nil, goerr.Wrap(err, "invalid job run key")
	}
	if runID == "" {
		return nil, goerr.New("run id is empty")
	}
	// Authoritative monotonic order is the Sequence field, NOT the doc
	// ID. doc IDs are UUIDv7 and can diverge from append order under
	// clock skew or sub-millisecond races; Sequence is allocated by a
	// shared runSequencer and is guaranteed strict-monotonic.
	q := r.client.
		Collection("workspaces").Doc(key.WorkspaceID).
		Collection("cases").Doc(fmt.Sprintf("%d", key.CaseID)).
		Collection(jobRunsCollection).Doc(key.JobID).
		Collection(jobRunLogsCollection).Doc(runID).
		Collection(jobRunEventsCollection).
		OrderBy("Sequence", firestore.Asc)

	iter := q.Documents(ctx)
	defer iter.Stop()

	var out []*model.JobRunEvent
	for {
		snap, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, goerr.Wrap(err, "iterate job run events",
				goerr.V("run_id", runID))
		}
		var ev model.JobRunEvent
		if err := snap.DataTo(&ev); err != nil {
			return nil, goerr.Wrap(err, "decode job run event",
				goerr.V("doc_path", snap.Ref.Path))
		}
		ev.WorkspaceID = key.WorkspaceID
		ev.CaseID = key.CaseID
		ev.JobID = key.JobID
		ev.RunID = runID
		ev.EventID = snap.Ref.ID
		out = append(out, &ev)
	}
	return out, nil
}
