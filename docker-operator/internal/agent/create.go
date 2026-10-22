package agent

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/psenna/ai-sandbox/docker-operator/internal/config"
	"github.com/psenna/ai-sandbox/docker-operator/internal/dockerclient"
	"github.com/psenna/ai-sandbox/docker-operator/internal/filestore"
	"github.com/psenna/ai-sandbox/docker-operator/internal/registry"
	"github.com/psenna/ai-sandbox/docker-operator/internal/store"
)

// ErrNoAnthropicAuth is returned by Create for a backend=anthropic request
// when no Anthropic account has been stored yet; by Update, and by the
// wake-agent path, when the resolved account id (an explicit pin, or the
// operator default) still comes up empty; and for the dangling-pin case --
// an agent's previously-valid AnthropicAccountID no longer names a stored
// account (it was deleted after the agent was pinned to it). internal/api
// maps it to a 409 ("configure the Anthropic account first").
var ErrNoAnthropicAuth = errors.New("no Anthropic credential is configured")

// ErrUnknownAnthropicAccount is returned by Create for an explicit
// CreateRequest.AccountID that names no stored account, and by Rename for a
// PATCH account_id that names no stored account. internal/api maps it to a
// 400.
var ErrUnknownAnthropicAccount = errors.New("unknown anthropic account")

// ErrInvalidBackend is returned by Create for a backend that is neither
// config.BackendOllama nor config.BackendAnthropic.
var ErrInvalidBackend = errors.New("invalid agent backend")

// ErrInvalidHarness is returned by Create for a harness that is neither
// config.HarnessClaudeCode nor config.HarnessOpenCode.
var ErrInvalidHarness = errors.New("invalid agent harness")

// ErrIncompatibleHarness is returned by Create when the RESOLVED harness and
// backend cannot be combined (v1: opencode + anthropic). The check must run
// on the resolved pair, not the request's: a request that names opencode and
// no backend at all still lands on anthropic when the operator's
// DefaultBackend is anthropic.
var ErrIncompatibleHarness = errors.New("incompatible agent harness and backend")

// ErrInvalidRepo is returned by Create for a non-empty CreateRequest.Repo
// that is not a plausible owner/repo(.git) reference.
var ErrInvalidRepo = errors.New("invalid agent repo")

// ErrInvalidOllamaURL is returned by Create for a non-empty
// CreateRequest.OllamaURL that is not a plausible http/https base URL.
var ErrInvalidOllamaURL = errors.New("invalid agent ollama_url")

// ErrInvalidAutoCompactThreshold is returned by Create for a non-empty
// AutoCompactThreshold that is not an integer between 50 and 100.
var ErrInvalidAutoCompactThreshold = errors.New("invalid agent auto_compact_threshold")

// ErrInvalidAutoMode is returned by Create for an AutoMode that is not "",
// config.AutoModeOn or config.AutoModeOff.
var ErrInvalidAutoMode = errors.New("invalid agent auto_mode")

// IsNoAnthropicAuth / IsInvalidBackend / IsInvalidRepo / IsInvalidOllamaURL /
// IsInvalidAutoCompactThreshold / IsInvalidAutoMode let internal/api map the
// create-time request errors without importing the sentinels by name.
func IsNoAnthropicAuth(err error) bool     { return errors.Is(err, ErrNoAnthropicAuth) }
func IsInvalidBackend(err error) bool      { return errors.Is(err, ErrInvalidBackend) }
func IsInvalidHarness(err error) bool      { return errors.Is(err, ErrInvalidHarness) }
func IsIncompatibleHarness(err error) bool { return errors.Is(err, ErrIncompatibleHarness) }
func IsInvalidRepo(err error) bool         { return errors.Is(err, ErrInvalidRepo) }
func IsInvalidOllamaURL(err error) bool    { return errors.Is(err, ErrInvalidOllamaURL) }
func IsInvalidAutoCompactThreshold(err error) bool {
	return errors.Is(err, ErrInvalidAutoCompactThreshold)
}
func IsInvalidAutoMode(err error) bool         { return errors.Is(err, ErrInvalidAutoMode) }
func IsUnknownAnthropicAccount(err error) bool { return errors.Is(err, ErrUnknownAnthropicAccount) }

// resolvedBackend is everything about an agent's LLM backend that its
// container environment needs, worked out once in Create from the request,
// the operator config and -- for the anthropic backend -- a named account
// resolved from the Anthropic accounts store. It is threaded through the
// build sequence rather than re-read, so an account change mid-create cannot
// half-apply.
type resolvedBackend struct {
	kind      string // config.BackendOllama | config.BackendAnthropic
	model     string // ollama only: the default/opus tier
	fastModel string // ollama only: the sonnet/haiku tier
	ollamaURL string // ollama only: base URL (request override, else operator default)
	// anthropic only: exactly one is non-empty.
	apiKey     string
	oauthToken string
	accountID  string // anthropic only
}

// dindInitScript is scripts/dind-init.sh, embedded so the operator can hand it
// to each DinD sidecar as an argument instead of bind-mounting it.
//
// A bind mount would be resolved by the DAEMON against the HOST filesystem,
// which a containerised operator has no way to name or verify; passing the
// script inline removes the filesystem from the picture entirely. go:embed
// cannot reach outside this package's directory and refuses symlinks, so this
// is a real copy of ../../../scripts/dind-init.sh -- `make dind-init-check`
// fails the build if the two ever drift.
//
//go:embed dind-init.sh
var dindInitScript string

// The labels every Docker resource the operator creates carries. They are the
// orphan-recovery mechanism -- the direct analog of the Kubernetes operator's
// owner references -- and the only thing that lets the startup reconcile pass
// tell an operator-managed container from anything else on a shared host.
const (
	// LabelManaged marks a resource as belonging to some docker-operator.
	LabelManaged = "ai-sandbox.docker-operator/managed"
	// LabelAgentID names the agent record the resource belongs to.
	LabelAgentID = "ai-sandbox.docker-operator/agent-id"
	// LabelRole says what the resource is within that agent; see Role.
	LabelRole = "ai-sandbox.docker-operator/role"

	// LabelManagedValue is the only value LabelManaged ever takes.
	LabelManagedValue = "true"
)

// Role is a resource's function within one agent, recorded in LabelRole.
type Role string

// The roles one agent's six Docker resources take.
const (
	RoleAgent           Role = "agent"
	RoleDind            Role = "dind"
	RoleDinernet        Role = "dinernet"
	RoleWorkspaceVolume Role = "workspace-volume"
	RoleConfigVolume    Role = "config-volume"
	RoleDindCacheVolume Role = "dind-cache-volume"
)

const (
	// resourcePrefix is the common prefix of every per-agent resource name,
	// matching the plan's resource-naming section.
	resourcePrefix = "docker-operator"

	// dindImage is the Docker-in-Docker sidecar image. It is a constant and
	// not configuration on purpose: the whole security model (an unprivileged
	// inner daemon under sysbox-runc) is a property of this specific image
	// plus dind-init.sh, and swapping it is not a supported configuration.
	dindImage = "docker:27-dind"

	// dindSmokeTestImage is what the sidecar's own healthcheck actually runs
	// (dindSpec's Healthcheck.Test): "docker run --rm <this> true", not
	// "docker info". A daemon that only answers "docker info" can still be
	// unable to create a single container -- confirmed for real: a sysbox-
	// backed sidecar that survives a host reboot while sysbox-mgr/sysbox-fs
	// restart underneath it keeps answering API calls but loses whatever
	// runtime-level registration made container creation (and the mount
	// setup it depends on) work, forever, until it is recreated. "docker
	// info" alone would report that sidecar healthy indefinitely. Kept
	// deliberately tiny so the smoke test itself is cheap on every healthcheck
	// interval; dind-init.sh pre-pulls this exact literal (kept in sync by
	// hand -- see its own comment) so the first healthcheck after a sidecar
	// starts doesn't have to pull it under Healthcheck.Timeout.
	dindSmokeTestImage = "busybox:1.36.1"

	// dindAlias is the DNS name the sidecar answers to on its agent's
	// dinernet, so the reused entrypoint.sh and use-docker skill's
	// DOCKER_HOST=tcp://docker:2375 keep working per agent, unchanged.
	dindAlias   = "docker"
	dindTCPPort = "2375"

	// The mount points, mirroring docker-compose.yaml's claude and docker
	// services. workspace is mounted into BOTH containers: it is the exchange
	// point between the agent and the workload containers its daemon runs.
	workspaceMount = "/workspace"
	configMount    = "/home/node/.claude-sandbox"
	dindCacheMount = "/var/lib/docker"

	// opencodeDataMount is where the SAME per-agent config volume
	// (store.Agent.ClaudeConfigVolume) is mounted for an opencode agent:
	// XDG_DATA_HOME, under which opencode keeps opencode/opencode.db -- the
	// session store --continue reads back. Deliberately the XDG default
	// ($HOME/.local/share) so the DB lands on the volume even if something
	// inside the container ignores XDG_DATA_HOME. Container-local without
	// this, which would make every Update/wake silently resume nothing.
	opencodeDataMount = "/home/node/.local/share"

	// agentStoreMount is where the centralized file store's per-agent
	// subpath (agents/<id>/ inside the shared filestore volume) is mounted
	// in the agent container. Handed to the agent as AGENT_STORE_DIR. Only
	// present when the file store is enabled.
	agentStoreMount = "/workspace/store"

	// agentSharedMount is where the file store's shared/ common area is
	// mounted -- READ-ONLY -- in every agent container. Handed to the agent
	// as AGENT_SHARED_DIR. Only the operator can write here (through the
	// /api/files endpoints); agents read shared inputs from it. Only present
	// when the file store is enabled.
	agentSharedMount = "/workspace/shared"

	// tmuxBootPath is where agent/Dockerfile bakes tmux-boot.sh, and what the
	// agent container's Cmd is overridden to at create time.
	tmuxBootPath = "/usr/local/bin/tmux-boot.sh"
	// tmuxSession is the session name tmux-boot.sh creates and that the
	// terminal bridge later attaches to.
	tmuxSession = "main"

	// dependaproxyIPPath is the file claude-code/entrypoint.sh writes at boot
	// from DEPENDAPROXY_DINERNET_IP, and that the use-docker / use-dependaproxy
	// skills read at USE time ($(cat ...)) rather than caching -- which is what
	// makes rewriting it inside an already-running container a complete fix.
	dependaproxyIPPath = workspaceMount + "/dependaproxy-ip"
)

