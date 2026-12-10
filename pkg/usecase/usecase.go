package usecase

import (
	"context"
	"time"

	"github.com/gollem-dev/gollem"
	"github.com/gollem-dev/gollem/trace"
	"github.com/m-mizutani/hecatoncheires/pkg/agent/tool/github"
	notiontool "github.com/m-mizutani/hecatoncheires/pkg/agent/tool/notion"
	slacktool "github.com/m-mizutani/hecatoncheires/pkg/agent/tool/slack"
	"github.com/m-mizutani/hecatoncheires/pkg/agent/tool/webfetch"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/semantic"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/semantic/definition"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/types"
	"github.com/m-mizutani/hecatoncheires/pkg/service/notion"
	"github.com/m-mizutani/hecatoncheires/pkg/service/slack"
)

type UseCases struct {
	repo                     interfaces.Repository
	workspaceRegistry        *model.WorkspaceRegistry
	workspaceGroups          *model.WorkspaceGroupRegistry
	notion                   notion.Service
	notionTool               notiontool.Client
	slackService             slack.Service
	slackAdminService        slack.AdminService
	slackSearch              slacktool.SearchService
	slackRetriever           slacktool.MessageRetriever
	slackToolLimits          slacktool.Limits
	githubClient             *github.Client
	jiraTools                []gollem.Tool
	webfetchSettings         *webfetch.ClientConfig
	webfetchClient           *webfetch.Client
	llmClient                gollem.LLMClient
	embedClient              interfaces.EmbedClient
	historyRepo              gollem.HistoryRepository
	traceRepo                trace.Repository
	baseURL                  string
	notificationSlotDuration time.Duration
	dashboardStaleThreshold  time.Duration
	homeMessageLLMClient     gollem.LLMClient
	textDisplayer            *semantic.Displayer
	Case                     *CaseUseCase
	Action                   *ActionUseCase
	Memo                     *MemoUseCase
	Knowledge                *KnowledgeUseCase
	Tag                      *TagUseCase
	ActionStep               *ActionStepUseCase
	ActionComment            *ActionCommentUseCase
	Agent                    *AgentUseCase
	Auth                     AuthUseCaseInterface
	Slack                    *SlackUseCases
	Source                   *SourceUseCase
	Assist                   *AssistUseCase
	MentionProposal          *MentionProposalUseCase
	JobRun                   *JobRunUseCase
	Import                   *ImportUseCase
	Dashboard                *DashboardUseCase
	// WorkspaceAccess is the per-workspace authorizer shared by every usecase.
	// Never nil: without WithWorkspaceAccess it allows every workspace.
	WorkspaceAccess interfaces.WorkspaceAuthorizer
}

type Option func(*UseCases)

// WithWorkspaceAccess configures the per-workspace authorizer. Optional: when
// omitted, New uses one with no policy, which allows every workspace.
func WithWorkspaceAccess(a interfaces.WorkspaceAuthorizer) Option {
	return func(uc *UseCases) {
		uc.WorkspaceAccess = a
	}
}

func WithAuth(auth AuthUseCaseInterface) Option {
	return func(uc *UseCases) {
		uc.Auth = auth
	}
}

func WithNotion(svc notion.Service) Option {
	return func(uc *UseCases) {
		uc.notion = svc
	}
}

// WithWorkspaceGroups configures the deployment-wide workspace group registry
// (loaded from --global-config). Optional: when omitted, New defaults to an
// empty registry so WorkspaceGroups() never returns nil.
func WithWorkspaceGroups(r *model.WorkspaceGroupRegistry) Option {
	return func(uc *UseCases) {
		if r != nil {
			uc.workspaceGroups = r
		}
	}
}

func WithSlackService(svc slack.Service) Option {
	return func(uc *UseCases) {
		uc.slackService = svc
	}
}

func WithBaseURL(url string) Option {
	return func(uc *UseCases) {
		uc.baseURL = url
	}
}

func WithGitHubService(c *github.Client) Option {
	return func(uc *UseCases) {
		uc.githubClient = c
	}
}

// WithJiraTools configures the already-expanded Jira read tools (see
// pkg/agent/tool/jira). Unlike WithGitHubService this takes a plain tool
// slice, not a client: gollem exposes no exported helper to turn a
// gollem.ToolSet into []gollem.Tool, so the caller (pkg/cli/config.Jira.
// Configure) expands it once at startup before passing it in here.
func WithJiraTools(tools []gollem.Tool) Option {
	return func(uc *UseCases) {
		uc.jiraTools = tools
	}
}

