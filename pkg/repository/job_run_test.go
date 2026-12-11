package repository_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/m-mizutani/gt"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/repository/memory"
)

func runJobRunRepositoryTest(t *testing.T, newRepo func(t *testing.T) interfaces.Repository) {
	t.Helper()
	ctx := context.Background()

	t.Run("Get returns ErrJobRunNotFound for missing record", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "missing",
		}
		_, err := repo.JobRun().Get(ctx, key)
		gt.Error(t, err).Is(interfaces.ErrJobRunNotFound)
	})

	t.Run("RecordRun round-trips all fields", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "job-1",
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		err := repo.JobRun().RecordRun(ctx, key, model.JobRunStatusSuccess, now, "run-abc", "trace-abc", "")
		gt.NoError(t, err).Required()

		got, err := repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.String(t, got.WorkspaceID).Equal(key.WorkspaceID)
		gt.Number(t, got.CaseID).Equal(key.CaseID)
		gt.String(t, got.JobID).Equal(key.JobID)
		gt.Bool(t, got.LastRunAt.Equal(now)).True()
		gt.Value(t, got.LastStatus).Equal(model.JobRunStatusSuccess)
		gt.String(t, got.LastError).Equal("")
		gt.String(t, got.LastRunID).Equal("run-abc")
		gt.String(t, got.LastTraceID).Equal("trace-abc")
		gt.Number(t, got.RunCount).Equal(int64(1))
		gt.Bool(t, got.LeaseUntil.IsZero()).True()
		gt.String(t, got.SuspendedRunID).Equal("")
		gt.Bool(t, got.SuspendedAt.IsZero()).True()
	})

	t.Run("RecordRun counts only the runs that succeeded", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "job-count",
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		// A record that starts with a failure stays at zero.
		gt.NoError(t, repo.JobRun().RecordRun(ctx, key, model.JobRunStatusFailed, now, "", "", "prepare failed")).Required()
		got, err := repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.Number(t, got.RunCount).Equal(int64(0))

		gt.NoError(t, repo.JobRun().RecordRun(ctx, key, model.JobRunStatusSuccess, now.Add(time.Minute), "run-1", "tr-1", "")).Required()
		gt.NoError(t, repo.JobRun().RecordRun(ctx, key, model.JobRunStatusFailed, now.Add(2*time.Minute), "run-2", "tr-2", "llm timeout")).Required()
		gt.NoError(t, repo.JobRun().RecordRun(ctx, key, model.JobRunStatusSuccess, now.Add(3*time.Minute), "run-3", "tr-3", "")).Required()
		gt.NoError(t, repo.JobRun().RecordRun(ctx, key, model.JobRunStatusFailed, now.Add(4*time.Minute), "", "", "prepare failed")).Required()

		got, err = repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.Number(t, got.RunCount).Equal(int64(2))
		gt.Bool(t, got.LastRunAt.Equal(now.Add(4*time.Minute))).True()
		gt.String(t, got.LastError).Equal("prepare failed")
	})

	t.Run("RecordRun FAILED stores error message", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "job-fail",
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		err := repo.JobRun().RecordRun(ctx, key, model.JobRunStatusFailed, now, "run-x", "trace-x", "llm timeout")
		gt.NoError(t, err).Required()

		got, err := repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.Value(t, got.LastStatus).Equal(model.JobRunStatusFailed)
		gt.String(t, got.LastError).Equal("llm timeout")
	})

	t.Run("TryAcquireLease succeeds when idle", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "lease-1",
		}
		now := time.Now().UTC()
		acquired, err := repo.JobRun().TryAcquireLease(ctx, key, now, 5*time.Minute)
		gt.NoError(t, err).Required()
		gt.Bool(t, acquired).True()

		got, err := repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.Bool(t, got.LeaseUntil.After(now)).True()
	})

	t.Run("TryAcquireLease blocks while lease is active", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "lease-block",
		}
		now := time.Now().UTC()
		first, err := repo.JobRun().TryAcquireLease(ctx, key, now, 5*time.Minute)
		gt.NoError(t, err).Required()
		gt.Bool(t, first).True()

		second, err := repo.JobRun().TryAcquireLease(ctx, key, now.Add(time.Second), 5*time.Minute)
		gt.NoError(t, err).Required()
		gt.Bool(t, second).False()
	})

	t.Run("TryAcquireLease reclaims after lease expiry", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "lease-reclaim",
		}
		t0 := time.Now().UTC()
		first, err := repo.JobRun().TryAcquireLease(ctx, key, t0, time.Second)
		gt.NoError(t, err).Required()
		gt.Bool(t, first).True()

		// Lease elapsed.
		second, err := repo.JobRun().TryAcquireLease(ctx, key, t0.Add(2*time.Second), 5*time.Minute)
		gt.NoError(t, err).Required()
		gt.Bool(t, second).True()
	})

	t.Run("ReleaseLease lets the next acquirer in", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "lease-release",
		}
		now := time.Now().UTC()
		_, err := repo.JobRun().TryAcquireLease(ctx, key, now, 5*time.Minute)
		gt.NoError(t, err).Required()
		gt.NoError(t, repo.JobRun().ReleaseLease(ctx, key)).Required()

		again, err := repo.JobRun().TryAcquireLease(ctx, key, now.Add(time.Second), 5*time.Minute)
		gt.NoError(t, err).Required()
		gt.Bool(t, again).True()
	})

	t.Run("ReleaseLease is idempotent without prior acquire", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "no-prior",
		}
		gt.NoError(t, repo.JobRun().ReleaseLease(ctx, key))
	})

	t.Run("RecordRun also clears lease", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "rec-clear",
		}
		now := time.Now().UTC()
		_, err := repo.JobRun().TryAcquireLease(ctx, key, now, 5*time.Minute)
		gt.NoError(t, err).Required()
		gt.NoError(t, repo.JobRun().RecordRun(ctx, key, model.JobRunStatusSuccess, now.Add(time.Second), "run-lease-clear", "tr", "")).Required()

		got, err := repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.Bool(t, got.LeaseUntil.IsZero()).True()
	})

	t.Run("ListByCase returns runs scoped to the (workspace, case) pair", func(t *testing.T) {
		repo := newRepo(t)
		ws := fmt.Sprintf("ws-%d", time.Now().UnixNano())
		caseA := time.Now().UnixNano()
		caseB := time.Now().UnixNano() + 1
		now := time.Now().UTC().Truncate(time.Millisecond)

		gt.NoError(t, repo.JobRun().RecordRun(ctx,
			model.JobRunKey{WorkspaceID: ws, CaseID: caseA, JobID: "a1"},
			model.JobRunStatusSuccess, now, "r1", "t1", "")).Required()
		gt.NoError(t, repo.JobRun().RecordRun(ctx,
			model.JobRunKey{WorkspaceID: ws, CaseID: caseA, JobID: "a2"},
			model.JobRunStatusSuccess, now, "r2", "t2", "")).Required()
		gt.NoError(t, repo.JobRun().RecordRun(ctx,
			model.JobRunKey{WorkspaceID: ws, CaseID: caseB, JobID: "b1"},
			model.JobRunStatusSuccess, now, "r3", "t3", "")).Required()

		runsA, err := repo.JobRun().ListByCase(ctx, ws, caseA)
		gt.NoError(t, err).Required()
		gt.Array(t, runsA).Length(2).Required()
		for _, r := range runsA {
			gt.Number(t, r.CaseID).Equal(caseA)
			gt.String(t, r.WorkspaceID).Equal(ws)
		}

		runsB, err := repo.JobRun().ListByCase(ctx, ws, caseB)
		gt.NoError(t, err).Required()
		gt.Array(t, runsB).Length(1).Required()
		gt.String(t, runsB[0].JobID).Equal("b1")
	})

	t.Run("ListByCase returns empty for a case with no runs", func(t *testing.T) {
		repo := newRepo(t)
		ws := fmt.Sprintf("ws-%d", time.Now().UnixNano())
		runs, err := repo.JobRun().ListByCase(ctx, ws, time.Now().UnixNano())
		gt.NoError(t, err).Required()
		gt.Array(t, runs).Length(0)
	})

	t.Run("ListByCase scopes by workspace (same case id in different workspaces)", func(t *testing.T) {
		repo := newRepo(t)
		ws1 := fmt.Sprintf("ws1-%d", time.Now().UnixNano())
		ws2 := fmt.Sprintf("ws2-%d", time.Now().UnixNano())
		caseShared := time.Now().UnixNano()
		now := time.Now().UTC().Truncate(time.Millisecond)

		gt.NoError(t, repo.JobRun().RecordRun(ctx,
			model.JobRunKey{WorkspaceID: ws1, CaseID: caseShared, JobID: "j"},
			model.JobRunStatusSuccess, now, "r1", "t1", "")).Required()
		gt.NoError(t, repo.JobRun().RecordRun(ctx,
			model.JobRunKey{WorkspaceID: ws2, CaseID: caseShared, JobID: "j"},
			model.JobRunStatusSuccess, now, "r2", "t2", "")).Required()

		runs1, err := repo.JobRun().ListByCase(ctx, ws1, caseShared)
		gt.NoError(t, err).Required()
		gt.Array(t, runs1).Length(1).Required()
		gt.Value(t, runs1[0].LastTraceID).Equal("t1")
	})

	t.Run("Suspend sets marker and releases lease", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "suspend-1",
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		_, err := repo.JobRun().TryAcquireLease(ctx, key, now, 5*time.Minute)
		gt.NoError(t, err).Required()

		gt.NoError(t, repo.JobRun().Suspend(ctx, key, "run-suspended", now)).Required()

		got, err := repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.String(t, got.SuspendedRunID).Equal("run-suspended")
		gt.Bool(t, got.SuspendedAt.Equal(now)).True()
		gt.Bool(t, got.IsSuspended()).True()
		// Lease is released so the suspension marker (not the lease) guards.
		gt.Bool(t, got.LeaseUntil.IsZero()).True()
	})

	t.Run("RecordRun clears a prior suspension", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "suspend-then-record",
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		gt.NoError(t, repo.JobRun().Suspend(ctx, key, "run-s", now)).Required()
		gt.NoError(t, repo.JobRun().RecordRun(ctx, key, model.JobRunStatusSuccess, now.Add(time.Minute), "run-s", "tr", "")).Required()

		got, err := repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.String(t, got.SuspendedRunID).Equal("")
		gt.Bool(t, got.SuspendedAt.IsZero()).True()
		gt.Bool(t, got.IsSuspended()).False()
		gt.Value(t, got.LastStatus).Equal(model.JobRunStatusSuccess)
	})

	t.Run("TryAcquireLease re-locks a suspended (lease-released) run", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "resume-relock",
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		gt.NoError(t, repo.JobRun().Suspend(ctx, key, "run-r", now)).Required()

		// Resume re-acquires the lease; the suspension marker is left intact
		// (cleared only on terminal RecordRun or re-suspend).
		acquired, err := repo.JobRun().TryAcquireLease(ctx, key, now.Add(time.Minute), 5*time.Minute)
		gt.NoError(t, err).Required()
		gt.Bool(t, acquired).True()

		got, err := repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.String(t, got.SuspendedRunID).Equal("run-r")
		gt.Bool(t, got.LeaseUntil.After(now)).True()
	})

	t.Run("RecordRuleFailure records the failure, its retry state and the lease release in one write", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "failure-streak",
		}
		now := time.Now().UTC().Truncate(time.Millisecond)

		gt.NoError(t, repo.JobRun().RecordRun(ctx, key, model.JobRunStatusSuccess, now, "run-1", "tr-1", "")).Required()
		acquired, err := repo.JobRun().TryAcquireLease(ctx, key, now, 5*time.Minute)
		gt.NoError(t, err).Required()
		gt.Bool(t, acquired).True()

		failedAt := now.Add(time.Minute)
		gt.NoError(t, repo.JobRun().RecordRuleFailure(ctx, key, now, "run-2", "tr-2", "boom",
			model.JobRunFailure{Streak: 3, At: failedAt, Stopped: true})).Required()

		got, err := repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.Number(t, got.FailureStreak).Equal(3)
		gt.Bool(t, got.LastFailedAt.Equal(failedAt)).True()
		gt.Bool(t, got.Stopped).True()
		gt.Value(t, got.LastStatus).Equal(model.JobRunStatusFailed)
		gt.String(t, got.LastRunID).Equal("run-2")
		gt.String(t, got.LastTraceID).Equal("tr-2")
		gt.String(t, got.LastError).Equal("boom")
		gt.Number(t, got.RunCount).Equal(1)
		gt.Bool(t, got.LastRunAt.Equal(now)).True()
		gt.Bool(t, got.LeaseUntil.IsZero()).True()

		// The lease is free the moment the failure is stored, and a success
		// taken after it clears the retry state.
		acquired, err = repo.JobRun().TryAcquireLease(ctx, key, now.Add(2*time.Minute), 5*time.Minute)
		gt.NoError(t, err).Required()
		gt.Bool(t, acquired).True()
		gt.NoError(t, repo.JobRun().RecordRun(ctx, key, model.JobRunStatusSuccess, now.Add(2*time.Minute), "run-3", "tr-3", "")).Required()
		got, err = repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.Number(t, got.FailureStreak).Equal(0)
		gt.Bool(t, got.LastFailedAt.IsZero()).True()
		gt.Bool(t, got.Stopped).False()
		gt.Number(t, got.RunCount).Equal(2)
	})

	t.Run("RecordRuleFailure creates the record when none exists", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "failure-streak-first",
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		gt.NoError(t, repo.JobRun().RecordRuleFailure(ctx, key, time.Time{}, "", "", "no channel",
			model.JobRunFailure{Streak: 1, At: now, Stopped: true})).Required()

		got, err := repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.Value(t, got.LastStatus).Equal(model.JobRunStatusFailed)
		gt.Bool(t, got.LastRunAt.IsZero()).True()
		gt.String(t, got.LastError).Equal("no channel")
		gt.Number(t, got.FailureStreak).Equal(1)
		gt.Bool(t, got.LastFailedAt.Equal(now)).True()
		gt.Bool(t, got.Stopped).True()
		gt.Number(t, got.RunCount).Equal(0)
	})

	t.Run("a failed RecordRun keeps the retry state", func(t *testing.T) {
		repo := newRepo(t)
		key := model.JobRunKey{
			WorkspaceID: fmt.Sprintf("ws-%d", time.Now().UnixNano()),
			CaseID:      time.Now().UnixNano(),
			JobID:       "failure-streak-kept",
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		gt.NoError(t, repo.JobRun().RecordRuleFailure(ctx, key, now, "run-1", "tr-1", "boom",
			model.JobRunFailure{Streak: 2, At: now})).Required()
		gt.NoError(t, repo.JobRun().RecordRun(ctx, key, model.JobRunStatusFailed, now, "run-2", "tr-2", "boom")).Required()

		got, err := repo.JobRun().Get(ctx, key)
		gt.NoError(t, err).Required()
		gt.Number(t, got.FailureStreak).Equal(2)
		gt.Bool(t, got.LastFailedAt.Equal(now)).True()
		gt.Bool(t, got.Stopped).False()
	})

	t.Run("invalid key surfaces error", func(t *testing.T) {
		repo := newRepo(t)
		_, err := repo.JobRun().Get(ctx, model.JobRunKey{})
		gt.Error(t, err)
		gt.Bool(t, errors.Is(err, interfaces.ErrJobRunNotFound)).False()
	})
}