// Options tunes the lifecycle flows' timing. The zero value is valid: every
// field falls back to a sane default, and tests shorten them.
type Options struct {
	// DindHealthTimeout bounds the wait for the DinD sidecar's healthcheck to
	// report healthy. Generous by default: the sidecar starts a whole Docker
	// daemon and then resolves and blocks a dozen registry hostnames.
	DindHealthTimeout time.Duration
	// TmuxReadyTimeout bounds the wait for tmux-boot.sh to create the main
	// session after the agent container starts.
	TmuxReadyTimeout time.Duration
	// ExecTimeout bounds one one-shot exec (the tmux session check).
	ExecTimeout time.Duration
	// PollInterval is how often the two waits above re-check.
	PollInterval time.Duration
	// StopTimeout is the grace period a container gets before SIGKILL during
	// teardown.
	StopTimeout time.Duration
	// TeardownTimeout bounds create-failure rollback, which deliberately runs
	// on a context detached from the caller's: the usual reason a create fails
	// is that its context was cancelled, and rollback must still happen.
	TeardownTimeout time.Duration
	// DindWakeRetries bounds how many additional times ensureDindRunning
	// retries starting a dind sidecar that exits immediately (rather than
	// timing out) instead of failing on the first attempt. This specifically
	// covers the startup race right after a host reboot: the docker-operator
	// container (and the sidecars it wakes back up) can come up before the
	// host's sysbox-runc systemd units have finished initializing, so the
	// very first start of a sysbox-runc container fails even though the
	// runtime is correctly installed and every later attempt succeeds.
	DindWakeRetries int
	// DindWakeRetryDelay is the pause between DindWakeRetries attempts.
	DindWakeRetryDelay time.Duration
	// DependaproxyReachableTimeout bounds how long ensureDindRunning waits,
	// after a (re)started or recreated dind sidecar reports healthy, for it
	// to actually be able to reach the dependaproxy container over the
	// dinernet -- see verifyDependaproxyReachable's doc comment for why this
	// is a separate check from the healthcheck itself.
	DependaproxyReachableTimeout time.Duration
}

func (o Options) withDefaults() Options {
	if o.DindHealthTimeout <= 0 {
		o.DindHealthTimeout = 3 * time.Minute
	}
	if o.TmuxReadyTimeout <= 0 {
		o.TmuxReadyTimeout = 60 * time.Second
	}
	if o.ExecTimeout <= 0 {
		o.ExecTimeout = 30 * time.Second
	}
	if o.PollInterval <= 0 {
		o.PollInterval = 500 * time.Millisecond
	}
	if o.StopTimeout <= 0 {
		o.StopTimeout = 10 * time.Second
	}
	if o.TeardownTimeout <= 0 {
		o.TeardownTimeout = 2 * time.Minute
	}
	if o.DindWakeRetries <= 0 {
		o.DindWakeRetries = 5
	}
	if o.DindWakeRetryDelay <= 0 {
		o.DindWakeRetryDelay = 5 * time.Second
	}
	if o.DependaproxyReachableTimeout <= 0 {
		o.DependaproxyReachableTimeout = 20 * time.Second
	}
	return o
}

// Manager is the agent reconciler: it turns store records into the concrete
// Docker resources that make up an agent, and back again.
//
// It holds no lock of its own. MAX_AGENTS is enforced by store.Create's
// single-bbolt-transaction reservation, which is already atomic across
// concurrent callers, so a mutex here would only duplicate a guarantee that
// already holds -- and would be the wrong place for it, since the store file
// is the thing being protected.
type Manager struct {
	docker dockerclient.Client
	// registries holds one tag-discovery client per harness, keyed by a
	// config.NormalizeHarness-canonical harness name. A missing or nil entry
	// disables discovery for THAT harness only (RefreshAgentImageTags then
	// records "registry client not configured" and keeps the last list); a
	// nil map disables it for both. Every other path tolerates both.
	registries map[string]registry.Client
	store      *store.Store
	cfg        config.Config
	log        *slog.Logger
	opts       Options
	// files is the centralized per-agent file store. nil when the file
	// store is disabled (config.FilestoreDir == "") or could not be opened.
	files *filestore.Store
	// inFlight records which agent IDs have an operation in flight in THIS
	// process. Reconcile consults it so a periodic pass does not mistake a
	// healthy create/update/delete/wake for a record a crash left stuck; see
	// opRegistry's doc comment for the whole argument. Its lifetime is the
	// process's, which is exactly right: a record a crash left behind has
	// nothing in flight precisely because the process that would have been
	// running its operation is gone.
	inFlight opRegistry
	// warnedUnmanaged remembers which unmanaged Docker resources this process
	// has already logged a Warn for, so a persistent orphan is warned about
	// once per boot rather than every periodic reconcile pass (see
	// reportUnmanaged). Logging only: Report.Unmanaged stays complete.
	warnedUnmanaged sync.Map
}

// NewManager returns a Manager. A nil log falls back to slog.Default.
//
// regs is the per-harness agent-image tag-discovery clients, keyed by harness
// (see config.Harnesses). It may be nil or partial: a harness with no client
// simply has no discovery -- cmd/docker-operator treats a registry client
// that cannot be built as a per-harness warning, not a fatal error.
//
// When cfg enables the centralized file store (cfg.FilestoreDir != "") the
// store is opened here; a failure is logged and the manager keeps running
// without it (agents are then created with no /workspace/store mount).
func NewManager(docker dockerclient.Client, regs map[string]registry.Client, st *store.Store, cfg config.Config, log *slog.Logger, opts Options) *Manager {
	if log == nil {
		log = slog.Default()
	}
	m := &Manager{docker: docker, registries: regs, store: st, cfg: cfg, log: log, opts: opts.withDefaults(),
		inFlight: opRegistry{refs: make(map[string]int)}}
	if cfg.FilestoreDir != "" {
		fs, err := filestore.New(cfg.FilestoreDir)
		if err != nil {
			log.Warn("the centralized file store is configured but unusable; agents will be created without /workspace/store",
				"filestore_dir", cfg.FilestoreDir, "error", err)
		} else {
			m.files = fs
		}
	}
	return m
}

// CreateRequest is the caller-supplied part of a new agent: everything else is
// derived from configuration or generated.
type CreateRequest struct {
	// Name is the human label shown in the UI. May be empty.
	Name string
	// Description is free-form text shown in the UI. May be empty.
	Description string
	// Backend is "ollama", "anthropic", or "" to use the operator's
	// DefaultBackend. Create validates it.
	Backend string
	// Harness is the CLI harness this agent runs: config.HarnessClaudeCode,
	// config.HarnessOpenCode, or "" for the built-in default
	// (HarnessClaudeCode -- there is no operator-wide harness default).
	// Create validates it, and rejects a harness/backend pair the harness
	// does not support (ErrIncompatibleHarness).
	Harness string
	// Model and FastModel override the operator's default Ollama models for
	// this one agent (default/opus tier, and sonnet/haiku tier). Empty means
	// "use the operator default". Ignored for the anthropic backend.
	Model     string
	FastModel string
	// OllamaURL overrides the operator's OLLAMA_URL for this one agent (the
	// Ollama server the agent's model traffic is routed to). Empty means "use
	// the operator default". Ignored for the anthropic backend. Create
	// validates its shape when non-empty.
	OllamaURL string
	// Repo is the owner/repo.git this agent works, overriding the operator's
	// GithubRepo default for this one agent. Empty falls back to that
	// default; if that is empty too the agent boots with no repo. Nothing
	// clones it. Create validates its shape when non-empty.
	Repo string
	// AutoCompactThreshold is this agent's Claude Code auto-compact threshold,
	// templated into its environment as CLAUDE_AUTO_COMPACT_THRESHOLD. It is
	// backend-agnostic. Empty falls back to the operator's
	// AutoCompactThreshold default; if that is empty too the variable is
	// omitted from the agent's environment so it uses Claude Code's built-in
	// default. When non-empty (after the fallback) it must be an integer
	// between 50 and 100.
	AutoCompactThreshold string
	// MaxContextTokens is this agent's Claude Code max-context token budget,
	// templated into its environment as CLAUDE_CODE_MAX_CONTEXT_TOKENS. It is
	// backend-agnostic. Empty falls back to the operator's MaxContextTokens
	// default; if that is empty too the variable is omitted from the agent's
	// environment so it uses Claude Code's built-in default.
	MaxContextTokens string
	// ImageTag pins this one agent to a specific tag of the operator's agent
	// image repository (whichever of the two its harness selects). Empty
	// means the default tag resolveAgentImageRef works out from the host and
	// the registry (Manager.defaultImageTagFor): what is already on the
	// daemon wins over a blind "newest published". A non-empty tag is
	// validated (resolveAgentImageRef) but is NOT required to be one of the
	// discovered tags. The resolved reference is stamped on the record as
	// store.Agent.Image.
	ImageTag string
	// AutoMode overrides the operator's DefaultAutoMode for this one agent:
	// config.AutoModeOn, config.AutoModeOff, or "" to use that default. It is
	// backend-agnostic. Create validates it (config.ValidAutoMode) and stores
	// the resolved value on store.Agent.AutoMode.
	AutoMode string

	// AccountID pins this one agent to a specific stored Anthropic account
	// (store.AnthropicAccount.ID). Only meaningful for the anthropic
	// backend; ignored for ollama. Empty means "use the operator's current
	// default account" -- Create resolves and stamps a CONCRETE id onto the
	// record at creation time (never "follow the default forever"). An
	// existing agent's account is changed through Rename instead -- Update
	// never reads this field (see resolveBackend's existingAccountID
	// parameter).
	AccountID string

	// OneShotTask, when non-empty, makes the agent's first invocation run
	// claude -p "<OneShotTask>" instead of starting an interactive session.
	// Set by CreateFromTemplate from a scheduled Template's Task field;
	// empty for every ordinary human-initiated create.
	OneShotTask string
}