// WithWebFetch configures the agent webfetch tool's HTTP-side settings. The
// shared LLM client (used for injection screening) is injected in New, so the
// tool is built only when both these settings and an LLM client are present.
func WithWebFetch(cfg webfetch.ClientConfig) Option {
	return func(uc *UseCases) {
		uc.webfetchSettings = &cfg
	}
}

func WithSlackAdminService(svc slack.AdminService) Option {
	return func(uc *UseCases) {
		uc.slackAdminService = svc
	}
}

// WithSlackSearchService configures the Slack User-token-backed search client.
// When set, the agent gains the slack__search_messages tool. Requires the
// underlying User OAuth Token to have the search:read scope.
func WithSlackSearchService(svc slacktool.SearchService) Option {
	return func(uc *UseCases) {
		uc.slackSearch = svc
	}
}

// WithSlackMessageRetriever configures the Slack User-token-backed message
// retriever used by slack__get_messages. When set, conversations.replies /
// conversations.history are called with the User token, which allows reading
// public channels without bot membership. Requires the underlying User OAuth
// Token to have the channels:history scope. nil keeps the existing Bot-token
// path (which returns not_in_channel when the bot is not a channel member).
func WithSlackMessageRetriever(svc slacktool.MessageRetriever) Option {
	return func(uc *UseCases) {
		uc.slackRetriever = svc
	}
}

// WithSlackToolLimits configures the size bounds the Slack read tools apply to
// their results. The zero value leaves both bounds disabled, so a deployment
// that wires Slack tools without calling this gets the pre-existing unbounded
// behaviour rather than a hidden default chosen here — the defaults live on the
// CLI flags (config.SlackTool).
func WithSlackToolLimits(limits slacktool.Limits) Option {
	return func(uc *UseCases) {
		uc.slackToolLimits = limits
	}
}

// WithNotionToolClient configures the agent-tool Notion client.
// When set, the agent gains the notion__search, notion__get_page and
// notion__get_database tools.
func WithNotionToolClient(c notiontool.Client) Option {
	return func(uc *UseCases) {
		uc.notionTool = c
	}
}

func WithLLMClient(client gollem.LLMClient) Option {
	return func(uc *UseCases) {
		uc.llmClient = client
	}
}

// WithEmbedClient sets the embedding client. The Memory / Knowledge similarity
// search consumers were demolished pending redesign, so the client currently
// has no production reader; the option is preserved so the upcoming redesign
// can drop similarity-search features back in without rewiring the CLI /
// usecase boundary. Configured separately from the chat completion LLM so it
// can target Gemini regardless of provider.
func WithEmbedClient(client interfaces.EmbedClient) Option {
	return func(uc *UseCases) {
		uc.embedClient = client
	}
}

// WithHistoryRepository sets the gollem.HistoryRepository used by the agent
// session flow to persist conversation history across mentions.
func WithHistoryRepository(repo gollem.HistoryRepository) Option {
	return func(uc *UseCases) {
		uc.historyRepo = repo
	}
}

// WithTraceRepository sets the trace.Repository used by the agent session
// flow to persist execution traces.
func WithTraceRepository(repo trace.Repository) Option {
	return func(uc *UseCases) {
		uc.traceRepo = repo
	}
}

// WithNotificationSlotDuration sets the rolling window length used to
// aggregate Slack channel-side change notifications into a single editable
// message. Pass 0 (the default) to disable aggregation, restoring the legacy
// per-event reply_broadcast path.
func WithNotificationSlotDuration(d time.Duration) Option {
	return func(uc *UseCases) {
		uc.notificationSlotDuration = d
	}
}

// WithDashboardStaleThreshold sets the age after which an open Case with no
// update is flagged as stalled on the home dashboard. A non-positive value
// disables stale detection (Stalled is always false).
func WithDashboardStaleThreshold(d time.Duration) Option {
	return func(uc *UseCases) {
		uc.dashboardStaleThreshold = d
	}
}

// WithHomeMessageLLMClient sets a dedicated LLM client for the home greeting.
// When omitted, the shared chat LLM client (WithLLMClient) is used if present;
// when neither is set, the greeting is disabled (GenerateHomeMessage returns "").
func WithHomeMessageLLMClient(client gollem.LLMClient) Option {
	return func(uc *UseCases) {
		uc.homeMessageLLMClient = client
	}
}

