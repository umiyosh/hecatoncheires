# BigQuery Export

The `export` subcommand writes the current data of every configured workspace to
BigQuery for analysis. Each run is a **full refresh** ("洗替"): every table is
replaced with the latest snapshot, so BigQuery always mirrors the current state
rather than accumulating history.

- One **BigQuery dataset per workspace** (schemas differ per workspace because
  custom fields differ, and dataset-level IAM keeps access separated).
- One **table per entity** within each dataset: `cases`, `actions`, `memos`,
  `job_runs`, `job_run_logs`, `job_run_events`, `knowledge`, `tags`.
- Per-workspace **custom fields** are expanded into typed `field_<id>` columns.
- **The destination's schema is whatever the export produces, every run.** The
  previous schema is not consulted, so a column whose type or mode changed is
  replaced rather than rejected, and a column no longer produced disappears. No
  operator step is ever required to reconcile a schema.

Writes use the BigQuery **Storage Write API** (`managedwriter`, pending stream).

## Usage

```
hecatoncheires export \
  --global-config ./global.toml \
  --config ./workspaces/ \
  --repository-backend firestore \
  --firestore-project-id my-firestore-project
```

The command reads existing flags only — there are **no new CLI flags or
environment variables**. The BigQuery destination and the workspace→dataset
mapping live in the `[export]` section of the `--global-config` file. Run it once
(e.g. from a scheduled job) to refresh every configured workspace.

Authentication uses Application Default Credentials (ADC), like the Firestore /
Cloud Storage integrations.

## Configuration (`[export]` in the global config)

The `[export]` section goes in a file passed via `--global-config`
(`HECATONCHEIRES_GLOBAL_CONFIG`) — the same deployment-wide file that holds
`[[workspace_group]]`. Only one global-config file may declare `[export]`.

```toml
[export]
# Default privacy policy for every workspace: whether to ALSO export private
# Cases (and their Actions / Memos). Default: false — private data is NOT
# exported unless you opt in. A workspace may override it (see below).
include_private = false

[export.bigquery]
# Destination GCP project (required).
project = "my-bq-project"
# BigQuery location, used only when a dataset must be created (optional).
location = "asia-northeast1"

# One mapping per workspace to export. A workspace not listed here is skipped.
# BigQuery dataset names forbid hyphens, so the dataset name is given explicitly
# rather than derived from the workspace id.
[[export.bigquery.workspace]]
id      = "sec-risk"          # workspace id (must exist in --config)
dataset = "hecato_sec_risk"   # BigQuery dataset name ([A-Za-z0-9_], <= 1024 chars)

[[export.bigquery.workspace]]
id      = "task-mgmt"
dataset = "hecato_task_mgmt"
include_private = true        # per-workspace override of the [export] default
```

`include_private` resolves per workspace: a mapping's own `include_private` wins
when set, otherwise the `[export].include_private` default applies (which itself
defaults to `false`). So private Cases are excluded everywhere unless a scope
explicitly opts in.

Validation (fails fast at startup): the BigQuery `project` must be set, every
`id` must exist in the workspace registry, each `dataset` must match
`^[A-Za-z0-9_]+$` and be at most 1024 characters, and both the ids and the
dataset names must be unique.

## What is exported