// Create builds one agent end to end: reserve a slot under MAX_AGENTS, create
// the three named volumes, create the private dinernet, create and start the
// DinD sidecar and wait for it to report healthy, connect the shared
// dependaproxy container to the new dinernet and read back the address IPAM
// gave it, create and start the agent container (Cmd overridden to
// tmux-boot.sh), confirm the tmux session answered, and mark the record
// running.
//
// A failure at ANY step after the slot is reserved runs the same teardown
// routine Delete uses and then removes the store record outright, so a failed
// attempt never permanently consumes one of the MAX_AGENTS slots. Rollback is
// best-effort and logged; whatever it cannot remove is picked up by the next
// startup reconcile pass, because the record is only deleted after teardown is
// attempted and the resources still carry the managed labels either way.
//
// Create is synchronous, including a cold image pull on a fresh host. The
// caller's context bounds the whole thing.
//
// The whole operation registers its freshly generated ID in Manager.inFlight
// before the record is inserted, and holds it until it returns (including
// through the rollback), so a concurrent periodic Reconcile pass can tell this
// healthy in-flight create apart from a record a crash left StatusCreating --
// see opRegistry.
func (m *Manager) Create(ctx context.Context, req CreateRequest) (store.Agent, error) {
	id, err := store.NewID()
	if err != nil {
		return store.Agent{}, fmt.Errorf("creating an agent: %w", err)
	}

	// Register the operation as in flight BEFORE store.Create makes the record
	// visible. Reconcile keys on the record's status, so if the record were
	// inserted first a periodic pass could list it as a stuck StatusCreating
	// record and check the registry before this operation had registered --
	// a narrow race that only shows up under load, and that would tear down a
	// healthy, brand-new agent. The deferred release covers EVERY return path
	// below: a failed resolveSpec, a failed store.Create, a failed build, and
	// build's create-failure rollback (which runs inside this function, so the
	// defer still holds the reference while it tears the record down).
	m.inFlight.begin(id)
	defer m.inFlight.release(id)

	// Resolve every create-form field before reserving a slot: an invalid
	// backend, a backend=anthropic request with no stored credential, a
	// malformed repo / threshold, or a malformed per-agent image tag is the
	// caller's mistake and must not consume a slot even briefly. Update shares
	// resolveSpec (everything but the image ref, which it resolves itself
	// because a per-agent tag substitution needs the record's own repository).
	// An empty ImageTag now also makes resolveAgentImageRef query the local
	// daemon for what it already holds before picking a default tag.
	rs, err := m.resolveSpec(ctx, req, "")
	if err != nil {
		return store.Agent{}, fmt.Errorf("creating an agent: %w", err)
	}

	imageRef, err := m.resolveAgentImageRef(ctx, req.ImageTag, rs.harness)
	if err != nil {
		return store.Agent{}, fmt.Errorf("creating an agent: %w", err)
	}

	// Reserve the slot FIRST. store.Create both counts and inserts inside one
	// bbolt read-write transaction, so N racing creates against a cap of N-1
	// produce exactly N-1 successes. The error satisfies store.IsAtCapacity,
	// which internal/api maps to 409.
	a, err := m.store.Create(ctx, store.CreateSpec{
		ID: id, Name: req.Name, Description: req.Description,
		Backend: rs.rb.kind, Harness: rs.harness, Model: rs.rb.model, FastModel: rs.rb.fastModel,
		OllamaURL: rs.rb.ollamaURL, Repo: rs.repo,
		AutoCompactThreshold: rs.autoCompact,
		MaxContextTokens:     rs.maxContextTokens,
		AutoMode:             rs.autoMode,
		Image:                imageRef,
		AnthropicAccountID:   rs.rb.accountID,
	})
	if err != nil {
		return store.Agent{}, fmt.Errorf("creating agent %q: %w", id, err)
	}

	if err := m.build(ctx, &a, rs.rb, req.OneShotTask); err != nil {
		m.rollback(ctx, a, err)
		return store.Agent{}, fmt.Errorf("creating agent %q: %w", id, err)
	}
	return a, nil
}

// resolvedSpec is the create-form fields resolved (request value, else
// operator default) and validated: the backend, the repo, and the two
// Claude-Code tuning knobs. Both Create and Update work them out this way, so
// the resolution -- and its 4xx-mappable error space -- lives in one place.
type resolvedSpec struct {
	rb               resolvedBackend
	harness          string
	repo             string
	autoCompact      string
	maxContextTokens string
	autoMode         string
}

// resolveSpec turns a CreateRequest into a resolvedSpec, or an error a caller
// can map to a 4xx (ErrInvalidBackend, ErrNoAnthropicAuth, ErrInvalidRepo,
// ErrInvalidOllamaURL, ErrInvalidAutoCompactThreshold). It mutates nothing --
// it is called before either flow reserves a slot or touches Docker.
func (m *Manager) resolveSpec(ctx context.Context, req CreateRequest, existingAccountID string) (resolvedSpec, error) {
	// The backend, from the request + operator config + (for anthropic) the
	// resolved Anthropic account.
	rb, err := m.resolveBackend(ctx, req, existingAccountID)
	if err != nil {
		return resolvedSpec{}, err
	}

	// The harness: per-agent value, else the built-in claude-code default.
	// Checked against the RESOLVED backend, so a request that names no
	// backend on an anthropic-default operator is still rejected.
	harness := firstNonEmpty(req.Harness, config.HarnessClaudeCode)
	if !config.ValidHarness(harness) {
		return resolvedSpec{}, fmt.Errorf("%w: %q", ErrInvalidHarness, harness)
	}
	if !config.HarnessSupportsBackend(harness, rb.kind) {
		return resolvedSpec{}, fmt.Errorf("%w: harness %q with backend %q", ErrIncompatibleHarness, harness, rb.kind)
	}

	// The repo: a malformed one is a bad request, not a reason to burn a slot.
	// Empty (no per-agent repo, no operator default) is fine -- the agent boots
	// as a bare terminal.
	repo := firstNonEmpty(req.Repo, m.cfg.GithubRepo)
	if repo != "" && !config.ValidGithubRepo(repo) {
		return resolvedSpec{}, fmt.Errorf("%w: %q", ErrInvalidRepo, repo)
	}

	// Auto-compact threshold: per-agent value, else the operator default.
	// Empty (both) means the variable is omitted from the agent's environment
	// in agentEnv, so the agent keeps Claude Code's built-in default. A
	// resolved non-empty value must be an integer between 50 and 100.
	autoCompact := firstNonEmpty(req.AutoCompactThreshold, m.cfg.AutoCompactThreshold)
	if autoCompact != "" && !config.ValidAutoCompactThreshold(autoCompact) {
		return resolvedSpec{}, fmt.Errorf("%w: %q", ErrInvalidAutoCompactThreshold, autoCompact)
	}

	// Max-context token budget: the same per-agent-else-operator pattern. No
	// validation: the token budget is a plain number with no sensible fixed
	// range (it depends on the model's context window), so any non-negative
	// integer shape the operator or caller names is passed through.
	maxContextTokens := firstNonEmpty(req.MaxContextTokens, m.cfg.MaxContextTokens)

	// Auto mode: per-agent override, else the operator's DefaultAutoMode.
	// Unlike auto-compact/max-context there is no "omit and let Claude Code
	// decide" escape hatch -- the resolved value is always a concrete
	// config.AutoModeOn/AutoModeOff, because agentSpec always has to decide
	// one way or the other whether to pass --permission-mode auto.
	if req.AutoMode != "" && !config.ValidAutoMode(req.AutoMode) {
		return resolvedSpec{}, fmt.Errorf("%w: %q", ErrInvalidAutoMode, req.AutoMode)
	}
	autoMode := firstNonEmpty(req.AutoMode, config.AutoModeString(m.cfg.DefaultAutoMode))

	return resolvedSpec{rb: rb, harness: harness, repo: repo, autoCompact: autoCompact, maxContextTokens: maxContextTokens, autoMode: autoMode}, nil
}