func New(repo interfaces.Repository, registry *model.WorkspaceRegistry, opts ...Option) *UseCases {
	uc := &UseCases{
		repo:              repo,
		workspaceRegistry: registry,
		// Default to a non-nil empty registry so WorkspaceGroups() never
		// returns nil; WithWorkspaceGroups overrides it when supplied.
		workspaceGroups: model.NewWorkspaceGroupRegistry(),
	}

	for _, opt := range opts {
		opt(uc)
	}
	if uc.WorkspaceAccess == nil {
		uc.WorkspaceAccess = allowAllWorkspaces()
	}

	// Build the webfetch client only when both the HTTP settings (WithWebFetch)
	// and an LLM client (WithLLMClient) are present. The LLM screen is the only
	// injection defense in this codebase, so webfetch fails closed (stays nil)
	// without an LLM client.
	if uc.webfetchSettings != nil && uc.llmClient != nil {
		cfg := *uc.webfetchSettings
		cfg.LLM = uc.llmClient
		uc.webfetchClient = webfetch.NewClient(cfg)
	}

	// Assign only a non-nil service: a nil slack.Service stored in the
	// ChannelNameLookup field would still be a non-nil interface value.
	displayDeps := semantic.Deps{}
	if uc.slackService != nil {
		displayDeps.SlackChannelNames = uc.slackService
	}
	uc.textDisplayer = semantic.NewDisplayer(displayDeps)

	uc.Case = NewCaseUseCase(repo, registry, uc.slackService, uc.slackAdminService, uc.baseURL)
	uc.Case.workspaceAccess = uc.WorkspaceAccess
	slotCoord := newNotificationSlotCoordinator(repo.NotificationSlot(), uc.slackService, uc.notificationSlotDuration, nil)
	uc.Action = NewActionUseCase(repo, registry, uc.slackService, uc.baseURL, slotCoord)
	uc.Action.workspaceAccess = uc.WorkspaceAccess
	uc.Memo = NewMemoUseCase(repo, registry)
	uc.Knowledge = NewKnowledgeUseCase(repo, uc.embedClient)
	uc.Tag = NewTagUseCase(repo)
	uc.ActionStep = NewActionStepUseCase(repo, registry, uc.slackService, slotCoord)
	uc.ActionComment = NewActionCommentUseCase(repo, registry, uc.slackService, uc.baseURL, slotCoord)

	// Convert *github.Client to githubAPI interface, preserving nil-ness:
	// passing a typed nil pointer through an interface parameter would make
	// `iface == nil` evaluate false at the receiver, so we explicitly leave
	// the interface untyped when no client is configured.
	var githubSvc githubAPI
	if uc.githubClient != nil {
		githubSvc = uc.githubClient
	}
	uc.Source = NewSourceUseCase(repo, uc.notion, uc.slackService, githubSvc)
	uc.JobRun = NewJobRunUseCase(repo, registry)
	uc.Import = NewImportUseCase(repo, registry, uc.Case, uc.Action)

	// Whenever Slack is wired, the LLM client must also be wired — Slack-driven
	// flows (agent mention, mention-draft, assist) all require LLM by design.
	// The embed client is intentionally NOT enforced here: its only consumers
	// (Memory / Knowledge similarity search) were demolished pending redesign,
	// so requiring it would block minimal local-dev configurations without any
	// functional benefit. The wiring is preserved (field + WithEmbedClient
	// option) so the redesign can plug new consumers back in without changes
	// at the CLI / usecase boundary.
	if uc.slackService != nil {
		if uc.llmClient == nil {
			panic("usecase.New: LLM client is required when Slack service is configured (use WithLLMClient)")
		}
		// Agent depends on the persistent History/Trace archive. Callers
		// that drive Slack events (the serve CLI) MUST wire both; callers
		// that only use Assist (the assist CLI) may omit them, in which
		// case the Agent usecase is simply not constructed.
		if uc.historyRepo != nil && uc.traceRepo != nil {
			uc.Agent = NewAgentUseCase(AgentDeps{
				Repo:            repo,
				Registry:        registry,
				LLM:             uc.llmClient,
				HistoryRepo:     uc.historyRepo,
				TraceRepo:       uc.traceRepo,
				ActionUC:        uc.Action,
				ActionStepUC:    uc.ActionStep,
				CaseUC:          uc.Case,
				MemoUC:          uc.Memo,
				KnowledgeUC:     uc.Knowledge,
				TagUC:           uc.Tag,
				SlackService:    uc.slackService,
				SlackSearch:     uc.slackSearch,
				SlackRetriever:  uc.slackRetriever,
				NotionTool:      uc.notionTool,
				GitHubClient:    uc.githubClient,
				WebFetchClient:  uc.webfetchClient,
				EmbedClient:     uc.embedClient,
				JiraTools:       uc.jiraTools,
				WorkspaceAccess: uc.WorkspaceAccess,
			})
		} else if uc.historyRepo != nil || uc.traceRepo != nil {
			panic("usecase.New: WithHistoryRepository and WithTraceRepository must be paired")
		}
		// The assist agent's tools are built by the agent runtime's tool factory,
		// so the clients that used to be listed here now reach it through
		// agentkernel.ToolDeps in cmdAssist.
		uc.Assist = NewAssistUseCase(AssistDeps{
			Repo:     repo,
			Registry: registry,
			LLM:      uc.llmClient,
		})

		// MentionProposal is wired only when the persistent History/Trace archive
		// is configured — the agent runtime that takes its turns depends on both.
		// Without them, the open-mode path is simply not constructed (the
		// dispatcher will no-op for app_mention in unbound channels).
		if uc.historyRepo != nil && uc.traceRepo != nil {
			uc.MentionProposal = NewMentionProposalUseCase(repo, registry, uc.slackService)
			uc.MentionProposal.workspaceAccess = uc.WorkspaceAccess
		}
	}
	uc.Slack = NewSlackUseCases(repo, registry, uc.Agent, uc.MentionProposal, uc.slackService)
	uc.Slack.workspaceAccess = uc.WorkspaceAccess
	uc.Slack.cases = uc.Case

	// Dashboard is built last so it sees option-set values (stale threshold,
	// greeting LLM). The greeting uses a dedicated client when configured,
	// otherwise falls back to the shared chat LLM (nil when neither is set,
	// which simply disables the greeting).
	homeMessageLLM := uc.homeMessageLLMClient
	if homeMessageLLM == nil {
		homeMessageLLM = uc.llmClient
	}
	uc.Dashboard = newDashboardUseCase(repo, registry, uc.dashboardStaleThreshold, homeMessageLLM)
	uc.Dashboard.workspaceAccess = uc.WorkspaceAccess

	return uc
}

