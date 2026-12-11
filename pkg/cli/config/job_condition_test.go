package config_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/m-mizutani/gt"
	"github.com/m-mizutani/hecatoncheires/pkg/cli/config"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
)

// parseJobWithCondition parses a workspace holding one scheduled Job whose
// [job.condition] table is conditionBody.
func parseJobWithCondition(t *testing.T, conditionBody, baseDir string) (*model.Job, error) {
	t.Helper()
	doc := fmt.Sprintf(`
[workspace]
id = "incidents"
name = "Incidents"

[[job]]
id = "progress"
prompt = "Report progress on {{ .Case.Title }}"
events.scheduled = { every = "15m" }

%s
`, conditionBody)
	configs, err := config.ParseWorkspaceConfigs([]config.WorkspaceConfigSource{
		{Name: "incidents.toml", Data: []byte(doc), BaseDir: baseDir},
	})
	if err != nil {
		return nil, err
	}
	gt.Array(t, configs[0].Jobs).Length(1).Required()
	return configs[0].Jobs[0], nil
}

func evalRun(t *testing.T, j *model.Job, in model.JobConditionInput) bool {
	t.Helper()
	var res model.JobConditionResult
	gt.NoError(t, j.Condition.Query(context.Background(), model.JobConditionQuery, in, &res)).Required()
	return res.Run
}

func TestJobCondition_PolicyIsCompiledRelativeToTheConfig(t *testing.T) {
	j, err := parseJobWithCondition(t, `
[job.condition]
policy = ["job_condition/recent_with_messages.rego"]
`, "testdata")
	gt.NoError(t, err).Required()
	gt.Value(t, j.Condition).NotNil().Required()

	active := model.JobConditionInput{
		Case:    model.JobConditionCase{NewMessageCount: 3, SecondsSinceCreated: 3600},
		Channel: &model.JobConditionChannel{ID: "C1"},
	}
	gt.Bool(t, evalRun(t, j, active)).True()

	quiet := active
	quiet.Case.NewMessageCount = 0
	gt.Bool(t, evalRun(t, j, quiet)).False()

	old := active
	old.Case.SecondsSinceCreated = 73 * 3600
	gt.Bool(t, evalRun(t, j, old)).False()

	archived := active
	archived.Channel = &model.JobConditionChannel{ID: "C1", Archived: true}
	gt.Bool(t, evalRun(t, j, archived)).False()

	// The policy reads the channel and the message count, so both are built.
	gt.Value(t, j.ConditionReads).NotNil().Required()
	gt.Bool(t, j.ConditionReads.Channel).True()
	gt.Bool(t, j.ConditionReads.NewMessageCount).True()
}

// A policy that never refers to the channel or the message count spares the
// runner the Slack request and the message query.
func TestJobCondition_ReadsOnlyWhatThePolicyRefersTo(t *testing.T) {
	j, err := parseJobWithCondition(t, `
[job.condition]
policy = ["job_condition/fields_only.rego"]
`, "testdata")
	gt.NoError(t, err).Required()
	gt.Value(t, j.ConditionReads).NotNil().Required()
	gt.Bool(t, j.ConditionReads.Channel).False()
	gt.Bool(t, j.ConditionReads.NewMessageCount).False()
}

func TestJobCondition_SectionAbsentLeavesTheJobUnconditional(t *testing.T) {
	j, err := parseJobWithCondition(t, "", "testdata")
	gt.NoError(t, err).Required()
	gt.Value(t, j.Condition).Nil()
	gt.Value(t, j.ConditionReads).Nil()
}

func TestJobCondition_LoadFailures(t *testing.T) {
	cases := []struct {
		name string
		body string
		is   error
	}{
		{"empty policy list", "[job.condition]\npolicy = []", config.ErrJobConditionPolicyEmpty},
		{"empty path", "[job.condition]\npolicy = [\"\"]", config.ErrJobConditionPolicyEmpty},
		{"trial evaluation fails", "[job.condition]\npolicy = [\"job_condition/conflicting_run.rego\"]", config.ErrJobConditionTrialFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseJobWithCondition(t, tc.body, "testdata")
			gt.Error(t, err).Is(tc.is)
		})
	}

	t.Run("missing file", func(t *testing.T) {
		_, err := parseJobWithCondition(t, "[job.condition]\npolicy = [\"job_condition/nope.rego\"]", "testdata")
		gt.Value(t, err).NotNil()
	})
	t.Run("syntax error", func(t *testing.T) {
		_, err := parseJobWithCondition(t, "[job.condition]\npolicy = [\"job_condition/syntax_error.rego\"]", "testdata")
		gt.Value(t, err).NotNil()
	})
}

// A document submitted without a base directory must not read any policy
// file, so the condition stays uncompiled and no path is opened.
func TestJobCondition_NoBaseDirReadsNoFile(t *testing.T) {
	j, err := parseJobWithCondition(t, `
[job.condition]
policy = ["job_condition/nope.rego"]
`, "")
	gt.NoError(t, err).Required()
	gt.Value(t, j.Condition).Nil()
	gt.Value(t, j.ConditionReads).Nil()
}