// resolveBackend turns a CreateRequest's backend fields + the operator
// config + the resolved Anthropic account into a resolvedBackend, or an
// error the caller can map to a 4xx (ErrInvalidBackend, ErrNoAnthropicAuth,
// ErrUnknownAnthropicAccount).
//
// existingAccountID is the account already pinned on the record, or "" when
// there is none yet: Create always passes "" (no record exists yet); Update
// passes the record's current AnthropicAccountID, so an in-place update
// NEVER changes which account an agent is pinned to -- that happens through
// Rename's separate, no-recreate PATCH path instead -- except when the
// update is switching the agent from ollama to anthropic for the first
// time, where there is no existing pin to preserve and this falls through
// to the same default-resolution Create uses.
func (m *Manager) resolveBackend(ctx context.Context, req CreateRequest, existingAccountID string) (resolvedBackend, error) {
	kind := req.Backend
	if kind == "" {
		kind = m.cfg.DefaultBackend
	}
	if !config.ValidBackend(kind) {
		return resolvedBackend{}, fmt.Errorf("%w: %q", ErrInvalidBackend, kind)
	}

	rb := resolvedBackend{kind: kind}
	switch kind {
	case config.BackendOllama:
		rb.model = firstNonEmpty(req.Model, m.cfg.AgentModel)
		rb.fastModel = firstNonEmpty(req.FastModel, m.cfg.AgentFastModel)
		rb.ollamaURL = firstNonEmpty(req.OllamaURL, m.cfg.OllamaURL)
		if rb.ollamaURL != "" && !config.ValidOllamaURL(rb.ollamaURL) {
			return resolvedBackend{}, fmt.Errorf("%w: %q", ErrInvalidOllamaURL, rb.ollamaURL)
		}
	case config.BackendAnthropic:
		accountID := existingAccountID
		fromRequest := false
		if accountID == "" {
			accountID = req.AccountID
			fromRequest = accountID != ""
		}
		if accountID == "" {
			id, err := m.store.DefaultAnthropicAccountID(ctx)
			if err != nil {
				return resolvedBackend{}, fmt.Errorf("reading the default Anthropic account: %w", err)
			}
			accountID = id
		}
		if accountID == "" {
			return resolvedBackend{}, ErrNoAnthropicAuth
		}
		account, err := m.store.GetAnthropicAccount(ctx, accountID)
		if err != nil {
			if store.IsAnthropicAccountNotFound(err) {
				if fromRequest {
					return resolvedBackend{}, fmt.Errorf("%w: %q", ErrUnknownAnthropicAccount, accountID)
				}
				// existingAccountID (or the resolved default) no longer
				// exists -- the dangling-pin case: fail exactly like "no
				// credential configured" rather than silently falling back
				// to whatever the CURRENT default happens to be.
				return resolvedBackend{}, fmt.Errorf("%w: the pinned account %q no longer exists", ErrNoAnthropicAuth, accountID)
			}
			return resolvedBackend{}, fmt.Errorf("reading the Anthropic account %q: %w", accountID, err)
		}
		rb.accountID = accountID
		switch account.Kind {
		case store.AnthropicKindAPIKey:
			rb.apiKey = account.Value
		case store.AnthropicKindOAuth:
			rb.oauthToken = account.Value
		default:
			return resolvedBackend{}, fmt.Errorf("the Anthropic account %q has an unknown kind %q", accountID, account.Kind)
		}
	}
	return rb, nil
}

// build runs the create sequence against a record that already holds a slot.
// Every step is ordered by a real dependency, not by taste: volumes before the
// containers that mount them, the network before the containers that join it,
// the sidecar healthy before the agent container that talks to it, and the
// dependaproxy address read back before the agent container whose environment
// carries it.
func (m *Manager) build(ctx context.Context, a *store.Agent, rb resolvedBackend, oneShotTask string) error {
	if err := m.stampNames(ctx, a); err != nil {
		return err
	}
	if err := m.ensureImages(ctx, *a); err != nil {
		return err
	}
	m.stampImageID(ctx, a)
	if err := m.createVolumes(ctx, *a); err != nil {
		return err
	}
	if err := m.ensureAgentFiles(ctx, *a); err != nil {
		return err
	}
	if err := m.createDinernet(ctx, a); err != nil {
		return err
	}
	if err := m.startDind(ctx, a); err != nil {
		return err
	}
	if err := m.connectDependaproxy(ctx, a); err != nil {
		return err
	}
	m.verifyDependaproxyReachable(ctx, *a)
	args := firstInvocationArgs(*a, sessionFresh)
	if oneShotTask != "" {
		args = oneShotInvocationArgs(*a, oneShotTask)
	}
	if err := m.startAgentContainer(ctx, a, rb, args...); err != nil {
		return err
	}
	if err := m.waitTmuxSession(ctx, *a); err != nil {
		return err
	}
	return m.markRunning(ctx, a)
}

// stampNames records all six resource names before a single resource exists.
//
// Doing it up front, rather than as each resource comes up, is what makes
// teardown independent of how far create got: rollback and the reconcile pass
// read names out of the record instead of re-deriving them, and a crash
// between any two steps still leaves a record that names everything that could
// possibly have been created.
func (m *Manager) stampNames(ctx context.Context, a *store.Agent) error {
	id := a.ID
	return m.stamp(ctx, a, "the resource names", func(ag *store.Agent) {
		ag.ContainerName = agentContainerName(id)
		ag.DindContainerName = dindContainerName(id)
		ag.DinernetName = dinernetName(id)
		ag.WorkspaceVolume = workspaceVolumeName(id)
		ag.ClaudeConfigVolume = claudeConfigVolumeName(id)
		ag.DindCacheVolume = dindCacheVolumeName(id)
	})
}

// ensureImages makes sure both images exist on the daemon before anything is
// created, so a missing image fails as one legible error rather than as a
// half-built agent.
func (m *Manager) ensureImages(ctx context.Context, a store.Agent) error {
	for _, ref := range []string{dindImage, m.agentImageRef(a)} {
		if err := m.ensureImage(ctx, ref); err != nil {
			return err
		}
	}
	return nil
}

// ensureImage pulls ref only if the daemon does not already have it, which is
// what `docker run` does. The dominant case -- a locally built agent image
// tagged :dev -- is a single cheap inspect with no registry traffic at all.
func (m *Manager) ensureImage(ctx context.Context, ref string) error {
	_, err := m.docker.ImageInspect(ctx, ref)
	switch {
	case err == nil:
		return nil
	case !dockerclient.IsNotFound(err):
		return fmt.Errorf("inspecting image %q: %w", ref, err)
	}

	m.log.InfoContext(ctx, "image not present on the daemon; pulling", "image", ref)
	if err := m.docker.ImagePull(ctx, ref); err != nil {
		return fmt.Errorf("image %q is not on the docker daemon and pulling it failed "+
			"(a locally built agent image is expected to come from `make agent-image`, not a registry): %w", ref, err)
	}
	return nil
}

// stampImageID records the daemon's current image ID for a's agent image
// (not the dind sidecar image) onto the record, so "agent info" can show
// what actually got resolved rather than just the ":latest"-style reference
// that was asked for -- see store.Agent.ImageID. Called right after
// ensureImages, so the inspect is expected to hit; best-effort regardless: a
// failure here is logged and swallowed rather than failing the create/update,
// since this is informational metadata, not something the agent needs to run.
func (m *Manager) stampImageID(ctx context.Context, a *store.Agent) {
	ref := m.agentImageRef(*a)
	img, err := m.docker.ImageInspect(ctx, ref)
	if err != nil {
		m.log.WarnContext(ctx, "could not resolve the agent image's id after ensuring it exists; agent info will show it as unknown",
			"agent_id", a.ID, "image", ref, "error", err)
		return
	}
	if err := m.stamp(ctx, a, "the resolved agent image id", func(ag *store.Agent) {
		ag.ImageID = img.ID
	}); err != nil {
		m.log.WarnContext(ctx, "could not record the resolved agent image id", "agent_id", a.ID, "error", err)
	}
}

// createVolumes creates the agent's three isolated named volumes. Volume
// creation is idempotent on the daemon, so a retried create reuses them.
func (m *Manager) createVolumes(ctx context.Context, a store.Agent) error {
	for _, v := range []struct {
		name string
		role Role
	}{
		{a.WorkspaceVolume, RoleWorkspaceVolume},
		{a.ClaudeConfigVolume, RoleConfigVolume},
		{a.DindCacheVolume, RoleDindCacheVolume},
	} {
		if _, err := m.docker.VolumeCreate(ctx, dockerclient.VolumeSpec{
			Name:   v.name,
			Labels: labelsFor(a.ID, v.role),
		}); err != nil {
			return fmt.Errorf("creating volume %q: %w", v.name, err)
		}
	}
	return nil
}

// ensureAgentFiles pre-creates agents/<id>/ under the shared file-store
// directory, so the daemon can resolve the per-agent subpath when it mounts
// it into the agent container. A no-op when the file store is disabled.
//
// It runs after the volumes and before the network/containers: the directory
// must exist before agentSpec's subpath mount is created, and leaving it out
// of the container-dependency chain keeps a file-store failure from ever
// half-building a container.
func (m *Manager) ensureAgentFiles(_ context.Context, a store.Agent) error {
	if m.files == nil {
		return nil
	}
	if err := m.files.EnsureAgentDir(a.ID); err != nil {
		return fmt.Errorf("creating the file-store directory for agent %q (dir %q, volume %q): %w",
			a.ID, m.cfg.FilestoreDir, m.cfg.FilestoreVolume, err)
	}
	// filestore.New already created shared/, but the agent's read-only
	// subpath mount needs it to exist right now -- re-assert it cheaply in
	// case it was removed out of band.
	if err := m.files.EnsureSharedDir(); err != nil {
		return fmt.Errorf("creating the shared file-store directory (dir %q, volume %q): %w",
			m.cfg.FilestoreDir, m.cfg.FilestoreVolume, err)
	}
	return nil
}

// createDinernet creates the agent's private bridge network -- the isolation
// boundary between agents, and the seam a V2 egress proxy would be inserted
// at. The subnet is left to Docker's IPAM, which is exactly why
// connectDependaproxy has to read the assigned address back.
func (m *Manager) createDinernet(ctx context.Context, a *store.Agent) error {
	n, err := m.docker.NetworkCreate(ctx, dockerclient.NetworkSpec{
		Name:   a.DinernetName,
		Labels: labelsFor(a.ID, RoleDinernet),
	})
	if err != nil {
		return fmt.Errorf("creating network %q: %w", a.DinernetName, err)
	}
	return m.stamp(ctx, a, "the dinernet id", func(ag *store.Agent) { ag.DinernetID = n.ID })
}

