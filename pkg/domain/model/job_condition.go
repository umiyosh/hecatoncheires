package model

import "context"

// JobConditionQuery is the Rego query a Job's run condition is evaluated with.
// It names the whole package, as authz.WorkspaceQuery does: a package that
// exists always evaluates to an object, so a policy whose run rules all fail
// reads as "run missing" (do not run) instead of "no evaluation result".
const JobConditionQuery = "data.job"

// JobConditionEvaluator is the slice of interfaces.PolicyClient a Job's run
// condition needs. It is declared here, rather than referring to the
// interfaces package, because the domain model must not import it.
type JobConditionEvaluator interface {
	Query(ctx context.Context, query string, input, out any) error
}

// JobConditionInput is the document a Job's run condition receives as `input`.
// Every elapsed figure is precomputed from Now so a policy never reads the
// clock and an `opa test` can pin the moment it judges.
type JobConditionInput struct {
	// Now is the evaluation time, RFC3339 in UTC.
	Now string `json:"now"`

	Job   JobConditionJob   `json:"job"`
	Event JobConditionEvent `json:"event"`
	Case  JobConditionCase  `json:"case"`
	Today JobConditionToday `json:"today"`

	// Channel describes the Case's Slack channel. Nil when the Case has no
	// channel or the deployment has no Slack client to ask.
	Channel *JobConditionChannel `json:"channel"`
}

// JobConditionReads says which parts of JobConditionInput that cost a call
// of their own a condition policy refers to. Everything else in the input is
// built from the Case and the run record, which are read anyway.
type JobConditionReads struct {
	// Channel is input.channel: one Slack conversations.info request.
	Channel bool
	// NewMessageCount is input.case.new_message_count: one query of the
	// Case's stored messages.
	NewMessageCount bool
}

// JobConditionJob describes the Job being considered.
type JobConditionJob struct {
	ID string `json:"id"`
	// LastRunAt is the end of the Job's last run on this Case, RFC3339 in UTC;
	// empty when it never ran here.
	LastRunAt string `json:"last_run_at"`
	// SecondsSinceLastRun is -1 when the Job never ran on this Case, and never
	// negative otherwise: a last run stamped ahead of this clock reads as 0.
	SecondsSinceLastRun int64 `json:"seconds_since_last_run"`
	// RunCount is how many runs of this Job have succeeded on this Case. A
	// run this condition kept away, and a failed run, are not counted.
	RunCount int64 `json:"run_count"`
}

// JobConditionToday describes the day Now falls on, judged by the workspace's
// [calendar] (its time zone and holidays).
type JobConditionToday struct {
	IsBusinessDay bool `json:"is_business_day"`
}

// JobConditionEvent describes what triggered the evaluation.
type JobConditionEvent struct {
	// Domain is "case" or "scheduled".
	Domain string `json:"domain"`
	// Lifecycle is the case lifecycle ("created" / "closed") for the case
	// domain, empty otherwise.
	Lifecycle string `json:"lifecycle"`
}

// JobConditionCase is the Case the Job would run on.
type JobConditionCase struct {
	ID          int64    `json:"id"`
	Title       string   `json:"title"`
	Status      string   `json:"status"`
	BoardStatus string   `json:"board_status"`
	IsPrivate   bool     `json:"is_private"`
	IsTest      bool     `json:"is_test"`
	ReporterID  string   `json:"reporter_id"`
	AssigneeIDs []string `json:"assignee_ids"`
	// Fields maps a field id to its stored value: a string for text, select,
	// user, url and date fields, a number for number fields, and a list of
	// strings for multi-select and multi-user fields.
	Fields map[string]any `json:"fields"`

	CreatedAt string `json:"created_at"`
	// SecondsSinceCreated is how long ago the Case was created, never negative.
	SecondsSinceCreated int64 `json:"seconds_since_created"`
	// BusinessDaysSinceCreated counts business days ([calendar]) since the
	// Case was created.
	BusinessDaysSinceCreated int `json:"business_days_since_created"`
	// BusinessDaysSinceDate maps each date field that holds a value to the
	// business days elapsed since that date. A date field that records when an
	// incident was resolved is how a policy reads "N business days after
	// resolution".
	BusinessDaysSinceDate map[string]int `json:"business_days_since_date"`

	// NewMessageCount is the number of channel messages stored since the Job's
	// last run on this Case (all stored messages when it never ran), counted up
	// to NewMessageCountCap. The bot's own posts are never stored, so they do
	// not count.
	NewMessageCount int `json:"new_message_count"`
}

// NewMessageCountCap bounds JobConditionCase.NewMessageCount: counting stops
// there, so a busy channel costs one bounded read per evaluation.
const NewMessageCountCap = 100

// JobConditionChannel describes the Case's Slack channel as Slack reports it at
// evaluation time.
type JobConditionChannel struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Archived bool   `json:"archived"`
}

// JobConditionResult is decoded from the whole job package document; any
// other rule in the package is ignored. A missing run decodes as false.
type JobConditionResult struct {
	Run bool `json:"run"`
}