func TestJobRunRepository_Memory(t *testing.T) {
	t.Parallel()
	runJobRunRepositoryTest(t, func(t *testing.T) interfaces.Repository {
		return memory.New()
	})
}

func TestJobRunRepository_Firestore(t *testing.T) {
	t.Parallel()
	runJobRunRepositoryTest(t, newFirestoreRepository)
}

func newJobRunKey(prefix string) model.JobRunKey {
	return model.JobRunKey{
		WorkspaceID: fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano()),
		CaseID:      time.Now().UnixNano(),
		JobID:       "job-A",
	}
}

func runJobRunLogRepositoryTest(t *testing.T, newRepo func(t *testing.T) interfaces.Repository) {
	t.Helper()
	ctx := context.Background()

	t.Run("Get returns ErrJobRunLogNotFound for missing record", func(t *testing.T) {
		repo := newRepo(t)
		_, err := repo.JobRunLog().Get(ctx, newJobRunKey("ws"), "missing-run")
		gt.Error(t, err).Is(interfaces.ErrJobRunLogNotFound)
	})

	t.Run("Create then Get round-trips all fields", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		started := time.Now().UTC().Truncate(time.Millisecond)
		triggered := started.Add(-time.Second)
		log := &model.JobRunLog{
			WorkspaceID:              key.WorkspaceID,
			CaseID:                   key.CaseID,
			JobID:                    key.JobID,
			RunID:                    "run-1",
			TraceID:                  "trace-1",
			Stage:                    model.JobRunStageRunning,
			StartedAt:                started,
			ExecutorKind:             "single_loop",
			ExecutorVersion:          "v1",
			EventType:                "CASE_OPENED",
			EventTriggerAt:           triggered,
			SystemPrompt:             "you are a careful agent",
			InputTokens:              4200,
			OutputTokens:             360,
			CacheCreationInputTokens: 1100,
			CacheReadInputTokens:     2600,
			LLMCallCount:             9,
			ToolCallCount:            14,
			CostNanoUSD:              12_345_678,
			Model:                    "gemini-3.7-flash",
		}
		gt.NoError(t, repo.JobRunLog().Create(ctx, log)).Required()

		got, err := repo.JobRunLog().Get(ctx, key, "run-1")
		gt.NoError(t, err).Required()
		gt.String(t, got.WorkspaceID).Equal(key.WorkspaceID)
		gt.Number(t, got.CaseID).Equal(key.CaseID)
		gt.String(t, got.JobID).Equal(key.JobID)
		gt.String(t, got.RunID).Equal("run-1")
		gt.String(t, got.TraceID).Equal("trace-1")
		gt.Value(t, got.Stage).Equal(model.JobRunStageRunning)
		gt.Bool(t, got.StartedAt.Equal(started)).True()
		gt.Bool(t, got.EndedAt.IsZero()).True()
		gt.String(t, got.Error).Equal("")
		gt.String(t, got.ExecutorKind).Equal("single_loop")
		gt.String(t, got.ExecutorVersion).Equal("v1")
		gt.String(t, got.EventType).Equal("CASE_OPENED")
		gt.Bool(t, got.EventTriggerAt.Equal(triggered)).True()
		gt.String(t, got.SystemPrompt).Equal("you are a careful agent")
		gt.Number(t, got.InputTokens).Equal(4200)
		gt.Number(t, got.OutputTokens).Equal(360)
		gt.Number(t, got.CacheCreationInputTokens).Equal(1100)
		gt.Number(t, got.CacheReadInputTokens).Equal(2600)
		gt.Number(t, got.LLMCallCount).Equal(9)
		gt.Number(t, got.ToolCallCount).Equal(14)
		gt.Number(t, got.CostNanoUSD).Equal(12_345_678)
		gt.String(t, got.Model).Equal("gemini-3.7-flash")
	})

	t.Run("Create rejects duplicate (key, runID)", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		now := time.Now().UTC().Truncate(time.Millisecond)
		log := &model.JobRunLog{
			WorkspaceID:  key.WorkspaceID,
			CaseID:       key.CaseID,
			JobID:        key.JobID,
			RunID:        "run-dup",
			TraceID:      "trace-dup",
			Stage:        model.JobRunStageRunning,
			StartedAt:    now,
			ExecutorKind: "single_loop",
		}
		gt.NoError(t, repo.JobRunLog().Create(ctx, log)).Required()
		err := repo.JobRunLog().Create(ctx, log)
		gt.Error(t, err).Is(interfaces.ErrJobRunLogExists)
	})

	t.Run("Finish transitions to SUCCESS with EndedAt", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		started := time.Now().UTC().Truncate(time.Millisecond)
		log := &model.JobRunLog{
			WorkspaceID:  key.WorkspaceID,
			CaseID:       key.CaseID,
			JobID:        key.JobID,
			RunID:        "run-finish",
			TraceID:      "trace-finish",
			Stage:        model.JobRunStageRunning,
			StartedAt:    started,
			ExecutorKind: "single_loop",
		}
		gt.NoError(t, repo.JobRunLog().Create(ctx, log)).Required()

		log.Stage = model.JobRunStageSuccess
		log.EndedAt = started.Add(time.Second)
		gt.NoError(t, repo.JobRunLog().Finish(ctx, log)).Required()

		got, err := repo.JobRunLog().Get(ctx, key, "run-finish")
		gt.NoError(t, err).Required()
		gt.Value(t, got.Stage).Equal(model.JobRunStageSuccess)
		gt.Bool(t, got.EndedAt.Equal(log.EndedAt)).True()
		gt.String(t, got.Error).Equal("")
	})

	t.Run("Finish rejects RUNNING terminal stage", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		started := time.Now().UTC().Truncate(time.Millisecond)
		log := &model.JobRunLog{
			WorkspaceID:  key.WorkspaceID,
			CaseID:       key.CaseID,
			JobID:        key.JobID,
			RunID:        "run-noterm",
			TraceID:      "trace-noterm",
			Stage:        model.JobRunStageRunning,
			StartedAt:    started,
			ExecutorKind: "single_loop",
		}
		gt.NoError(t, repo.JobRunLog().Create(ctx, log)).Required()
		gt.Error(t, repo.JobRunLog().Finish(ctx, log))
	})

	t.Run("List returns descending by StartedAt with limit", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		base := time.Now().UTC().Truncate(time.Millisecond)
		for i := range 3 {
			gt.NoError(t, repo.JobRunLog().Create(ctx, &model.JobRunLog{
				WorkspaceID:  key.WorkspaceID,
				CaseID:       key.CaseID,
				JobID:        key.JobID,
				RunID:        fmt.Sprintf("run-%d", i),
				TraceID:      fmt.Sprintf("trace-%d", i),
				Stage:        model.JobRunStageRunning,
				StartedAt:    base.Add(time.Duration(i) * time.Second),
				ExecutorKind: "single_loop",
			})).Required()
		}

		all, err := repo.JobRunLog().List(ctx, key, 0)
		gt.NoError(t, err).Required()
		gt.Array(t, all).Length(3).Required()
		gt.String(t, all[0].RunID).Equal("run-2")
		gt.String(t, all[1].RunID).Equal("run-1")
		gt.String(t, all[2].RunID).Equal("run-0")

		limited, err := repo.JobRunLog().List(ctx, key, 2)
		gt.NoError(t, err).Required()
		gt.Array(t, limited).Length(2).Required()
		gt.String(t, limited[0].RunID).Equal("run-2")
		gt.String(t, limited[1].RunID).Equal("run-1")
	})

	t.Run("List returns empty for absent key", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("absent")
		got, err := repo.JobRunLog().List(ctx, key, 0)
		gt.NoError(t, err).Required()
		gt.Array(t, got).Length(0)
	})

	t.Run("Suspend then Resume round-trips the pending interaction", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		started := time.Now().UTC().Truncate(time.Millisecond)
		log := &model.JobRunLog{
			WorkspaceID:  key.WorkspaceID,
			CaseID:       key.CaseID,
			JobID:        key.JobID,
			RunID:        "run-suspend",
			TraceID:      "trace-suspend",
			Stage:        model.JobRunStageRunning,
			StartedAt:    started,
			ExecutorKind: "planexec",
		}
		gt.NoError(t, repo.JobRunLog().Create(ctx, log)).Required()

		// Suspend: transition to AWAITING_INPUT carrying the question.
		log.Stage = model.JobRunStageAwaitingInput
		log.PendingInteraction = &model.PendingInteraction{
			PostedChannelID: "C999",
			PostedMessageTS: "1700000000.000200",
			Reason:          "need clarification",
			Items: []model.PendingInteractionItem{
				{ID: "sev", Text: "Severity?", Type: "select", Options: []string{"high", "low"}},
				{ID: "note", Text: "Anything else?", Type: "free_text"},
			},
		}
		// A run suspended on the durable agent runtime also records the Process and
		// the await its answer must reach: the resume arrives out of band, on an
		// instance that never saw the run start, and without the pair there is
		// nothing to respond to.
		log.AgentProcessID = "01JQZ0000000000000000AGENT"
		log.AgentAwaitKey = "question:2"
		gt.NoError(t, repo.JobRunLog().Suspend(ctx, log)).Required()

		got, err := repo.JobRunLog().Get(ctx, key, "run-suspend")
		gt.NoError(t, err).Required()
		gt.Value(t, got.Stage).Equal(model.JobRunStageAwaitingInput)
		gt.String(t, got.AgentProcessID).Equal("01JQZ0000000000000000AGENT")
		gt.String(t, got.AgentAwaitKey).Equal("question:2")
		gt.Bool(t, got.EndedAt.IsZero()).True()
		gt.Value(t, got.PendingInteraction).NotNil().Required()
		gt.String(t, got.PendingInteraction.PostedChannelID).Equal("C999")
		gt.String(t, got.PendingInteraction.PostedMessageTS).Equal("1700000000.000200")
		gt.String(t, got.PendingInteraction.Reason).Equal("need clarification")
		gt.Array(t, got.PendingInteraction.Items).Length(2).Required()
		gt.String(t, got.PendingInteraction.Items[0].ID).Equal("sev")
		gt.String(t, got.PendingInteraction.Items[0].Type).Equal("select")
		gt.Array(t, got.PendingInteraction.Items[0].Options).Equal([]string{"high", "low"})
		gt.String(t, got.PendingInteraction.Items[1].ID).Equal("note")
		gt.String(t, got.PendingInteraction.Items[1].Type).Equal("free_text")

		// Resume: back to RUNNING with the pending interaction cleared, and the
		// await pair cleared with it — a second submit of the same form must find
		// nothing to answer rather than responding twice.
		log.Stage = model.JobRunStageRunning
		log.PendingInteraction = nil
		log.AgentProcessID = ""
		log.AgentAwaitKey = ""
		gt.NoError(t, repo.JobRunLog().Resume(ctx, log)).Required()

		resumed, err := repo.JobRunLog().Get(ctx, key, "run-suspend")
		gt.NoError(t, err).Required()
		gt.Value(t, resumed.Stage).Equal(model.JobRunStageRunning)
		gt.Value(t, resumed.PendingInteraction).Nil()
		gt.String(t, resumed.AgentProcessID).Equal("")
		gt.String(t, resumed.AgentAwaitKey).Equal("")
	})

	t.Run("Suspend rejects non-AWAITING_INPUT stage", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		started := time.Now().UTC().Truncate(time.Millisecond)
		log := &model.JobRunLog{
			WorkspaceID:  key.WorkspaceID,
			CaseID:       key.CaseID,
			JobID:        key.JobID,
			RunID:        "run-bad-suspend",
			TraceID:      "trace-bad-suspend",
			Stage:        model.JobRunStageRunning,
			StartedAt:    started,
			ExecutorKind: "planexec",
		}
		gt.NoError(t, repo.JobRunLog().Create(ctx, log)).Required()
		// Stage left as RUNNING — Suspend must reject it.
		gt.Error(t, repo.JobRunLog().Suspend(ctx, log))
	})

	t.Run("Suspend errors when the log does not exist", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		log := &model.JobRunLog{
			WorkspaceID:  key.WorkspaceID,
			CaseID:       key.CaseID,
			JobID:        key.JobID,
			RunID:        "run-absent",
			TraceID:      "trace-absent",
			Stage:        model.JobRunStageAwaitingInput,
			StartedAt:    time.Now().UTC().Truncate(time.Millisecond),
			ExecutorKind: "planexec",
			PendingInteraction: &model.PendingInteraction{
				PostedChannelID: "C1",
				PostedMessageTS: "1700000000.000300",
				Items: []model.PendingInteractionItem{
					{ID: "q", Text: "?", Type: "free_text"},
				},
			},
		}
		gt.Error(t, repo.JobRunLog().Suspend(ctx, log)).Is(interfaces.ErrJobRunLogNotFound)
	})

	t.Run("Resume errors when the log does not exist", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		log := &model.JobRunLog{
			WorkspaceID:  key.WorkspaceID,
			CaseID:       key.CaseID,
			JobID:        key.JobID,
			RunID:        "run-absent-resume",
			TraceID:      "trace-absent-resume",
			Stage:        model.JobRunStageRunning,
			StartedAt:    time.Now().UTC().Truncate(time.Millisecond),
			ExecutorKind: "planexec",
		}
		gt.Error(t, repo.JobRunLog().Resume(ctx, log)).Is(interfaces.ErrJobRunLogNotFound)
	})

	t.Run("Finish errors when the log does not exist", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		started := time.Now().UTC().Truncate(time.Millisecond)
		log := &model.JobRunLog{
			WorkspaceID:  key.WorkspaceID,
			CaseID:       key.CaseID,
			JobID:        key.JobID,
			RunID:        "run-absent-finish",
			TraceID:      "trace-absent-finish",
			Stage:        model.JobRunStageSuccess,
			StartedAt:    started,
			EndedAt:      started.Add(time.Second),
			ExecutorKind: "single_loop",
		}
		gt.Error(t, repo.JobRunLog().Finish(ctx, log)).Is(interfaces.ErrJobRunLogNotFound)
	})
}