// startDind creates and starts the Docker-in-Docker sidecar and waits for its
// healthcheck to pass before returning.
func (m *Manager) startDind(ctx context.Context, a *store.Agent) error {
	id, err := m.docker.ContainerCreate(ctx, m.dindSpec(*a))
	if err != nil {
		return fmt.Errorf("creating the dind sidecar %q: %w", a.DindContainerName, err)
	}
	if err := m.stamp(ctx, a, "the dind container id", func(ag *store.Agent) { ag.DindContainerID = id }); err != nil {
		return err
	}
	if err := m.docker.ContainerStart(ctx, id); err != nil {
		return fmt.Errorf("starting the dind sidecar %q: %w", a.DindContainerName, err)
	}
	return m.waitHealthy(ctx, id, a.DindContainerName)
}

// recreateDind tears down and recreates the DinD sidecar container in place
// -- same agent ID, same dinernet, same two volumes, a fresh container --
// for a sidecar ensureDindRunning found running but unhealthy, or one whose
// existing container would not come up healthy even after every start
// retry: its own healthcheck (see dindSmokeTestImage) has already proven it
// can no longer create containers, and restarting an already-running
// container (or retrying a plain start) does not redo whatever runtime-level
// setup broke. Mirrors removeAgentContainer + startDind's shape for the
// agent container itself, but only ever touches the sidecar -- the network
// and volumes an agent's workload image cache and workspace live on are
// never recreated, exactly like an in-place agent Update never recreates
// them either.
func (m *Manager) recreateDind(ctx context.Context, a *store.Agent) error {
	ref := firstNonEmpty(a.DindContainerID, a.DindContainerName, dindContainerName(a.ID))
	var errs []error
	if err := m.docker.ContainerStop(ctx, ref, m.opts.StopTimeout); err != nil {
		errs = append(errs, fmt.Errorf("stopping the unhealthy dind sidecar %q: %w", ref, err))
	}
	if err := m.docker.ContainerRemove(ctx, ref); err != nil {
		errs = append(errs, fmt.Errorf("removing the unhealthy dind sidecar %q: %w", ref, err))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return m.startDind(ctx, a)
}

// dindSpec templates docker-compose.yaml's `docker` service for one agent.
func (m *Manager) dindSpec(a store.Agent) dockerclient.ContainerSpec {
	return dockerclient.ContainerSpec{
		Name:  a.DindContainerName,
		Image: dindImage,

		// dind-init.sh, inline. `sh -c SCRIPT $0 $1 ...` sets $0 to the name
		// and $1.. to the dockerd args, so the script's own `dockerd "$@"`
		// behaves exactly as it does under compose's
		// entrypoint: ["sh","/dind-init.sh"] + command: [dockerd args].
		Entrypoint: []string{"sh", "-c", dindInitScript, "dind-init.sh"},
		Cmd: []string{
			"--host=tcp://0.0.0.0:2375",
			"--host=unix:///var/run/docker.sock",
		},

		// docker:dind defaults DOCKER_TLS_CERTDIR=/certs, which starts dockerd
		// with --tlsverify on the TCP host while the agent's client speaks
		// plain HTTP ("Client sent an HTTP request to an HTTPS server").
		// Empty disables it. Safe: the daemon is reachable only from this one
		// agent's private dinernet, and sysbox user-namespacing -- not TLS --
		// is the security boundary here.
		//
		// AGENT_ALLOWED_REGISTRY_HOSTS is dind-init.sh's container-registry
		// allowlist (m.cfg.AllowedRegistryHosts, operator-wide -- there is no
		// per-agent override).
		Env: map[string]string{
			"DOCKER_TLS_CERTDIR":           "",
			"AGENT_ALLOWED_REGISTRY_HOSTS": m.cfg.AllowedRegistryHosts,
		},
		Labels: labelsFor(a.ID, RoleDind),

		Mounts: []dockerclient.Mount{
			// The image/layer cache, so an agent's workload images survive a
			// sidecar restart instead of being re-pulled into a throwaway
			// writable layer.
			{Type: dockerclient.MountTypeVolume, Source: a.DindCacheVolume, Target: dindCacheMount},
			// The exchange point: the same workspace the agent container sees,
			// so a workload container can be given the agent's files.
			{Type: dockerclient.MountTypeVolume, Source: a.WorkspaceVolume, Target: workspaceMount},
		},
		Networks: []dockerclient.NetworkAttachment{
			{Name: a.DinernetName, Aliases: []string{dindAlias}},
		},

		// sysbox-runc is what makes an unprivileged inner daemon possible.
		Runtime: m.cfg.DockerRuntime,

		// docker:dind ships no healthcheck, so one is declared here -- it is
		// the signal create waits on before starting the agent container.
		//
		// "docker run --rm <tiny image> true", not "docker info": a real
		// container-creation smoke test, not just daemon liveness -- see
		// dindSmokeTestImage's doc comment for why "docker info" alone is not
		// enough. This runs on every Interval for the sidecar's entire
		// lifetime (Docker's own healthcheck loop, not anything the operator
		// polls itself), so Health stays truthful continuously rather than
		// only at the moments internal/agent happens to check it. Timeout is
		// longer than a plain "docker info" needs: create+start+wait+remove
		// of even a tiny, pre-pulled image is heavier than one API call.
		Healthcheck: &dockerclient.Healthcheck{
			Test:        []string{"CMD", "docker", "run", "--rm", dindSmokeTestImage, "true"},
			Interval:    5 * time.Second,
			Timeout:     8 * time.Second,
			Retries:     30,
			StartPeriod: 10 * time.Second,
		},
	}
}

// dindExitedError reports that waitHealthy saw the dind sidecar exit before
// ever reporting healthy, as opposed to a timeout or an inspect failure.
// ensureDindRunning's retry loop specifically watches for this type: it is
// exactly the failure mode produced when the configured container runtime
// (sysbox-runc) has not finished initializing yet right after a host
// reboot, even though it is correctly installed and a retry moments later
// succeeds. errors.As, not string-matching, is what makes that retry safe --
// the message below is free to change without breaking it.
type dindExitedError struct {
	name     string
	exitCode int
	runtime  string
}

func (e *dindExitedError) Error() string {
	return fmt.Sprintf("the dind sidecar %q exited with code %d before becoming healthy "+
		"(is the %q runtime installed on this host?)", e.name, e.exitCode, e.runtime)
}

// waitHealthy polls until the container's healthcheck passes, it dies, or the
// timeout expires. Polling rather than subscribing to the event stream keeps
// this self-contained: there is exactly one waiter, and the event goroutine
// (task 13) has a different job.
func (m *Manager) waitHealthy(ctx context.Context, id, name string) error {
	deadline := time.Now().Add(m.opts.DindHealthTimeout)
	for {
		c, err := m.docker.ContainerInspect(ctx, id)
		if err != nil {
			return fmt.Errorf("inspecting the dind sidecar %q: %w", name, err)
		}
		switch {
		case c.Health == dockerclient.HealthHealthy:
			return nil
		case c.State == dockerclient.StateExited || c.State == dockerclient.StateDead:
			return &dindExitedError{name: name, exitCode: c.ExitCode, runtime: m.cfg.DockerRuntime}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the dind sidecar %q did not become healthy within %s (state %q, health %q)",
				name, m.opts.DindHealthTimeout, c.State, c.Health)
		}
		if err := sleepCtx(ctx, m.opts.PollInterval); err != nil {
			return err
		}
	}
}

// connectDependaproxy attaches the SHARED dependaproxy container to this
// agent's private dinernet and records the address IPAM gave it there.
//
// This is the price of per-agent networks: there is no longer one static
// dependaproxy address every agent can hardcode, so each agent gets its own
// and entrypoint.sh writes it to /workspace/dependaproxy-ip, which the
// use-docker skill's examples splice into --add-host (the inner daemon has no
// DNS for sibling container names).
//
// dependaproxy must be running for this to yield an address; a stopped one
// produces a clear error naming it.
func (m *Manager) connectDependaproxy(ctx context.Context, a *store.Agent) error {
	addr, err := m.docker.NetworkConnect(ctx, a.DinernetName, m.cfg.DependaproxyContainer)
	if err != nil {
		return fmt.Errorf("connecting the shared dependaproxy container %q to network %q: %w",
			m.cfg.DependaproxyContainer, a.DinernetName, err)
	}
	return m.stamp(ctx, a, "the dependaproxy dinernet address", func(ag *store.Agent) {
		ag.DependaproxyDinernetIP = addr
	})
}

