package config

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/adapter/policy"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
)

// JobConditionSection is the [job.condition] table of a [[job]] entry.
type JobConditionSection struct {
	// Policy lists Rego files or directories (walked recursively), relative
	// to the config file's directory. The policy is queried as
	// model.JobConditionQuery and runs the Job only when it sets run = true.
	Policy []string `toml:"policy"`
}

// jobConditionTrialInputs returns the inputs compile evaluates a freshly
// compiled policy against: a Case with a channel, and one whose channel could
// not be described. They are the two shapes a runtime evaluation produces.
func jobConditionTrialInputs(jobID string) []jobConditionTrial {
	now := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	base := model.JobConditionInput{
		Now: now.Format(time.RFC3339),
		Job: model.JobConditionJob{ID: jobID, SecondsSinceLastRun: -1},
		Event: model.JobConditionEvent{
			Domain: string(model.JobEventDomainScheduled),
		},
		Case: model.JobConditionCase{
			ID:                    1,
			Title:                 "trial case",
			Status:                "OPEN",
			AssigneeIDs:           []string{},
			Fields:                map[string]any{},
			CreatedAt:             now.Format(time.RFC3339),
			BusinessDaysSinceDate: map[string]int{},
		},
	}
	withChannel := base
	withChannel.Channel = &model.JobConditionChannel{ID: "C00000000", Name: "trial-channel"}
	return []jobConditionTrial{
		{name: "case_with_channel", input: withChannel},
		{name: "case_without_channel", input: base},
	}
}

// jobConditionTrial is one input a freshly compiled condition policy is evaluated
// against, named so a failure says which shape broke the policy.
type jobConditionTrial struct {
	name  string
	input model.JobConditionInput
}

// compile resolves Policy against baseDir, compiles it, and trial-evaluates
// it. It also returns which of the input's costly parts the policy refers to
// (see model.JobConditionReads). A nil section returns nils: the Job runs
// unconditionally. baseDir == "" selects structural-validation mode: the paths
// are checked for emptiness only and no file is read, so it also returns nils.
func (s *JobConditionSection) compile(baseDir, jobID string) (model.JobConditionEvaluator, *model.JobConditionReads, error) {
	if s == nil {
		return nil, nil, nil
	}
	if len(s.Policy) == 0 {
		return nil, nil, goerr.Wrap(ErrJobConditionPolicyEmpty, "[job.condition] policy lists no path")
	}
	for i, p := range s.Policy {
		if p == "" {
			return nil, nil, goerr.Wrap(ErrJobConditionPolicyEmpty, "[job.condition] policy has an empty path", goerr.V("index", i))
		}
	}
	// A document submitted over HTTP has no directory of its own; reading its
	// paths against the server's filesystem would turn config submission into
	// an arbitrary file read (see WorkspaceConfigSource.BaseDir).
	if baseDir == "" {
		return nil, nil, nil
	}

	paths := make([]string, len(s.Policy))
	for i, p := range s.Policy {
		if filepath.IsAbs(p) {
			paths[i] = p
		} else {
			paths[i] = filepath.Join(baseDir, p)
		}
	}
	pc, err := policy.New(paths)
	if err != nil {
		return nil, nil, goerr.Wrap(err, "failed to compile job condition policy", goerr.V("policy", s.Policy))
	}

	for _, t := range jobConditionTrialInputs(jobID) {
		var res model.JobConditionResult
		if err := pc.Query(context.Background(), model.JobConditionQuery, t.input, &res); err != nil {
			return nil, nil, goerr.Wrap(errors.Join(ErrJobConditionTrialFailed, err),
				"job condition policy failed a trial evaluation",
				goerr.V("policy", s.Policy), goerr.V("trial", t.name))
		}
	}
	refs, err := policy.ReferencedInputs(paths)
	if err != nil {
		return nil, nil, goerr.Wrap(err, "failed to read job condition policy references", goerr.V("policy", s.Policy))
	}
	reads := &model.JobConditionReads{
		Channel:         refs.Reads("channel"),
		NewMessageCount: refs.Reads("case", "new_message_count"),
	}
	return pc, reads, nil
}