// WorkspaceRegistry returns the workspace registry
func (uc *UseCases) WorkspaceRegistry() *model.WorkspaceRegistry {
	return uc.workspaceRegistry
}

// WorkspaceGroups returns the workspace group registry. It is never nil (New
// initializes an empty one), so callers can List() without a nil check.
func (uc *UseCases) WorkspaceGroups() *model.WorkspaceGroupRegistry {
	return uc.workspaceGroups
}

// SlackService returns the Slack service (may be nil if not configured)
func (uc *UseCases) SlackService() slack.Service {
	return uc.slackService
}

// ResolveTextDisplays returns the supplementary information (label and link)
// shown under text field values that carry the semantic id, keyed by value.
// It is the controller's entry point, so the external lookups a semantic
// performs stay behind the usecase layer.
func (uc *UseCases) ResolveTextDisplays(ctx context.Context, id types.Semantic, values []string) (map[string]definition.Display, error) {
	return uc.textDisplayer.Resolve(ctx, id, values)
}

// WebFetchClient returns the agent webfetch client (nil when the tool is
// disabled or no LLM client is configured). Exposed so the Job runtime wiring
// can bind the same client into the Job tool set.
func (uc *UseCases) WebFetchClient() *webfetch.Client {
	return uc.webfetchClient
}

// SlackSearchService returns the Slack User-token-backed search client
// (nil when no User OAuth Token was configured). Exposed so the Job runtime
// wiring can bind slack__search_messages into the Job tool set.
func (uc *UseCases) SlackSearchService() slacktool.SearchService {
	return uc.slackSearch
}

// SlackMessageRetriever returns the Slack User-token-backed message retriever
// (nil when no User OAuth Token was configured). Exposed so the Job runtime
// wiring can let slack__get_messages read channels the bot has not joined.
func (uc *UseCases) SlackMessageRetriever() slacktool.MessageRetriever {
	return uc.slackRetriever
}

// SlackToolLimits returns the size bounds the Slack read tools apply to their
// results. Exposed so the Job runtime wiring binds the same bounds the agent
// Kernel gets — an in-process Job that skipped them would be the one path where
// the flag does not hold.
func (uc *UseCases) SlackToolLimits() slacktool.Limits {
	return uc.slackToolLimits
}

// NotionToolClient returns the agent-tool Notion client (nil when no Notion
// token was configured). Exposed so the Job runtime wiring can bind
// notion__search / notion__get_page / notion__get_database into the Job tool set.
func (uc *UseCases) NotionToolClient() notiontool.Client {
	return uc.notionTool
}

// GitHubToolClient returns the agent-tool GitHub client (nil when no GitHub App
// was configured). Exposed so the agent runtime wiring can bind the GitHub read
// tools into the agent tool set.
func (uc *UseCases) GitHubToolClient() *github.Client {
	return uc.githubClient
}