func runJobRunEventRepositoryTest(t *testing.T, newRepo func(t *testing.T) interfaces.Repository) {
	t.Helper()
	ctx := context.Background()

	// AppendNext is what a durable agent run appends through: its transitions
	// are spread across claims and instances, so no in-process counter can hand
	// out the Sequence. Allocation has to happen inside the write.
	t.Run("AppendNext allocates a strictly increasing sequence per run", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		runID := fmt.Sprintf("run-alloc-%d", time.Now().UnixNano())
		now := time.Now().UTC().Truncate(time.Millisecond)

		for i := range 3 {
			ev := &model.JobRunEvent{
				WorkspaceID: key.WorkspaceID,
				CaseID:      key.CaseID,
				JobID:       key.JobID,
				RunID:       runID,
				TraceID:     "trace-alloc",
				EventID:     fmt.Sprintf("ev-alloc-%d", i),
				OccurredAt:  now.Add(time.Duration(i) * time.Millisecond),
				Kind:        model.JobRunEventKindLLMResponse,
				Phase:       "execute",
				LLMResponse: &model.LLMResponsePayload{Model: "claude-opus-4-7"},
			}
			gt.NoError(t, repo.JobRunEvent().AppendNext(ctx, ev)).Required()
			// The caller reads the allocated number back off ev, which is what
			// lets a later event point at this one via ParentSequence.
			gt.Value(t, ev.Sequence).Equal(int64(i + 1))
		}

		got, err := repo.JobRunEvent().List(ctx, key, runID)
		gt.NoError(t, err).Required()
		gt.Array(t, got).Length(3).Required()
		gt.Value(t, got[0].Sequence).Equal(int64(1))
		gt.Value(t, got[1].Sequence).Equal(int64(2))
		gt.Value(t, got[2].Sequence).Equal(int64(3))
		gt.String(t, got[0].EventID).Equal("ev-alloc-0")
		gt.String(t, got[2].EventID).Equal("ev-alloc-2")
	})

	// A run whose events predate the allocator must not have its numbers reissued.
	// This is the case a suspended run hits when it resumes across the deploy that
	// introduced the counter: its events exist, its counter does not. Restarting at
	// 1 would write a second event with a number the run already used, and because
	// each event has its own id nothing would reject it — List would simply have no
	// defined order between the two.
	t.Run("AppendNext continues past sequences that were assigned directly", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		runID := fmt.Sprintf("run-migrated-%d", time.Now().UnixNano())
		now := time.Now().UTC().Truncate(time.Millisecond)

		// Two events written the pre-allocator way, with the caller choosing the
		// number and no counter being created.
		for i, seq := range []int64{1, 2} {
			gt.NoError(t, repo.JobRunEvent().Append(ctx, &model.JobRunEvent{
				WorkspaceID: key.WorkspaceID,
				CaseID:      key.CaseID,
				JobID:       key.JobID,
				RunID:       runID,
				TraceID:     "trace-migrated",
				EventID:     fmt.Sprintf("ev-old-%d", i),
				Sequence:    seq,
				OccurredAt:  now,
				Kind:        model.JobRunEventKindLLMResponse,
				Phase:       "execute",
				LLMResponse: &model.LLMResponsePayload{Model: "claude-opus-4-7"},
			})).Required()
		}

		ev := &model.JobRunEvent{
			WorkspaceID: key.WorkspaceID,
			CaseID:      key.CaseID,
			JobID:       key.JobID,
			RunID:       runID,
			TraceID:     "trace-migrated",
			EventID:     "ev-resumed",
			OccurredAt:  now.Add(time.Millisecond),
			Kind:        model.JobRunEventKindLLMResponse,
			Phase:       "execute",
			LLMResponse: &model.LLMResponsePayload{Model: "claude-opus-4-7"},
		}
		gt.NoError(t, repo.JobRunEvent().AppendNext(ctx, ev)).Required()
		gt.Value(t, ev.Sequence).Equal(int64(3))

		got, err := repo.JobRunEvent().List(ctx, key, runID)
		gt.NoError(t, err).Required()
		gt.Array(t, got).Length(3).Required()
		gt.Value(t, got[2].Sequence).Equal(int64(3))
		gt.String(t, got[2].EventID).Equal("ev-resumed")
	})

	// Each run has its own counter. Sharing one across runs would interleave two
	// timelines and make List's ordering meaningless for both.
	t.Run("AppendNext counts each run separately", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		stamp := time.Now().UnixNano()
		now := time.Now().UTC().Truncate(time.Millisecond)

		for _, runID := range []string{
			fmt.Sprintf("run-a-%d", stamp), fmt.Sprintf("run-b-%d", stamp),
		} {
			ev := &model.JobRunEvent{
				WorkspaceID: key.WorkspaceID,
				CaseID:      key.CaseID,
				JobID:       key.JobID,
				RunID:       runID,
				TraceID:     "trace-sep",
				EventID:     "ev-first",
				OccurredAt:  now,
				Kind:        model.JobRunEventKindLLMResponse,
				Phase:       "execute",
				LLMResponse: &model.LLMResponsePayload{Model: "claude-opus-4-7"},
			}
			gt.NoError(t, repo.JobRunEvent().AppendNext(ctx, ev)).Required()
			gt.Value(t, ev.Sequence).Equal(int64(1))
		}
	})

	// Concurrent appenders stand in for two instances driving the same run. No
	// two may receive the same number, or the timeline would render in an order
	// that never happened.
	t.Run("AppendNext never hands the same sequence to two appenders", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		runID := fmt.Sprintf("run-race-%d", time.Now().UnixNano())
		now := time.Now().UTC().Truncate(time.Millisecond)

		const appenders = 8
		var wg sync.WaitGroup
		seqs := make([]int64, appenders)
		errs := make([]error, appenders)
		for i := range appenders {
			wg.Go(func() {
				ev := &model.JobRunEvent{
					WorkspaceID: key.WorkspaceID,
					CaseID:      key.CaseID,
					JobID:       key.JobID,
					RunID:       runID,
					TraceID:     "trace-race",
					EventID:     fmt.Sprintf("ev-race-%d", i),
					OccurredAt:  now,
					Kind:        model.JobRunEventKindLLMResponse,
					Phase:       "execute",
					LLMResponse: &model.LLMResponsePayload{Model: "claude-opus-4-7"},
				}
				errs[i] = repo.JobRunEvent().AppendNext(ctx, ev)
				seqs[i] = ev.Sequence
			})
		}
		wg.Wait()

		seen := make(map[int64]bool, appenders)
		for i := range appenders {
			gt.NoError(t, errs[i]).Required()
			gt.Number(t, seqs[i]).GreaterOrEqual(1)
			gt.Bool(t, seen[seqs[i]]).False() // no duplicate
			seen[seqs[i]] = true
		}

		got, err := repo.JobRunEvent().List(ctx, key, runID)
		gt.NoError(t, err).Required()
		gt.Array(t, got).Length(appenders).Required()
		for i := 1; i < len(got); i++ {
			gt.Bool(t, got[i-1].Sequence < got[i].Sequence).True()
		}
	})

	// Both backends collapse an empty payload slice to nil on the way back:
	// Firestore's DataTo decodes an empty array as a nil slice, and the memory
	// repo's copy does the same because append([]T(nil)) of nothing stays nil.
	// The behaviour is pinned here because it is what makes "the model returned
	// nothing" indistinguishable from "no payload was recorded" downstream — the
	// BigQuery export can only publish NULL for both (see docs/export.md).
	t.Run("Append + List returns an empty payload slice as nil", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		runID := "run-empty-payload"
		now := time.Now().UTC().Truncate(time.Millisecond)

		gt.NoError(t, repo.JobRunEvent().Append(ctx, &model.JobRunEvent{
			WorkspaceID: key.WorkspaceID,
			CaseID:      key.CaseID,
			JobID:       key.JobID,
			RunID:       runID,
			TraceID:     "trace-empty",
			EventID:     "ev-empty",
			Sequence:    1,
			OccurredAt:  now,
			Kind:        model.JobRunEventKindLLMResponse,
			Phase:       "execute",
			LLMResponse: &model.LLMResponsePayload{
				Model:         "claude-opus-4-7",
				Texts:         []string{},
				FunctionCalls: []model.LLMFunctionCall{},
				InputTokens:   90,
			},
		})).Required()

		got, err := repo.JobRunEvent().List(ctx, key, runID)
		gt.NoError(t, err).Required()
		gt.Array(t, got).Length(1).Required()
		gt.Value(t, got[0].LLMResponse).NotNil().Required()
		gt.Value(t, got[0].LLMResponse.Texts).Nil()
		gt.Value(t, got[0].LLMResponse.FunctionCalls).Nil()
		// The scalar alongside them survives, so the row is not simply lost.
		gt.Number(t, got[0].LLMResponse.InputTokens).Equal(90)
	})

	t.Run("Append + List round-trips all fields and orders by Sequence", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		runID := "run-events"
		now := time.Now().UTC().Truncate(time.Millisecond)

		ev1 := &model.JobRunEvent{
			WorkspaceID: key.WorkspaceID,
			CaseID:      key.CaseID,
			JobID:       key.JobID,
			RunID:       runID,
			TraceID:     "trace-1",
			EventID:     "ev-1",
			Sequence:    1,
			OccurredAt:  now,
			Kind:        model.JobRunEventKindLLMRequest,
			Phase:       "execute",
			LLMRequest: &model.LLMRequestPayload{
				Model:             "claude-opus-4-7",
				ConversationID:    "conv-1",
				MessagesPrefixLen: 3,
				Messages: []model.LLMMessage{
					{
						Role: "user",
						Contents: []model.LLMContentBlock{
							{Type: "text", Text: "investigate case"},
						},
					},
				},
				Tools: []model.LLMToolSpec{
					{Name: "slack_search", Description: "search slack"},
				},
			},
		}
		ev2 := &model.JobRunEvent{
			WorkspaceID: key.WorkspaceID,
			CaseID:      key.CaseID,
			JobID:       key.JobID,
			RunID:       runID,
			TraceID:     "trace-1",
			EventID:     "ev-2",
			Sequence:    2,
			OccurredAt:  now.Add(time.Second),
			Kind:        model.JobRunEventKindLLMResponse,
			Phase:       "execute",
			LLMResponse: &model.LLMResponsePayload{
				Model: "claude-opus-4-7",
				Texts: []string{"let me search"},
				FunctionCalls: []model.LLMFunctionCall{
					{ID: "abc", Name: "slack_search", ArgumentsJSON: `{"q":"foo"}`},
				},
				InputTokens:              100,
				OutputTokens:             50,
				CacheCreationInputTokens: 30,
				CacheReadInputTokens:     60,
				DurationMs:               1234,
			},
		}
		ev3 := &model.JobRunEvent{
			WorkspaceID:    key.WorkspaceID,
			CaseID:         key.CaseID,
			JobID:          key.JobID,
			RunID:          runID,
			TraceID:        "trace-1",
			EventID:        "ev-3",
			Sequence:       3,
			OccurredAt:     now.Add(2 * time.Second),
			Kind:           model.JobRunEventKindToolCall,
			Phase:          "execute",
			ParentSequence: 2,
			ToolCall: &model.ToolCallPayload{
				ToolName:      "slack_search",
				ArgumentsJSON: `{"q":"foo"}`,
				ResultJSON:    `{"hits":3}`,
				IsError:       false,
				StartedAt:     now.Add(2 * time.Second),
				EndedAt:       now.Add(3 * time.Second),
			},
		}
		ev4 := &model.JobRunEvent{
			WorkspaceID: key.WorkspaceID,
			CaseID:      key.CaseID,
			JobID:       key.JobID,
			RunID:       runID,
			TraceID:     "trace-1",
			EventID:     "ev-4",
			Sequence:    4,
			OccurredAt:  now.Add(4 * time.Second),
			Kind:        model.JobRunEventKindRunError,
			Phase:       "execute",
			RunError:    &model.RunErrorPayload{Stage: "execute", Message: "boom"},
		}

		// Append out of order to verify List sorts by Sequence asc.
		gt.NoError(t, repo.JobRunEvent().Append(ctx, ev3)).Required()
		gt.NoError(t, repo.JobRunEvent().Append(ctx, ev1)).Required()
		gt.NoError(t, repo.JobRunEvent().Append(ctx, ev4)).Required()
		gt.NoError(t, repo.JobRunEvent().Append(ctx, ev2)).Required()

		got, err := repo.JobRunEvent().List(ctx, key, runID)
		gt.NoError(t, err).Required()
		gt.Array(t, got).Length(4).Required()

		// LLM_REQUEST
		gt.Number(t, got[0].Sequence).Equal(1)
		gt.Value(t, got[0].Kind).Equal(model.JobRunEventKindLLMRequest)
		gt.Value(t, got[0].LLMRequest).NotNil()
		gt.String(t, got[0].LLMRequest.Model).Equal("claude-opus-4-7")
		gt.String(t, got[0].LLMRequest.ConversationID).Equal("conv-1")
		gt.Number(t, got[0].LLMRequest.MessagesPrefixLen).Equal(3)
		gt.Array(t, got[0].LLMRequest.Messages).Length(1).Required()
		gt.String(t, got[0].LLMRequest.Messages[0].Role).Equal("user")
		gt.Array(t, got[0].LLMRequest.Messages[0].Contents).Length(1).Required()
		gt.String(t, got[0].LLMRequest.Messages[0].Contents[0].Type).Equal("text")
		gt.String(t, got[0].LLMRequest.Messages[0].Contents[0].Text).Equal("investigate case")
		gt.Array(t, got[0].LLMRequest.Tools).Length(1).Required()
		gt.String(t, got[0].LLMRequest.Tools[0].Name).Equal("slack_search")
		gt.String(t, got[0].LLMRequest.Tools[0].Description).Equal("search slack")

		// LLM_RESPONSE
		gt.Number(t, got[1].Sequence).Equal(2)
		gt.Value(t, got[1].Kind).Equal(model.JobRunEventKindLLMResponse)
		gt.Array(t, got[1].LLMResponse.Texts).Length(1).Required()
		gt.String(t, got[1].LLMResponse.Texts[0]).Equal("let me search")
		gt.Array(t, got[1].LLMResponse.FunctionCalls).Length(1).Required()
		gt.String(t, got[1].LLMResponse.FunctionCalls[0].ID).Equal("abc")
		gt.String(t, got[1].LLMResponse.FunctionCalls[0].Name).Equal("slack_search")
		gt.String(t, got[1].LLMResponse.FunctionCalls[0].ArgumentsJSON).Equal(`{"q":"foo"}`)
		gt.Number(t, got[1].LLMResponse.InputTokens).Equal(100)
		gt.Number(t, got[1].LLMResponse.OutputTokens).Equal(50)
		gt.Number(t, got[1].LLMResponse.CacheCreationInputTokens).Equal(30)
		gt.Number(t, got[1].LLMResponse.CacheReadInputTokens).Equal(60)
		gt.Number(t, got[1].LLMResponse.DurationMs).Equal(1234)

		// TOOL_CALL
		gt.Number(t, got[2].Sequence).Equal(3)
		gt.Value(t, got[2].Kind).Equal(model.JobRunEventKindToolCall)
		gt.Number(t, got[2].ParentSequence).Equal(2)
		gt.String(t, got[2].ToolCall.ToolName).Equal("slack_search")
		gt.String(t, got[2].ToolCall.ArgumentsJSON).Equal(`{"q":"foo"}`)
		gt.String(t, got[2].ToolCall.ResultJSON).Equal(`{"hits":3}`)
		gt.Bool(t, got[2].ToolCall.IsError).False()
		gt.Bool(t, got[2].ToolCall.StartedAt.Equal(ev3.ToolCall.StartedAt)).True()
		gt.Bool(t, got[2].ToolCall.EndedAt.Equal(ev3.ToolCall.EndedAt)).True()

		// RUN_ERROR
		gt.Number(t, got[3].Sequence).Equal(4)
		gt.Value(t, got[3].Kind).Equal(model.JobRunEventKindRunError)
		gt.String(t, got[3].RunError.Stage).Equal("execute")
		gt.String(t, got[3].RunError.Message).Equal("boom")
	})

	t.Run("Append rejects duplicate Sequence", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("ws")
		now := time.Now().UTC().Truncate(time.Millisecond)
		ev := &model.JobRunEvent{
			WorkspaceID: key.WorkspaceID,
			CaseID:      key.CaseID,
			JobID:       key.JobID,
			RunID:       "run-dup",
			TraceID:     "trace-dup",
			EventID:     "ev-dup",
			Sequence:    1,
			OccurredAt:  now,
			Kind:        model.JobRunEventKindLLMRequest,
			Phase:       "execute",
			LLMRequest:  &model.LLMRequestPayload{Model: "m"},
		}
		gt.NoError(t, repo.JobRunEvent().Append(ctx, ev)).Required()
		err := repo.JobRunEvent().Append(ctx, ev)
		gt.Error(t, err).Is(interfaces.ErrJobRunEventExists)
	})

	t.Run("List returns empty for absent run", func(t *testing.T) {
		repo := newRepo(t)
		key := newJobRunKey("absent")
		got, err := repo.JobRunEvent().List(ctx, key, "missing-run")
		gt.NoError(t, err).Required()
		gt.Array(t, got).Length(0)
	})
}

func TestJobRunLogRepository_Memory(t *testing.T) {
	t.Parallel()
	runJobRunLogRepositoryTest(t, func(t *testing.T) interfaces.Repository {
		return memory.New()
	})
}

func TestJobRunLogRepository_Firestore(t *testing.T) {
	t.Parallel()
	runJobRunLogRepositoryTest(t, newFirestoreRepository)
}

func TestJobRunEventRepository_Memory(t *testing.T) {
	t.Parallel()
	runJobRunEventRepositoryTest(t, func(t *testing.T) interfaces.Repository {
		return memory.New()
	})
}

func TestJobRunEventRepository_Firestore(t *testing.T) {
	t.Parallel()
	runJobRunEventRepositoryTest(t, newFirestoreRepository)
}