| Table | Source | Notes |
|-------|--------|-------|
| `cases` | non-draft Cases (archived included) | drafts excluded; `field_<id>` per workspace field; private cases excluded unless `include_private`; `archived_at` is null for an active Case; `due_date` is the built-in due date ([`[case] due_date`](configuration.md#built-in-case-due-date-case-due_date)), null when unset |
| `actions` | Actions (archived included) | only actions whose parent Case is exported |
| `memos` | Memos (archived included) | `field_<id>` per workspace memo field; only memos of exported cases |
| `job_runs` | Latest run state per (case, job) | only runs of exported cases; `run_count` is how many runs of the Job have taken place on the case |
| `job_run_logs` | One row per agent run against a case | only runs of exported cases; includes mention-triggered runs; carries the run's system prompt, its token / step totals, and what it cost |
| `job_run_events` | One row per LLM call, tool execution or run error | the full timeline of every exported run, payload bodies included |
| `knowledge` | Knowledge | workspace-level; embedding vector excluded |
| `tags` | Tags | workspace-level |

### Agent run tables

The three `job_run*` tables are Case-scoped and follow the same privacy rule as
Actions and Memos: a Case excluded from the export (a draft, or a private Case
when `include_private` is off) contributes no rows to any of them, so its
prompts, tool results, errors and token counts never reach BigQuery.

The keys nest:

- `job_runs` — `(workspace_id, case_id, job_id)`
- `job_run_logs` — `(workspace_id, case_id, job_id, run_id)`
- `job_run_events` — `(workspace_id, case_id, job_id, run_id, event_id)`

`job_run_logs` is not limited to TOML-configured Jobs — every case-scoped agent
run lands there, including Slack mentions handled by the case agent. The
`event_type` column discriminates them: mention runs carry `mention` (and a fresh
per-turn `job_id`), while Job runs carry their triggering event domain (`case`,
`scheduled`, `manual`).

#### Run totals on `job_run_logs`

`input_tokens` / `output_tokens` / `llm_call_count` / `tool_call_count` are the
run's totals across the calls the agent runtime itself made — the planner and its
sub-agents — accumulated while the run executes and stored on the run record, so
cost and size are available without touching `job_run_events`. A run's step count
is `llm_call_count + tool_call_count`. Interactive runs that paused for a question
accumulate across both turns. **Runs that finished before these columns existed
report zero; there is no backfill.**

Two kinds of LLM call sit **outside** these totals, and therefore outside
`cost_nano_usd` as well. Neither goes through the agent runtime, so neither
reaches the metrics it accumulates:

- **The reflection pass** (`reflection = true` on a Job). It re-sends the finished
  run's whole transcript — often the largest single input the run produces — and
  starts only after the run record has been closed. On the durable runtime, which
  is every production path, it also produces no `job_run_events` rows.
- **A call a tool makes on its own**, such as the web-fetch page screen or a
  knowledge tool's embedding. These *are* on the `job_run_events` timeline, nested
  in their tool's span.

So `SUM(cost_nano_usd)` is what the agent runtime spent, which is less than the
provider's bill for the same deployment, and a run's totals here can be lower
than what its own timeline shows.

Note that `input_tokens` and `output_tokens` also exist on `job_run_events`, where
they are one call's figures rather than the run's total. Do not sum the
`job_run_logs` columns across a run's events, or compare the two without
qualifying which table you mean.

`cost_nano_usd` is what the run spent, in 1e-9 USD, and `model` is the provider's
own name for the model it generated through. The cost is an integer in nano-USD so
a spend query sums it exactly (`SUM(cost_nano_usd) / 1e9` for dollars); it is
priced when the run ends, at the rate the deployment had configured for that model
then, so **correcting a price later does not restate past runs**. The two columns
are what makes spend attributable — group by `model`, `job_id` or `event_type` to
see where it went, within the scope the section above defines. Runs finished
before these columns existed report zero and an empty model, and are not
backfilled: the model they used was not recorded either.

`cache_creation_input_tokens` / `cache_read_input_tokens` split out the
prompt-cache share of `input_tokens`, which **already includes both** — do not add
them to it. `cache_read_input_tokens` is the part served from the provider's prompt
cache (billed at a fraction of an uncached input token); `cache_creation_input_tokens`
is the part written to it (billed at a premium). A run's cache hit rate is
`cache_read_input_tokens / input_tokens`.

Zero is not evidence that caching was off: it is also what a provider reports when
the cache simply did not hit, and the two cases are indistinguishable here. The
breakdown is also provider-dependent — **only Claude reports both halves.** OpenAI
and Gemini report the cached read count alone, so `cache_creation_input_tokens`
stays zero for them however well the cache is working; do not read it as "nothing
was cached" on those providers. As with the other totals, **runs that finished
before these columns existed report zero.**

`llm_call_count` counts every attempt to reach the model, including one that
failed before any response arrived (a provider that cannot open its stream reports
no call data). Such an attempt produces no `job_run_events` row, so
`llm_call_count` can exceed the number of `LLM_RESPONSE` events for the same run.
`tool_call_count` counts completed tool executions, successful and failed alike;
a tool that never returned is not counted.

#### The `job_run_events` timeline

One flat table holds all four event kinds so a run reads back as a single ordered
scan. `sequence` is the authoritative order within a run (document ids may
diverge under clock skew). Only the columns belonging to a row's `kind` are
populated; the rest are NULL.

| Columns | Populated for |
|---------|---------------|
| `model`, `conversation_id`, `messages_prefix_len`, `messages_json`, `tools_json` | `LLM_REQUEST` |
| `model`, `texts_json`, `function_calls_json`, `input_tokens`, `output_tokens`, `cache_creation_input_tokens`, `cache_read_input_tokens`, `duration_ms` | `LLM_RESPONSE` |
| `tool_name`, `tool_arguments_json`, `tool_result_json`, `tool_is_error`, `tool_error_message`, `tool_started_at`, `tool_ended_at` | `TOOL_CALL` |
| `error_stage`, `error_message` | `RUN_ERROR` |

**This table carries the agents' full conversation and tool payloads**, so it is
by far the largest thing the export writes. Every export is a full refresh, so
all of it is re-read from Firestore and re-written each time. Individual payload
fields are capped at 800 KiB by the trace layer (longer values are truncated
from the tail before they are persisted).

##### `messages_json` is a diff, not the whole request

An LLM conversation grows by appending: every call re-sends the history plus the
new turn. Recording the whole message list on each call therefore stored the same
messages once per call — a run with N LLM calls stored roughly N²/2 messages.

An `LLM_REQUEST` row now carries only the messages that were not already recorded:

- `conversation_id` groups the rows of one conversation. A run holds more than
  one: the agent's own, plus a separate conversation for each tool that reaches
  an LLM itself (a knowledge tool's embedding, webfetch's page analysis).
- `messages_prefix_len` is how many of that conversation's leading messages the
  earlier rows already carried.
- `messages_json` holds what follows.

To reconstruct one call's full request, concatenate — in `sequence` order — the
`messages_json` of the earlier rows with the same `conversation_id`, take the
first `messages_prefix_len` messages of that, and append this row's own. A row
with `messages_prefix_len = 0` carries the whole request on its own, which is
also how a row written before this column existed reads (`conversation_id` is
empty and `messages_prefix_len` is 0 or NULL there, so nothing needs grouping).

`tools_json` follows the same rule: the tool set is recorded on a conversation's
first row and left NULL on the rows that re-send it unchanged. It is recorded
again on any row whose set actually differs.

The run detail page in the web UI is unaffected — it is handed the reconstructed
conversations, not the stored diffs.

A single JSON column is capped at the same 800 KiB. Individual payload strings
are already truncated when recorded, but the arrays holding them are not bounded,
so a call that adds a very large turn can still produce a `messages_json` past
the cap. Such a cell is replaced by `{"oversized":true,"original_bytes":<n>}`
rather than cut at a byte offset, which would leave a value no consumer can
parse. The cap is what keeps one row inside the Storage Write API's per-request
limit, which no batching can split. Note that a replaced cell breaks the
reconstruction above for the rest of its conversation: the messages it held are
gone, so every later row's prefix refers to something that is not there.

Reading it costs one Firestore query per run, on top of one subcollection scan
per case and one log query per (case, job) pair. Mention runs each get their own
`job_id`, so a busy Case adds one of each per mention turn. The queries run
serially, and each run's events are handed to BigQuery and released before the
next run is read — this is the only table streamed at that granularity, and it is
what keeps the process's memory bounded by one run's timeline instead of by the
workspace's total volume. The other tables are small enough to be held whole.

`pending_interaction` (the question form of a run sitting at `AWAITING_INPUT`) is
deliberately not exported: it is transient state with no scalar representation.

#### Limits of the timeline

Three things the timeline does not tell you. None of them is a property of the
export — each is inherited from how the run was recorded.

**Use `process_id`, not `agent_label`, to tell one sub-agent from another.** On
the durable runtime each sub-agent is a separate agentkit Process driven by its
own claim, and every claim records through its own trace handler — so a run's
timeline interleaves the planner's calls with those of its children.
`process_id` names the Process each event was recorded by and is exact, including
on parallel runs: group by it to get one sub-agent's calls, and sum its
`LLM_RESPONSE` token columns at the run's model rate to get what that sub-agent
actually cost.

`agent_label` is **always empty** on this path. It was declared for this purpose
but no production path sets it, because a label is something a handler must be
told while the Process id is something the claim already holds. `parent_sequence`
is resolved per handler when a tool starts, so it is exact within a Process; it
never points across Processes. `sequence` and `run_id` remain exact throughout.

`process_id` is empty for events recorded before the column existed, and for the
in-process Job executor, which drives no child Processes.

**An empty payload is indistinguishable from an unrecorded one.** Both repository
backends decode a stored empty array back into a nil slice, so a response that
returned no text and a response whose text was never recorded both arrive as NULL
in `texts_json`. The event row and its scalar columns still identify the call.

**A run whose summary document was never written is missing entirely.** The export
walks `job_runs` first and reaches logs and events through it. A mention-triggered
run writes its log and events before its summary, so if that final write fails the
run is durably stored in Firestore yet never exported. Configured Jobs are not
affected: they create the summary when taking the run lease, before the log
exists.

Custom field column types: `text` / `markdown` / `url` / `select` / `user` /
`case_ref` → `STRING`; `number` → `FLOAT64`; `multi-*` → `ARRAY<STRING>`;
`date` → `STRING` (stored dates are a heterogeneous mix of RFC3339 and
`YYYY-MM-DD`, kept verbatim rather than forced into one temporal type).

## Full-refresh semantics (important)

The Storage Write API is append-only and has no truncate mode, so a refresh
cannot write over a table in place. Each table is instead refreshed in three
steps:

1. Create a throwaway **staging table** — `<table>_stg_<random>` in the same
   dataset — carrying the schema this run produces.
2. Append every row into the staging table through the Storage Write API.
3. Replace the destination with it:
   `CREATE OR REPLACE TABLE <dest> (<columns>) AS SELECT <columns> FROM <staging>`.
   The staging table is then dropped.

The swap reads the staging table with a `SELECT` rather than copying it. A table
copy (`CREATE OR REPLACE TABLE ... COPY`) operates on committed storage and does
**not** see rows still in the write-optimized storage the Storage Write API
lands them in, so a copy immediately after the append yields an empty
destination without reporting an error. The column list is spelled out because a
bare `AS SELECT *` makes every output column `NULLABLE`, which would drop the
`REQUIRED` mode from the exported schema.

Because the swap is a query, each run scans the data it just wrote — the export
now costs one full scan of the exported volume per run on top of the write.

Two consequences matter to consumers:

- **The destination is only touched by step 3.** If anything fails before it,
  the destination keeps the previous snapshot; it is never left empty or
  half-written. The swap itself is a single statement. This is also what makes
  the streamed `job_run_events` table safe: rows reach the staging table as each
  run is read, and a read that fails partway abandons the staging table without
  ever reaching step 3, so a partial timeline is never published.
- **A run interrupted during step 3 leaves the outcome unknown.** The swap is a
  BigQuery query job: if the process is cancelled or times out while waiting for
  it, the job keeps running server-side. The export asks BigQuery to cancel it
  and drops the staging table (both on a context detached from the cancelled
  one, so they still run), but `jobs.cancel` is asynchronous and a swap that
  already committed cannot be undone. The error says so; treat the destination
  as "either the previous snapshot or this run's" until the next run settles it.
- **The destination's schema is replaced wholesale.** Column descriptions,
  policy tags, table labels and table-level IAM do not survive a run. Grant
  access at the dataset level, and keep any column metadata in a view rather
  than on the exported table.

The Storage Write destination is always a brand-new table name. Deleting a table
and recreating it under the same name leaves the write backend's metadata stale
for a while, and appends can then be routed to the deleted table and the rows
lost without an error; writing only to fresh names avoids that entirely.

**Run `export` as a single instance at a time.** The command does **not** take a
distributed lock. Two overlapping runs each write their own staging table, so no
rows are duplicated, but the destination ends up holding whichever snapshot
swapped last. If you schedule it, ensure the schedule interval exceeds the run
time.

A staging table left behind by a crashed run is not an operator problem: every
staging table is created with an expiration a few hours out, so BigQuery
reclaims it.

Rows are appended in batches bounded by both row count and encoded size, because
the Storage Write API rejects an `AppendRows` request larger than 10 MB and that
limit cannot be raised.

## Required IAM

The identity running `export` needs, on the destination project/datasets, roughly
`roles/bigquery.dataEditor` plus `roles/bigquery.jobUser`:

- create datasets / tables, including the per-run staging tables
  (`bigquery.datasets.create`, `bigquery.tables.create`)
- delete the staging tables (`bigquery.tables.delete`)
- run jobs and read/write table data — including the Storage Write API and the
  `CREATE OR REPLACE TABLE ... AS SELECT` swap (`bigquery.jobs.create`,
  `bigquery.tables.get`, `bigquery.tables.getData`,
  `bigquery.tables.updateData`)

## Live tests

The end-to-end tests write to a real BigQuery dataset and are gated on
environment variables (skipped when unset). Point them at a throwaway dataset —
the tests create and drop their own tables.

```
TEST_BIGQUERY_PROJECT_ID   # gate; the destination project
TEST_BIGQUERY_DATASET_ID   # a dedicated test dataset (tables are created/dropped)
TEST_BIGQUERY_LOCATION     # optional; used only if a dataset must be created
```

Run:

```
TEST_BIGQUERY_PROJECT_ID=my-proj TEST_BIGQUERY_DATASET_ID=export_test \
  go test ./pkg/usecase/export/...
```

## Future

A Cloud Storage sink is anticipated: the exporter writes through a generic
`Sink` interface, so a second sink can be added without touching the
read/normalize logic. Only BigQuery is implemented today.