// syncDependaproxyDinernetIP re-asserts, for an agent that already exists,
// the invariant connectDependaproxy establishes exactly once at create time:
// the shared dependaproxy container is attached to this agent's dinernet, and
// store.Agent.DependaproxyDinernetIP is the address it actually answers on
// there. It reports whether the record changed.
//
// Exists because: if the SHARED dependaproxy container is ever recreated (not
// just restarted), every pre-existing agent's dinernet loses its attachment
// and no existing path re-adds it -- Update keeps the same dinernet and never
// re-reads the address, and ensureDindRunning only ever touches the dind
// container. Unlike the settle race verifyDependaproxyReachable closes, that
// state never self-heals.
//
// Best-effort throughout, exactly like stampImageID/verifyDependaproxyReachable:
// every failure is logged and swallowed. A dependaproxy that is down is not a
// reason to fail a wake-up or an in-place update.
func (m *Manager) syncDependaproxyDinernetIP(ctx context.Context, a *store.Agent) bool {
	if a.DinernetName == "" {
		return false
	}
	c, err := m.docker.ContainerInspect(ctx, m.cfg.DependaproxyContainer)
	switch {
	case dockerclient.IsNotFound(err):
		m.log.WarnContext(ctx, "the shared dependaproxy container does not exist; leaving the recorded address alone",
			"agent_id", a.ID, "dependaproxy_container", m.cfg.DependaproxyContainer)
		return false
	case err != nil:
		m.log.WarnContext(ctx, "could not inspect the shared dependaproxy container; leaving the recorded address alone",
			"agent_id", a.ID, "dependaproxy_container", m.cfg.DependaproxyContainer, "error", err)
		return false
	}
	cur, attached := c.Networks[a.DinernetName]
	switch {
	case attached && cur.IsValid() && cur == a.DependaproxyDinernetIP:
		return false
	case attached && cur.IsValid():
		m.log.WarnContext(ctx, "the recorded dependaproxy dinernet address disagrees with what the daemon reports; re-stamping the record with reality",
			"agent_id", a.ID, "recorded", a.DependaproxyDinernetIP, "actual", cur)
		return m.stampDependaproxyIP(ctx, a, cur)
	case c.State != dockerclient.StateRunning:
		// Covers a stopped container whether or not it is still attached: a
		// stopped container's endpoints survive, but the daemon reports no
		// address for them, and NetworkConnect cannot give it one either.
		m.log.WarnContext(ctx, "the shared dependaproxy container is not running, so it cannot be given an address on this agent's dinernet",
			"agent_id", a.ID, "dependaproxy_container", m.cfg.DependaproxyContainer)
		return false
	case attached:
		// Running and attached, yet the daemon reports no address on this
		// network. Nothing to re-stamp, and reconnecting is NOT the fix: a
		// real daemon rejects a second NetworkConnect for an endpoint that
		// already exists ("endpoint with name ... already exists in network
		// ..."), so the only safe move is to leave the record alone and let
		// the next pass look again.
		m.log.WarnContext(ctx, "the shared dependaproxy container is attached to this agent's dinernet but the daemon reports no address for it there; leaving the recorded address alone",
			"agent_id", a.ID, "dinernet", a.DinernetName, "dependaproxy_container", m.cfg.DependaproxyContainer)
		return false
	default:
		m.log.InfoContext(ctx, "the shared dependaproxy container is no longer attached to this agent's dinernet -- it was most likely recreated; reconnecting it",
			"agent_id", a.ID, "dinernet", a.DinernetName)
		addr, err := m.docker.NetworkConnect(ctx, a.DinernetName, m.cfg.DependaproxyContainer)
		if err != nil {
			m.log.WarnContext(ctx, "could not reconnect the shared dependaproxy container to this agent's dinernet",
				"agent_id", a.ID, "dinernet", a.DinernetName, "error", err)
			return false
		}
		return m.stampDependaproxyIP(ctx, a, addr)
	}
}

// stampDependaproxyIP re-stamps a's DependaproxyDinernetIP to addr if it
// differs, reporting whether it changed. Best-effort: a store write failure
// is logged, not returned.
func (m *Manager) stampDependaproxyIP(ctx context.Context, a *store.Agent, addr netip.Addr) bool {
	if addr == a.DependaproxyDinernetIP {
		return false
	}
	if err := m.stamp(ctx, a, "the dependaproxy dinernet address", func(ag *store.Agent) {
		ag.DependaproxyDinernetIP = addr
	}); err != nil {
		m.log.WarnContext(ctx, "could not record the resynced dependaproxy dinernet address", "agent_id", a.ID, "error", err)
		return false
	}
	return true
}

// refreshDependaproxyIPFile rewrites /workspace/dependaproxy-ip inside a's
// already-running agent container to a's current DependaproxyDinernetIP, so
// workload containers launched inside its dind sidecar pick up a corrected
// address without needing the agent container itself recreated. Write-then-
// rename so a concurrent `$(cat ...)` can never observe a truncated file.
//
// Best-effort, one attempt: unlike verifyDependaproxyReachable there is
// nothing transient to retry -- either the container is up and writable right
// now, or it is not.
func (m *Manager) refreshDependaproxyIPFile(ctx context.Context, a store.Agent) {
	if !a.DependaproxyDinernetIP.IsValid() {
		return
	}
	ref := firstNonEmpty(a.ContainerID, a.ContainerName, agentContainerName(a.ID))
	script := "printf '%s\\n' \"$0\" > " + dependaproxyIPPath + ".tmp && mv " + dependaproxyIPPath + ".tmp " + dependaproxyIPPath
	code, out, err := m.runExec(ctx, ref, []string{"sh", "-c", script, a.DependaproxyDinernetIP.String()})
	switch {
	case err != nil:
		m.log.WarnContext(ctx, "could not refresh /workspace/dependaproxy-ip inside the running agent container; its workload containers will keep using the old address until this agent is updated in place (POST /api/agents/{id}/update)",
			"agent_id", a.ID, "new_address", a.DependaproxyDinernetIP, "error", err)
	case code != 0:
		m.log.WarnContext(ctx, "could not refresh /workspace/dependaproxy-ip inside the running agent container; its workload containers will keep using the old address until this agent is updated in place (POST /api/agents/{id}/update)",
			"agent_id", a.ID, "new_address", a.DependaproxyDinernetIP, "exit_code", code, "output", strings.TrimSpace(out))
	}
}

// startAgentContainer creates and starts the agent container itself.
//
// harnessArgs are appended to the tmux-boot.sh Cmd and forwarded to the
// harness's first invocation inside the session (tmux-boot.sh ends
// `... new-session ... <supervisor> "$@"`, which itself runs the harness
// `"$@"` before taking over restarts on a non-zero exit) -- see
// firstInvocationArgs, which every call site builds this from: Create passes
// sessionFresh (nil when auto mode is off, byte-identical to the historical
// Cmd); Update passes sessionContinue so the recreated container resumes the
// previous session ("--continue" for both harnesses); the reconcile pass's
// wake-up passes sessionResume, which is "--resume" for claude-code (the old
// container's tmux session did not survive being stopped) but "--continue"
// for opencode, since opencode's "--resume" exits 1 immediately.
func (m *Manager) startAgentContainer(ctx context.Context, a *store.Agent, rb resolvedBackend, harnessArgs ...string) error {
	spec, err := m.agentSpec(*a, rb, harnessArgs...)
	if err != nil {
		return fmt.Errorf("building the agent container spec for %q: %w", a.ContainerName, err)
	}
	id, err := m.docker.ContainerCreate(ctx, spec)
	if err != nil {
		return fmt.Errorf("creating the agent container %q: %w", a.ContainerName, err)
	}
	if err := m.stamp(ctx, a, "the agent container id", func(ag *store.Agent) { ag.ContainerID = id }); err != nil {
		return err
	}
	if err := m.docker.ContainerStart(ctx, id); err != nil {
		return fmt.Errorf("starting the agent container %q: %w", a.ContainerName, err)
	}
	return nil
}

// agentSpec templates docker-compose.yaml's `claude` service for one agent,
// branching on a's harness for the image, the config-volume mount point and
// the environment (see agentImageRef, configVolumeMount and agentEnv).
//
// Entrypoint is NOT overridden: the image's /entrypoint.sh has to run (it
// writes the git config, the skills, .npmrc, pip.env, go.env and
// /workspace/dependaproxy-ip) and ends in `exec "$@"`. Cmd is what is
// overridden, to tmux-boot.sh -- which is why the image's own CMD can stay
// ["bash"] and a plain `docker run` of it remains an ordinary shell.
// tmux-boot.sh itself is harness-agnostic (issue #181): its AGENT_SUPERVISOR
// env var, baked into the image, decides which harness's supervisor script
// it execs.
//
// harnessArgs are appended after tmuxBootPath; tmux-boot.sh forwards them
// ("$@") to the harness's supervisor script, which forwards them to the
// harness's first invocation -- see firstInvocationArgs. Empty (Create's
// call, auto mode off) leaves Cmd == [tmux-boot.sh], the historical value.
//
// agentEnv can fail for an opencode agent (a malformed/empty Ollama backend
// producing no valid opencode.json), so agentSpec returns an error too rather
// than silently building a container with no model routing at all.
func (m *Manager) agentSpec(a store.Agent, rb resolvedBackend, harnessArgs ...string) (dockerclient.ContainerSpec, error) {
	env, err := m.agentEnv(a, rb)
	if err != nil {
		return dockerclient.ContainerSpec{}, err
	}
	spec := dockerclient.ContainerSpec{
		Name:   a.ContainerName,
		Image:  m.agentImageRef(a),
		Cmd:    append([]string{tmuxBootPath}, harnessArgs...),
		Env:    env,
		Labels: labelsFor(a.ID, RoleAgent),
		Mounts: []dockerclient.Mount{
			{Type: dockerclient.MountTypeVolume, Source: a.WorkspaceVolume, Target: workspaceMount},
			{Type: dockerclient.MountTypeVolume, Source: a.ClaudeConfigVolume, Target: configVolumeMount(a)},
		},
		Networks: []dockerclient.NetworkAttachment{
			// proxynet: the shared ollama, git-proxy and dependaproxy.
			{Name: m.cfg.ProxynetName},
			// this agent's private dinernet: its own DinD sidecar, and
			// nothing belonging to any other agent.
			{Name: a.DinernetName},
		},
		// Mirrors compose's stdin_open + tty. tmux itself does not need them
		// (the session gets its own pty), but they keep `docker attach` and an
		// interactive `docker exec` behaving the way an operator expects.
		TTY:       true,
		OpenStdin: true,
	}
	// The centralized file store, as two subpath mounts of the shared
	// filestore volume (ensureAgentFiles pre-created both subpaths).
	// Appended AFTER the two volume mounts above.
	//   - agents/<id>/ -> /workspace/store, read-write, private to this agent.
	//   - shared/      -> /workspace/shared, READ-ONLY, common to every agent;
	//                     only the operator writes it (via /api/files).
	if m.files != nil {
		spec.Mounts = append(spec.Mounts,
			dockerclient.Mount{
				Type:    dockerclient.MountTypeVolume,
				Source:  m.cfg.FilestoreVolume,
				Target:  agentStoreMount,
				Subpath: filestore.AgentSubpath(a.ID),
			},
			dockerclient.Mount{
				Type:     dockerclient.MountTypeVolume,
				Source:   m.cfg.FilestoreVolume,
				Target:   agentSharedMount,
				Subpath:  filestore.SharedDir,
				ReadOnly: true,
			},
		)
	}
	return spec, nil
}

// agentEnv assembles the agent container's environment: the harness-agnostic
// base every agent gets, then either the opencode-specific vars
// (applyOpencodeEnv) or the claude-code-specific vars (applyClaudeEnv +
// applyBackendEnv), never both -- see harnessOf.
//
// This is the one sanctioned place config.Secret.Reveal is called: the values
// have to reach the container as plain strings, and every other path a Secret
// can take -- fmt, encoding/json, log/slog -- stays redacted.
func (m *Manager) agentEnv(a store.Agent, rb resolvedBackend) (map[string]string, error) {
	token := m.cfg.AgentToken.Reveal()

	env := map[string]string{
		// git-proxy legs, consumed by entrypoint.sh and the use-git-proxy
		// skill. This Bearer is NOT the GitHub PAT: git-proxy consumes it for
		// authentication and never forwards it.
		"AGENT_TOKEN": token,
		// The per-agent repo resolved at create time (request value, else
		// the operator's GithubRepo default, else empty for a bare agent).
		"GITHUB_REPO":          a.Repo,
		"GIT_PROXY_URL":        m.cfg.GitProxyURL,
		"GIT_PROXY_BROKER_URL": m.cfg.GitProxyBrokerURL,
		"GIT_PROXY_TOKEN":      token,
		"GIT_PROXY_HEADER":     "http.extraheader=Authorization: Bearer " + token,

		// DependaProxy. The *_URL values are what entrypoint.sh derives
		// .npmrc / pip.env / go.env from; the three below are what this
		// container's own npm/pip/go clients read directly.
		"DEPENDAPROXY_URL":         m.cfg.DependaproxyURL,
		"DEPENDAPROXY_PYPI_URL":    m.cfg.DependaproxyPyPIURL,
		"DEPENDAPROXY_GOPROXY_URL": m.cfg.DependaproxyGoproxyURL,
		"NPM_CONFIG_REGISTRY":      m.cfg.DependaproxyURL,
		"PIP_INDEX_URL":            m.cfg.DependaproxyPyPIURL + "/simple",
		"GOPROXY":                  m.cfg.DependaproxyGoproxyURL,

		// The docker client talks to THIS agent's sidecar, by its dinernet
		// alias, over plain HTTP.
		"DOCKER_HOST":       "tcp://" + dindAlias + ":" + dindTCPPort,
		"DOCKER_TLS_VERIFY": "",

		// tmux needs a terminal type even for a detached session.
		"TERM": "xterm-256color",

		// A UTF-8 locale so tmux (the detached new-session client in
		// tmux-boot.sh, and the web-UI attach exec) runs in UTF-8 mode.
		// Without it tmux falls back to a C/ASCII locale and renders every
		// non-ASCII byte -- ç, á, accented Latin text -- as `_`, in the pane
		// and in what a viewer types. Set here (not only in the image) so it
		// applies regardless of the agent image version. `C.UTF-8` is the
		// locale musl always provides.
		"LANG": "C.UTF-8",
	}

	if a.DependaproxyDinernetIP.IsValid() {
		env["DEPENDAPROXY_DINERNET_IP"] = a.DependaproxyDinernetIP.String()
	}

	// The centralized file store's mount points, only when it is enabled.
	// entrypoint.sh keys the store-file skill install off AGENT_STORE_DIR.
	if m.files != nil {
		env["AGENT_STORE_DIR"] = agentStoreMount
		env["AGENT_SHARED_DIR"] = agentSharedMount
	}

	if HarnessOf(a) == config.HarnessOpenCode {
		if err := applyOpencodeEnv(env, rb); err != nil {
			return nil, err
		}
		return env, nil
	}
	applyClaudeEnv(env, a)
	m.applyBackendEnv(env, rb)
	return env, nil
}

// applyClaudeEnv sets the Claude-Code-specific environment: CLAUDE_CONFIG_DIR
// (the claude-config volume, so sessions and plugins survive a container
// recreate), CLAUDE_CODE_ATTRIBUTION_HEADER, and the two omit-when-empty
// tuning knobs CLAUDE_AUTO_COMPACT_THRESHOLD / CLAUDE_CODE_MAX_CONTEXT_TOKENS.
// Extracted out of agentEnv so an opencode agent -- which has no use for any
// of these -- can skip it entirely.
func applyClaudeEnv(env map[string]string, a store.Agent) {
	env["CLAUDE_CONFIG_DIR"] = configMount
	env["CLAUDE_CODE_ATTRIBUTION_HEADER"] = "0"

	// Auto-compact threshold, only when a value was actually resolved. Empty
	// (per-agent unset AND no operator default) is OMITTED -- not set to "" --
	// so Claude Code falls back to its own built-in default.
	if a.AutoCompactThreshold != "" {
		env["CLAUDE_AUTO_COMPACT_THRESHOLD"] = a.AutoCompactThreshold
	}

	// Max-context token budget, resolved the same way and subject to the same
	// omit-when-empty rule.
	if a.MaxContextTokens != "" {
		env["CLAUDE_CODE_MAX_CONTEXT_TOKENS"] = a.MaxContextTokens
	}
}

// applyOpencodeEnv writes the opencode-specific environment: the generated
// opencode.json content (OPENCODE_CONFIG_CONTENT) and XDG_DATA_HOME, pointed
// at the same per-agent config volume mount opencodeDataMount uses, so
// opencode's session database persists there.
//
// rb.kind is guaranteed config.BackendOllama by resolveSpec +
// config.HarnessSupportsBackend (#179); the check here is defensive, not
// decorative -- an anthropic rb reaching here would silently produce an
// agent with no model routing at all.
func applyOpencodeEnv(env map[string]string, rb resolvedBackend) error {
	if rb.kind != config.BackendOllama {
		return fmt.Errorf("the opencode harness supports only the %q backend, got %q", config.BackendOllama, rb.kind)
	}
	cfgJSON, err := opencodeConfigJSON(rb.ollamaURL, rb.model, rb.fastModel)
	if err != nil {
		return err
	}
	env["OPENCODE_CONFIG_CONTENT"] = cfgJSON
	env["XDG_DATA_HOME"] = opencodeDataMount
	return nil
}

// applyBackendEnv writes the model-routing / credential half of the agent's
// environment, which is the only part that differs between the two backends.
//
//   - ollama: point Claude Code at the shared Ollama daemon and map EVERY
//     model tier to this agent's models -- leaving sonnet/opus unmapped is
//     what makes Task and Explore subagents fail with "model may not exist"
//     against a non-Anthropic backend. ANTHROPIC_API_KEY is set empty so
//     Claude Code cannot silently fall back to the real cloud.
//   - anthropic: no base URL, no model overrides (real Anthropic defaults),
//     and ONLY the one of ANTHROPIC_API_KEY / CLAUDE_CODE_OAUTH_TOKEN the
//     operator's stored shared credential actually populates. The other is
//     left unset, not set empty: unlike the ollama path (where an empty
//     ANTHROPIC_API_KEY is deliberate, to block a silent cloud fallback), an
//     empty ANTHROPIC_API_KEY="" sitting next to a real CLAUDE_CODE_OAUTH_TOKEN
//     makes Claude Code skip the token and drop to an interactive login.
//
// The one carried-over quirk: if the operator cleared OllamaURL entirely
// (the historical "just use the real cloud with a static key" escape hatch),
// an ollama agent falls back to cfg.AnthropicAPIKey with no routing -- so
// that deployment shape keeps working without anyone having to switch every
// agent to the anthropic backend.
func (m *Manager) applyBackendEnv(env map[string]string, rb resolvedBackend) {
	switch rb.kind {
	case config.BackendAnthropic:
		// resolveBackend guarantees exactly one of these is non-empty. Set
		// only that one -- see this function's header for why a blank var is
		// not harmless on the anthropic path.
		if rb.apiKey != "" {
			env["ANTHROPIC_API_KEY"] = rb.apiKey
		}
		if rb.oauthToken != "" {
			env["CLAUDE_CODE_OAUTH_TOKEN"] = rb.oauthToken
		}

	case config.BackendOllama:
		// rb.ollamaURL is the per-agent override if the request carried one,
		// else the operator's OllamaURL. Empty only when the operator cleared
		// OLLAMA_URL entirely and the request named none -- the historical
		// "just use the real cloud with a static key" escape hatch.
		if rb.ollamaURL == "" {
			env["ANTHROPIC_API_KEY"] = m.cfg.AnthropicAPIKey.Reveal()
			return
		}
		env["ANTHROPIC_API_KEY"] = ""
		env["ANTHROPIC_BASE_URL"] = rb.ollamaURL
		env["ANTHROPIC_AUTH_TOKEN"] = m.cfg.AnthropicAuthToken.Reveal()
		env["ANTHROPIC_MODEL"] = rb.model
		env["ANTHROPIC_DEFAULT_OPUS_MODEL"] = rb.model
		env["ANTHROPIC_DEFAULT_SONNET_MODEL"] = rb.fastModel
		env["ANTHROPIC_DEFAULT_HAIKU_MODEL"] = rb.fastModel
	}
}

// waitTmuxSession polls `tmux has-session -t main` inside the agent container
// until it answers 0.
//
// This is the create flow's real readiness signal. A running container proves
// nothing: entrypoint.sh may still be writing configuration, or tmux-boot.sh
// may have failed outright. An agent whose container runs but whose session
// never appeared is a broken agent, and marking it running would be a lie the
// UI would then repeat.
func (m *Manager) waitTmuxSession(ctx context.Context, a store.Agent) error {
	cmd := []string{"tmux", "has-session", "-t", tmuxSession}
	deadline := time.Now().Add(m.opts.TmuxReadyTimeout)
	var last string
	for {
		code, out, err := m.runExec(ctx, a.ContainerID, cmd)
		switch {
		case err != nil:
			last = err.Error()
		case code == 0:
			return nil
		default:
			last = fmt.Sprintf("exit code %d: %s", code, strings.TrimSpace(out))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the tmux %q session did not appear in agent container %q within %s (last check: %s)",
				tmuxSession, a.ContainerName, m.opts.TmuxReadyTimeout, last)
		}
		if err := sleepCtx(ctx, m.opts.PollInterval); err != nil {
			return err
		}
	}
}

// verifyDependaproxyReachable proves the dind sidecar can actually reach the
// shared dependaproxy container over the dinernet, after ensureDindRunning
// has just (re)started or recreated it.
//
// waitHealthy's smoke test ("docker run --rm busybox true") only proves the
// sidecar's OWN nested daemon can create containers on its own internal
// bridge -- it never exercises the sidecar's egress out through its
// dinernet-facing interface to a sibling container. A (re)created or
// restarted dind container's veth/bridge attachment (torn down and replumbed
// by Docker on every stop+start, not just a full recreate) can take a few
// seconds to settle, which otherwise surfaces as a connection timeout the
// first time something inside the sidecar tries to reach dependaproxy --
// invisible to the operator, since nothing here ever checked for it. This
// closes that gap by waiting here instead of leaving whoever is inside the
// agent to discover it.
//
// Best-effort: only runs when a dependaproxy address is already recorded
// (an old record, or one that raced connectDependaproxy, might not have one
// yet), and a failure is logged, not returned to the caller -- the sidecar
// is still usable for everything that does not need dependaproxy, and it may
// simply be down for a reason retrying from here cannot fix.
func (m *Manager) verifyDependaproxyReachable(ctx context.Context, a store.Agent) {
	if !a.DependaproxyDinernetIP.IsValid() {
		return
	}
	port := "8080"
	if u, err := url.Parse(m.cfg.DependaproxyURL); err == nil && u.Port() != "" {
		port = u.Port()
	}
	addr := a.DependaproxyDinernetIP.String()
	ref := firstNonEmpty(a.DindContainerID, a.DindContainerName, dindContainerName(a.ID))
	cmd := []string{"nc", "-z", "-w2", "-n", addr, port}
	deadline := time.Now().Add(m.opts.DependaproxyReachableTimeout)
	var last string
	for {
		code, out, err := m.runExec(ctx, ref, cmd)
		switch {
		case err != nil:
			last = err.Error()
		case code == 0:
			return
		default:
			last = fmt.Sprintf("exit code %d: %s", code, strings.TrimSpace(out))
		}
		if time.Now().After(deadline) {
			m.log.WarnContext(ctx, "the dind sidecar still cannot reach dependaproxy over the dinernet; "+
				"npm/pip/go installs inside it will time out until this clears on its own or dependaproxy is checked",
				"agent_id", a.ID, "dependaproxy_addr", addr+":"+port, "last_check", last)
			return
		}
		if err := sleepCtx(ctx, m.opts.PollInterval); err != nil {
			return
		}
	}
}

// runExec runs one short command in a container and returns its exit code and
// combined output.
//
// The exec only STARTS on attach, and it only finishes once its output has
// been drained, so both are mandatory even when the output is not wanted.
func (m *Manager) runExec(ctx context.Context, containerID string, cmd []string) (int, string, error) {
	execID, err := m.docker.ExecCreate(ctx, containerID, dockerclient.ExecSpec{Cmd: cmd})
	if err != nil {
		return 0, "", fmt.Errorf("preparing %v in container %q: %w", cmd, containerID, err)
	}
	stream, err := m.docker.ExecAttach(ctx, execID)
	if err != nil {
		return 0, "", fmt.Errorf("attaching to %v in container %q: %w", cmd, containerID, err)
	}
	raw, readErr := io.ReadAll(stream)
	_ = stream.Close()
	if readErr != nil {
		return 0, "", fmt.Errorf("reading the output of %v in container %q: %w", cmd, containerID, readErr)
	}

	status, err := m.awaitExec(ctx, execID)
	if err != nil {
		return 0, "", err
	}
	return status.ExitCode, demuxBestEffort(raw), nil
}

// awaitExec polls until the exec process has finished, which is the only way
// to get its exit status.
func (m *Manager) awaitExec(ctx context.Context, execID string) (dockerclient.ExecStatus, error) {
	deadline := time.Now().Add(m.opts.ExecTimeout)
	for {
		st, err := m.docker.ExecInspect(ctx, execID)
		if err != nil {
			return dockerclient.ExecStatus{}, fmt.Errorf("inspecting exec %q: %w", execID, err)
		}
		if !st.Running {
			return st, nil
		}
		if time.Now().After(deadline) {
			return dockerclient.ExecStatus{}, fmt.Errorf("exec %q did not finish within %s", execID, m.opts.ExecTimeout)
		}
		if err := sleepCtx(ctx, m.opts.PollInterval); err != nil {
			return dockerclient.ExecStatus{}, err
		}
	}
}

// demuxBestEffort renders an exec's captured bytes as text. A non-TTY exec
// stream is Docker's multiplexed framing; anything else (a TTY exec, an
// in-memory test double) is already plain. The output here is only ever a
// diagnostic in an error message, so an unrecognised framing falls back to the
// raw bytes rather than failing the operation that produced it.
//
// stdcopy.StdCopy's own contract is that a source shorter than one 8-byte
// frame header is treated as a clean EOF: it returns zero bytes written and a
// NIL error, not an error the case above can catch. Confirmed against a real
// daemon: dockerclient.Docker.ExecAttach always attaches with Tty:true
// regardless of the exec's own creation-time TTY, so a short-output, non-TTY
// exec (like reading back a single pane's pid) gets streamed raw rather than
// multiplexed -- exactly the input this silently-empty case swallows. Without
// this fallback, that real output is lost rather than merely unparsed.
func demuxBestEffort(raw []byte) string {
	var stdout, stderr bytes.Buffer
	if err := dockerclient.DemuxStream(&stdout, &stderr, bytes.NewReader(raw)); err != nil {
		return string(raw)
	}
	if out := stdout.String() + stderr.String(); out != "" || len(raw) == 0 {
		return out
	}
	return string(raw)
}

// markRunning is the last create step: every resource exists and the tmux
// session answered.
func (m *Manager) markRunning(ctx context.Context, a *store.Agent) error {
	return m.stamp(ctx, a, "the running status", func(ag *store.Agent) {
		ag.Status = store.StatusRunning
		ag.ErrorMessage = ""
	})
}

// rollback undoes a failed create and gives the slot back.
//
// It runs on a context detached from the caller's, with its own timeout: the
// most common reason a create fails is that its context was cancelled, and a
// rollback that inherited that cancellation would leak every resource it was
// created to remove. Failures here are logged, never returned -- the caller
// already has the error that matters, and anything rollback could not remove
// still carries the managed labels for the next reconcile pass to find.
func (m *Manager) rollback(ctx context.Context, a store.Agent, cause error) {
	m.log.ErrorContext(ctx, "agent create failed; tearing down and releasing the slot",
		"agent_id", a.ID, "error", cause)

	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.opts.TeardownTimeout)
	defer cancel()

	if err := m.teardown(tctx, a); err != nil {
		m.log.ErrorContext(tctx, "create rollback left docker resources behind; the next reconcile pass will retry them",
			"agent_id", a.ID, "error", err)
	}
	// The record goes LAST and unconditionally: a failed attempt must never
	// permanently consume one of the MAX_AGENTS slots.
	if err := m.store.Delete(tctx, a.ID); err != nil {
		m.log.ErrorContext(tctx, "create rollback could not delete the agent record; its slot stays reserved until the next reconcile",
			"agent_id", a.ID, "error", err)
	}
}

// stamp applies mutate to the stored record and refreshes a in place, so the
// caller always holds what is actually persisted.
func (m *Manager) stamp(ctx context.Context, a *store.Agent, what string, mutate func(*store.Agent)) error {
	updated, err := m.store.Update(ctx, a.ID, func(ag *store.Agent) error {
		mutate(ag)
		return nil
	})
	if err != nil {
		return fmt.Errorf("recording %s for agent %q: %w", what, a.ID, err)
	}
	*a = updated
	return nil
}

// labelsFor is the label set every resource this package creates carries.
func labelsFor(id string, role Role) map[string]string {
	return map[string]string{
		LabelManaged: LabelManagedValue,
		LabelAgentID: id,
		LabelRole:    string(role),
	}
}

// managedSelector matches every resource any docker-operator manages,
// regardless of which agent it belongs to. It is what the reconcile pass
// lists by.
func managedSelector() map[string]string {
	return map[string]string{LabelManaged: LabelManagedValue}
}

// The per-agent resource names, matching the plan's resource-naming section.
// They are pure functions of the agent ID so that teardown still works for a
// record that crashed before its names were stamped in.

func agentContainerName(id string) string     { return resourcePrefix + "-agent-" + id }
func dindContainerName(id string) string      { return resourcePrefix + "-dind-" + id }
func dinernetName(id string) string           { return agentContainerName(id) + "-dinernet" }
func workspaceVolumeName(id string) string    { return agentContainerName(id) + "-workspace" }
func claudeConfigVolumeName(id string) string { return agentContainerName(id) + "-claude-config" }
func dindCacheVolumeName(id string) string    { return agentContainerName(id) + "-dind-cache" }

// sleepCtx sleeps for d, or returns early with ctx's error if it is cancelled
// first. Every poll loop in this package uses it so a cancelled create stops
// promptly instead of at the next tick.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
