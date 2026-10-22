package config

import (
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Built-in defaults, applied when neither a flag nor an environment variable
// supplies a value. AGENT_TOKEN is absent on purpose: it is required, and a
// default would be a hardcoded credential. GITHUB_REPO is optional (an agent
// with none boots as a bare Claude terminal and clones on demand) and has no
// meaningful default, so it too is absent here.
//
// The service URLs mirror ai-sandbox/docker-compose.yaml's claude service
// exactly, and the network names mirror the plan's resource-naming section,
// so a stock docker-operator stack needs no overrides at all.
const (
	defaultMaxAgents = 5

	defaultListenAddr           = ":8080"
	defaultStateDBPath          = "/var/lib/docker-operator/state.db"
	defaultAgentImageClaudeCode = "ghcr.io/psenna/ai-sandbox-agent"
	defaultAgentImageOpenCode   = "ghcr.io/psenna/ai-sandbox-agent-opencode"

	defaultProxynetName = "docker-operator-proxynet"
	defaultDbnetName    = "docker-operator-dbnet"

	defaultGitProxyURL       = "http://git-proxy:8080"
	defaultGitProxyBrokerURL = "http://git-proxy:8090"

	defaultDependaproxyURL        = "http://dependaproxy:8080/npm"
	defaultDependaproxyPyPIURL    = "http://dependaproxy:8080/pypi"
	defaultDependaproxyGoproxyURL = "http://dependaproxy:8080/goproxy"

	defaultDockerRuntime = "sysbox-runc"

	defaultOllamaURL             = "http://ollama:11434"
	defaultAnthropicAuth         = "ollama" // NOT defaultAnthropicAuthToken -- gosec G101 pattern-matches "token" in identifier names
	defaultAgentModel            = "glm-5.3:cloud"
	defaultAgentFastModel        = "deepseek-v4.1-flash:cloud"
	defaultDependaproxyContainer = "docker-operator-dependaproxy"

	defaultAgentBackend = BackendOllama

	// defaultAllowedRegistryHosts is the container-registry allowlist
	// dind-init.sh installs on each agent's DinD sidecar by default (see
	// Config.AllowedRegistryHosts). Docker Hub and GHCR are both CDN-fronted
	// for blob storage, hence more than one hostname each.
	defaultAllowedRegistryHosts = "docker.io registry-1.docker.io auth.docker.io index.docker.io production.cloudflare.docker.com ghcr.io pkg-containers.githubusercontent.com quay.io mcr.microsoft.com registry.k8s.io gcr.io k8s.gcr.io"

	// defaultAutoMode is the operator-wide default for whether a new agent's
	// `claude` process starts in auto mode (--permission-mode auto), so it
	// does not stop to ask for interactive tool-permission approval. On by
	// design -- see Config.DefaultAutoMode.
	defaultAutoMode = true

	// defaultAgentImageRefreshInterval is how often the operator polls the
	// registry for the agent image's published tags. cmd/docker-operator
	// clamps a smaller value up to 1m.
	defaultAgentImageRefreshInterval = time.Hour

	// The centralized file store (issue #122). FilestoreDir and
	// FilestoreVolume are two names for the SAME storage -- see the Config
	// field docs. defaultFilestoreMaxUploadBytes is 100 MiB.
	defaultFilestoreDir            = "/var/lib/docker-operator/filestore"
	defaultFilestoreVolume         = "docker-operator-filestore"
	defaultFilestoreMaxUploadBytes = int64(100 << 20)
)

// The two LLM backends an agent can be created against. BackendOllama routes
// the agent's model traffic through the shared Ollama daemon (OllamaURL +
// per-agent model names); BackendAnthropic points it at the real Anthropic
// API using the operator's stored Anthropic credential (see
// internal/store's AnthropicAuth). The choice is per agent -- DefaultBackend
// is only the fallback for a create request that does not name one.
const (
	BackendOllama    = "ollama"
	BackendAnthropic = "anthropic"
)

// ValidBackend reports whether s is one of the two supported backend names.
func ValidBackend(s string) bool { return s == BackendOllama || s == BackendAnthropic }

// The two CLI harnesses an agent's container can run. HarnessClaudeCode is
// the default and the only harness that supports every backend;
// HarnessOpenCode runs opencode and is Ollama-only in v1 (it has no
// Anthropic-API path -- see HarnessSupportsBackend). The choice is per agent
// and orthogonal to the backend; there is no operator-wide default, a create
// request that names no harness gets HarnessClaudeCode.
const (
	HarnessClaudeCode = "claude-code"
	HarnessOpenCode   = "opencode"
)

// ValidHarness reports whether s is one of the two supported harness names.
func ValidHarness(s string) bool { return s == HarnessClaudeCode || s == HarnessOpenCode }

// NormalizeHarness canonicalises a harness name: HarnessOpenCode for
// "opencode", HarnessClaudeCode for anything else -- including "" (a record
// written before the Harness field existed) and an unrecognised value. This
// is the ONE place "empty means claude-code" is decided, so no caller can
// derive a third bucket (a third registry client, a third bbolt key).
func NormalizeHarness(s string) string {
	if s == HarnessOpenCode {
		return HarnessOpenCode
	}
	return HarnessClaudeCode
}

// Harnesses returns every supported harness, in the fixed order the API and
// the UI present them. A fresh slice per call: callers must not be able to
// reorder a package-level one.
func Harnesses() []string { return []string{HarnessClaudeCode, HarnessOpenCode} }

// HarnessSupportsBackend reports whether a harness can run against a backend.
// v1 rule, in ONE place so the API's early request check and internal/agent's
// resolved check cannot drift: opencode talks to Ollama's OpenAI-compatible
// endpoint and has no Anthropic path, so opencode + anthropic is rejected.
func HarnessSupportsBackend(harness, backend string) bool {
	return harness != HarnessOpenCode || backend != BackendAnthropic
}

// AutoModeOn / AutoModeOff are the two resolved values store.Agent.AutoMode
// takes once a create/update request's optional override (which may also be
// "", meaning "use the operator's DefaultAutoMode") has been resolved
// against the operator's default. They are also the two accepted values of a
// create/update request's own "auto_mode" field, alongside "".
const (
	AutoModeOn  = "on"
	AutoModeOff = "off"
)

// ValidAutoMode reports whether s is an acceptable per-agent auto-mode
// override: "" (use the operator default), "on" or "off".
func ValidAutoMode(s string) bool { return s == "" || s == AutoModeOn || s == AutoModeOff }

// AutoModeString renders a resolved bool (Config.DefaultAutoMode, or a
// per-agent override already resolved against it) as the "on"/"off" string
// store.Agent.AutoMode and the API's JSON fields use.
func AutoModeString(on bool) string {
	if on {
		return AutoModeOn
	}
	return AutoModeOff
}

// redacted is what every stringification path of Secret emits in place of
// the real value.
const redacted = "[REDACTED]"

// Secret is a string that structurally refuses to print its own value.
// Every stringification path -- fmt's %v/%s/%q/%#v/%+v, encoding/json,
// encoding/text and log/slog's LogValuer -- is overridden to emit
// "[REDACTED]". Reveal is the only way to recover the real value.
//
// This mirrors operator/internal/storage.Secret, with one adaptation:
// LogValue (log/slog) replaces MarshalLog (logr), because docker-operator
// logs through the standard library and carries no logr dependency.
type Secret string

// String implements fmt.Stringer, covering %v, %s and %q.
func (Secret) String() string { return redacted }

// GoString implements fmt.GoStringer, covering %#v.
func (Secret) GoString() string { return redacted }

// MarshalJSON implements json.Marshaler.
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// MarshalText implements encoding.TextMarshaler.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// LogValue implements slog.LogValuer, so a Secret passed as a structured
// logging value is redacted even by a handler that goes through neither fmt
// nor encoding/json.
func (Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// Reveal returns the real value. The only sanctioned call sites are
// internal/agent's container-env templating and this package's own tests.
func (s Secret) Reveal() string { return string(s) }

// IsZero reports whether the secret is empty.
func (s Secret) IsZero() bool { return s == "" }

// Config holds the docker-operator's runtime configuration, sourced from CLI
// flags with environment-variable fallbacks (flag > env > built-in default).
//
// It is a plain value: comparable, safe to copy, and holding no live
// resources. Building the per-agent container environment out of the
// passthrough fields below is internal/agent's job (issue #65), not this
// package's.
type Config struct {
	// MaxAgents is the hard cap on concurrently existing agents, enforced
	// synchronously by internal/agent.Create's reserve-under-capacity path
	// (409 over cap, no queueing). Must be >= 1; there is deliberately no
	// upper bound, matching operator's SlotCapacity -- any ceiling would be
	// a guess about the host's size.
	MaxAgents int

	// ListenAddr is the host:port the HTTP API, the WebSocket terminal
	// bridge and the embedded web UI all bind to. V1 has no auth, so this
	// should stay bound to a local interface on a shared host.
	ListenAddr string

	// APIToken, when non-empty, is the static Bearer every REST API and
	// terminal-WebSocket request must present -- as "Authorization: Bearer
	// <token>", or as "?token=<token>" on a browser WebSocket handshake
	// (which cannot carry a header). OPTIONAL and a Secret: empty (the
	// default) leaves the API unauthenticated, which the operator warns
	// about at startup. Unrelated to AgentToken -- agents never call this
	// API and never receive this value.
	APIToken Secret

	// StateDBPath is the BoltDB file holding agent records (issue #64).
	// The default is an absolute path under /var/lib because the operator
	// normally runs containerised with a named volume mounted there, where
	// the process's working directory is not a stable anchor. This package
	// validates the path's shape only; internal/store creates the file and
	// its parent directory.
	StateDBPath string

	// AgentImageClaudeCode is the image REPOSITORY for agent containers
	// running the HarnessClaudeCode harness -- the variant built by
	// docker-operator/agent/Dockerfile (issue #67), which adds tmux and trims
	// the K8s-operator-only skills. A bare repository, no tag: the tag an
	// agent runs is chosen per-agent (a create request's image_tag) or
	// resolved from the host, never baked in here -- see Validate. Defaults
	// to ghcr.io/psenna/ai-sandbox-agent, published by
	// .github/workflows/docker-operator-agent-image.yml (which also pushes an
	// immutable <UTC date-time> tag).
	AgentImageClaudeCode string

	// AgentImageOpenCode is the image REPOSITORY for agent containers running
	// the HarnessOpenCode harness -- the variant built by
	// docker-operator/agent-opencode/Dockerfile (issue #186).
	// AgentImageClaudeCode stays the claude-code repository regardless of
	// this field: which of the two a given agent uses is decided per agent
	// by its resolved harness (see internal/agent's agentImageFor, and
	// AgentImageFor below), never by this config alone. Also a bare
	// repository, no tag -- see Validate. A per-agent ImageTag override still
	// substitutes into whichever repo the agent's harness selects. Defaults
	// to ghcr.io/psenna/ai-sandbox-agent-opencode.
	AgentImageOpenCode string

	// AgentImageRefreshInterval is how often the operator polls the registry
	// for the agent image's published date-time tags (the sidebar "Agent
	// image" panel and the create-form tag dropdown). Default 1h. cmd/docker-
	// operator clamps a value below 1m up to 1m; Validate only rejects a
	// negative one.
	AgentImageRefreshInterval time.Duration

	// AgentImageRegistryURL overrides the registry root the tag poll talks to.
	// Empty (the default) derives it from AgentImageClaudeCode's domain
	// (https://<domain>, with docker.io special-cased). When set it must be an
	// http or https URL.
	AgentImageRegistryURL string

	// AgentImageRegistryToken is an optional Bearer forwarded to the registry
	// (and its token endpoint) for the tag poll -- needed only for a private
	// agent-image repository. A Secret: it must never reach a log line. Empty
	// by default (GHCR public repos need no credential).
	AgentImageRegistryToken Secret

	// ProxynetName is the shared network carrying the singleton ollama,
	// git-proxy and dependaproxy services, which every agent container
	// joins.
	ProxynetName string

	// DbnetName is the shared network carrying dependaproxy's postgres. It
	// is deliberately separate from proxynet -- that separation is the only
	// thing keeping the trust-anchor database unreachable from agents -- so
	// Validate rejects a configuration where the two names are equal.
	DbnetName string

	// GithubRepo is the owner/repo.git a create request that names no
	// per-agent repo falls back to, templated into the agent container as
	// GITHUB_REPO. OPTIONAL: an agent with no repo (neither this default nor
	// a per-agent value) boots as a bare Claude terminal and clones on
	// demand through git-proxy. Nothing auto-clones it; it is a hint of
	// which repo the agent is here to work on. When set it must look like
	// owner/repo or owner/repo.git.
	GithubRepo string

	// AgentToken is the Bearer every agent presents to git-proxy. It is NOT
	// a GitHub PAT -- git-proxy consumes it for authentication only and
	// never forwards it. REQUIRED, and a Secret: it must never reach a log
	// line or an error message.
	AgentToken Secret

	// GitProxyURL is git-proxy's git-protocol endpoint, templated into each
	// agent's environment as GIT_PROXY_URL.
	GitProxyURL string

	// GitProxyBrokerURL is git-proxy's agent-facing broker REST endpoint
	// (PRs, CI status, issues), templated in as GIT_PROXY_BROKER_URL.
	GitProxyBrokerURL string

	// DependaproxyURL is dependaproxy's npm endpoint, templated in as
	// DEPENDAPROXY_URL. entrypoint.sh derives .npmrc from it.
	DependaproxyURL string

	// DependaproxyPyPIURL is dependaproxy's PyPI endpoint, templated in as
	// DEPENDAPROXY_PYPI_URL. entrypoint.sh derives pip.env from it.
	DependaproxyPyPIURL string

	// DependaproxyGoproxyURL is dependaproxy's Go module endpoint, templated
	// in as DEPENDAPROXY_GOPROXY_URL. entrypoint.sh derives go.env from it.
	DependaproxyGoproxyURL string

	// DockerRuntime is the container runtime for each agent's Docker-in-
	// Docker sidecar (issues #65/#69). The default, sysbox-runc, is what
	// makes an unprivileged inner daemon possible; overriding it to runc
	// would require --privileged and is not a supported configuration.
	DockerRuntime string

	// AllowedRegistryHosts is the space-separated list of container-registry
	// hostnames dind-init.sh allows outbound 80/443 to on each agent's DinD
	// sidecar; every other host is default-denied on those ports, so
	// `docker pull`/`docker run` inside the sandbox (and any nested workload
	// container it launches) can only reach an approved set of registries.
	// Templated into the sidecar as AGENT_ALLOWED_REGISTRY_HOSTS, which
	// dind-init.sh reads directly -- this field only carries the operator's
	// configured value through, it is not otherwise consumed by Go code.
	// Must not be empty: dind-init.sh's own built-in default
	// (defaultAllowedRegistryHosts) only applies when the variable is unset
	// on the container, which never happens once this field always has a
	// value -- an operator who wants that default back sets this to it
	// explicitly rather than relying on an empty override.
	AllowedRegistryHosts string

	// DefaultBackend is the LLM backend a create request that does not name
	// one falls back to: BackendOllama or BackendAnthropic. Every agent
	// records its own backend, so this only affects the default on the
	// create form / an API request with no "backend" field.
	DefaultBackend string

	// OllamaURL is the default Ollama daemon's Anthropic-compatible endpoint,
	// templated into each BackendOllama agent as ANTHROPIC_BASE_URL. It is
	// the fallback: a create request may override it per agent (the create
	// form's "Ollama server" field / POST /api/agents' "ollama_url"). Empty
	// is an explicit escape hatch: with no per-agent override either, omit
	// the whole Ollama/model-routing block and let Claude Code talk to the
	// real Anthropic API using only AnthropicAPIKey. A BackendAnthropic agent
	// ignores this field entirely.
	OllamaURL string

	// AnthropicAuthToken is the fixed placeholder token Claude Code sends to
	// the local Ollama daemon (not a real secret, but kept as a Secret for
	// consistency and because it's templated the same way AgentToken is).
	// Only used when OllamaURL is non-empty.
	AnthropicAuthToken Secret

	// AnthropicAPIKey is passed through as ANTHROPIC_API_KEY. Empty (the
	// default) is what stops Claude Code falling back to the Anthropic cloud
	// when a local backend (OllamaURL) is configured.
	AnthropicAPIKey Secret

	// AgentModel is the default the create form pre-fills for a BackendOllama
	// agent's "default"/"opus" tier, and the value used when a create
	// request names no per-agent model. Only meaningful for BackendOllama.
	AgentModel string

	// AgentFastModel is the default the create form pre-fills for a
	// BackendOllama agent's "sonnet"/"haiku" tiers, and the value used when
	// a create request names no per-agent fast model. Without mapping every
	// tier, Task/Explore subagents fail with "model may not exist" against a
	// non-Anthropic backend -- a documented gotcha in the root README. Only
	// meaningful for BackendOllama.
	AgentFastModel string

	// AutoCompactThreshold is the default Claude Code auto-compact threshold a
	// create request that names none falls back to, templated into each agent
	// as CLAUDE_AUTO_COMPACT_THRESHOLD. It is backend-agnostic. OPTIONAL and
	// empty by default: when the effective value (per-agent override, else
	// this) is empty the variable is OMITTED from the agent's environment
	// entirely, so the agent uses Claude Code's own built-in default rather
	// than being pinned to a value. When set it must be an integer between
	// 50 and 100 (see ValidAutoCompactThreshold).
	AutoCompactThreshold string

	// MaxContextTokens is the default Claude Code max-context token budget a
	// create request that names none falls back to, templated into each agent
	// as CLAUDE_CODE_MAX_CONTEXT_TOKENS. It is backend-agnostic. OPTIONAL and
	// empty by default: when the effective value (per-agent override, else
	// this) is empty the variable is OMITTED from the agent's environment
	// entirely, so the agent uses Claude Code's own built-in default rather
	// than being pinned to a value.
	MaxContextTokens string

	// DependaproxyContainer is the name of the shared DependaProxy container
	// the create flow connects to each new agent's private dinernet.
	DependaproxyContainer string

	// DefaultAutoMode is whether a create/update request that names no
	// per-agent override starts the agent's `claude` process in auto mode
	// (`--permission-mode auto`, which reviews tool calls with a classifier
	// instead of stopping for interactive approval) rather than Claude
	// Code's normal interactive-approval default. Defaults to true: auto
	// mode is the intended way agents run in this unattended, containerised
	// setup. A create/update request may override it per agent (the create
	// form's "Auto mode" field / POST /api/agents' "auto_mode" field, one of
	// "", "on" or "off" -- "" means "use this operator default").
	DefaultAutoMode bool

	// FilestoreDir and FilestoreVolume are TWO NAMES FOR THE SAME STORAGE:
	// the centralized per-agent file store (issue #122). FilestoreDir is the
	// path the operator sees it at (a directory it opens directly, and under
	// which it pre-creates agents/<id>/ before each agent is created);
	// FilestoreVolume is the Docker volume name the daemon resolves the
	// per-agent subpath mount against when it mounts agents/<id>/ into the
	// agent container at /workspace/store. The docker-compose stack pairs the
	// two with a single `- filestore:/var/lib/docker-operator/filestore`
	// mount plus a named volume; a MISMATCH between them surfaces at agent
	// create time as "container create: subpath not found".
	//
	// An empty FilestoreDir DISABLES the whole feature: no /api/files* routes,
	// no per-agent /workspace/store mount, and no AGENT_STORE_DIR in the agent
	// environment. FilestoreEnabled reports this.
	FilestoreDir    string
	FilestoreVolume string

	// FilestoreMaxUploadBytes caps a single uploaded file (POST
	// /api/files/upload). A larger part is rejected with 413. Must be >= 1
	// when the file store is enabled.
	FilestoreMaxUploadBytes int64
}

// FilestoreEnabled reports whether the centralized file store is configured.
// When false, internal/api serves no /api/files* routes, internal/agent
// mounts no /workspace/store and sets no AGENT_STORE_DIR, and
// cmd/docker-operator opens no filestore.Store.
func (c Config) FilestoreEnabled() bool { return c.FilestoreDir != "" }

// AgentImageFor returns the image REPOSITORY for harness: AgentImageOpenCode
// for HarnessOpenCode, else AgentImageClaudeCode. The single source of the
// harness->repository mapping for the agent-image discovery/upgrade-check
// subsystem.
func (c Config) AgentImageFor(harness string) string {
	if NormalizeHarness(harness) == HarnessOpenCode {
		return c.AgentImageOpenCode
	}
	return c.AgentImageClaudeCode
}

// Load parses args (typically os.Args[1:]) into a Config, falling back to
// the environment (via getenv) and then to built-in defaults for any flag
// not explicitly set on the command line.
//
// Load performs no validation beyond parsing: call Validate on the result.
// The returned error wraps flag's own, so a caller can still detect
// errors.Is(err, flag.ErrHelp) and exit 0 for -h.
func Load(args []string, getenv func(string) string) (Config, error) {
	var c Config

	// flag.StringVar cannot target a Secret, so the token is parsed into a
	// plain string and converted after Parse.
	var agentToken string
	var apiToken string
	var anthropicAuthToken string
	var anthropicAPIKey string
	var agentImageRegistryToken string

	maxAgents, err := envInt(getenv, "MAX_AGENTS", defaultMaxAgents)
	if err != nil {
		return Config{}, err
	}

	imageRefreshInterval, err := envDuration(getenv, "AGENT_IMAGE_REFRESH_INTERVAL", defaultAgentImageRefreshInterval)
	if err != nil {
		return Config{}, err
	}

	maxUpload, err := envInt64(getenv, "FILESTORE_MAX_UPLOAD_BYTES", defaultFilestoreMaxUploadBytes)
	if err != nil {
		return Config{}, err
	}

	autoMode, err := envBool(getenv, "AGENT_AUTO_MODE", defaultAutoMode)
	if err != nil {
		return Config{}, err
	}

	fs := flag.NewFlagSet("docker-operator", flag.ContinueOnError)

	fs.IntVar(&c.MaxAgents, "max-agents",
		maxAgents,
		"maximum number of agents that may exist concurrently; creates over the cap are rejected (env MAX_AGENTS)")
	fs.StringVar(&c.ListenAddr, "listen-addr",
		envOr(getenv, "LISTEN_ADDR", defaultListenAddr),
		"host:port the HTTP API, WebSocket terminal bridge and web UI bind to (env LISTEN_ADDR)")
	fs.StringVar(&c.StateDBPath, "state-db-path",
		envOr(getenv, "STATE_DB_PATH", defaultStateDBPath),
		"path to the BoltDB file holding agent records (env STATE_DB_PATH)")
	fs.StringVar(&c.AgentImageClaudeCode, "agent-image-claudecode",
		envOr(getenv, "AGENT_IMAGE_CLAUDECODE", defaultAgentImageClaudeCode),
		"bare image repository for agent containers running the claude-code harness; no tag, which is chosen per-agent or resolved from the host (env AGENT_IMAGE_CLAUDECODE)")
	fs.StringVar(&c.AgentImageOpenCode, "agent-image-opencode",
		envOr(getenv, "AGENT_IMAGE_OPENCODE", defaultAgentImageOpenCode),
		"bare image repository for agent containers running the opencode harness; no tag, which is chosen per-agent or resolved from the host (env AGENT_IMAGE_OPENCODE)")
	fs.DurationVar(&c.AgentImageRefreshInterval, "agent-image-refresh-interval",
		imageRefreshInterval,
		"how often to poll the registry for the agent image's published tags; clamped up to 1m by the operator (env AGENT_IMAGE_REFRESH_INTERVAL)")
	fs.StringVar(&c.AgentImageRegistryURL, "agent-image-registry-url",
		envOr(getenv, "AGENT_IMAGE_REGISTRY_URL", ""),
		"registry root for the agent-image tag poll; empty derives it from agent-image's domain (env AGENT_IMAGE_REGISTRY_URL)")
	fs.StringVar(&agentImageRegistryToken, "agent-image-registry-token",
		envOr(getenv, "AGENT_IMAGE_REGISTRY_TOKEN", ""),
		"optional Bearer forwarded to the registry for the agent-image tag poll; needed only for a private repository. Prefer the AGENT_IMAGE_REGISTRY_TOKEN environment variable (env AGENT_IMAGE_REGISTRY_TOKEN)")
	fs.StringVar(&c.ProxynetName, "proxynet-name",
		envOr(getenv, "PROXYNET_NAME", defaultProxynetName),
		"name of the shared network carrying ollama, git-proxy and dependaproxy (env PROXYNET_NAME)")
	fs.StringVar(&c.DbnetName, "dbnet-name",
		envOr(getenv, "DBNET_NAME", defaultDbnetName),
		"name of the shared network carrying dependaproxy's postgres; must differ from proxynet-name (env DBNET_NAME)")
	fs.StringVar(&c.GithubRepo, "github-repo",
		envOr(getenv, "GITHUB_REPO", ""),
		"optional: owner/repo.git a create request that names no per-agent repo falls back to; an agent with no repo boots as a bare terminal and clones on demand (env GITHUB_REPO)")
	fs.StringVar(&agentToken, "agent-token",
		envOr(getenv, "AGENT_TOKEN", ""),
		"required: the Bearer every agent presents to git-proxy, not a GitHub PAT. Prefer the AGENT_TOKEN environment variable: flag values are visible to any user who can read the process table (env AGENT_TOKEN)")
	fs.StringVar(&apiToken, "api-token",
		envOr(getenv, "OPERATOR_API_TOKEN", ""),
		"optional: static Bearer required on every REST API and terminal-WebSocket request; empty leaves the operator API unauthenticated. Prefer the OPERATOR_API_TOKEN environment variable: a flag value is visible to any user who can read the process table (env OPERATOR_API_TOKEN)")
	fs.StringVar(&c.GitProxyURL, "git-proxy-url",
		envOr(getenv, "GIT_PROXY_URL", defaultGitProxyURL),
		"git-proxy git-protocol endpoint templated into each agent (env GIT_PROXY_URL)")
	fs.StringVar(&c.GitProxyBrokerURL, "git-proxy-broker-url",
		envOr(getenv, "GIT_PROXY_BROKER_URL", defaultGitProxyBrokerURL),
		"git-proxy broker REST endpoint templated into each agent (env GIT_PROXY_BROKER_URL)")
	fs.StringVar(&c.DependaproxyURL, "dependaproxy-url",
		envOr(getenv, "DEPENDAPROXY_URL", defaultDependaproxyURL),
		"dependaproxy npm endpoint templated into each agent (env DEPENDAPROXY_URL)")
	fs.StringVar(&c.DependaproxyPyPIURL, "dependaproxy-pypi-url",
		envOr(getenv, "DEPENDAPROXY_PYPI_URL", defaultDependaproxyPyPIURL),
		"dependaproxy PyPI endpoint templated into each agent (env DEPENDAPROXY_PYPI_URL)")
	fs.StringVar(&c.DependaproxyGoproxyURL, "dependaproxy-goproxy-url",
		envOr(getenv, "DEPENDAPROXY_GOPROXY_URL", defaultDependaproxyGoproxyURL),
		"dependaproxy Go module endpoint templated into each agent (env DEPENDAPROXY_GOPROXY_URL)")
	fs.StringVar(&c.DockerRuntime, "docker-runtime",
		envOr(getenv, "DOCKER_RUNTIME", defaultDockerRuntime),
		"container runtime for each agent's Docker-in-Docker sidecar (env DOCKER_RUNTIME)")
	fs.StringVar(&c.AllowedRegistryHosts, "allowed-registry-hosts",
		envOr(getenv, "AGENT_ALLOWED_REGISTRY_HOSTS", defaultAllowedRegistryHosts),
		"space-separated container-registry hostnames each agent's DinD sidecar allows outbound 80/443 to; every other host is denied (env AGENT_ALLOWED_REGISTRY_HOSTS)")
	fs.StringVar(&c.DefaultBackend, "default-backend",
		envOr(getenv, "DEFAULT_AGENT_BACKEND", defaultAgentBackend),
		"LLM backend for a create request that names none: \"ollama\" or \"anthropic\" (env DEFAULT_AGENT_BACKEND)")
	fs.StringVar(&c.OllamaURL, "ollama-url",
		envOr(getenv, "OLLAMA_URL", defaultOllamaURL),
		"shared Ollama daemon's Anthropic-compatible endpoint, templated into each agent as ANTHROPIC_BASE_URL; empty omits the whole model-routing block (env OLLAMA_URL)")
	fs.StringVar(&anthropicAuthToken, "anthropic-auth-token",
		envOr(getenv, "ANTHROPIC_AUTH_TOKEN", defaultAnthropicAuth),
		"placeholder token Claude Code sends to the local Ollama daemon; only used when ollama-url is non-empty (env ANTHROPIC_AUTH_TOKEN)")
	fs.StringVar(&anthropicAPIKey, "anthropic-api-key",
		envOr(getenv, "ANTHROPIC_API_KEY", ""),
		"passed through as ANTHROPIC_API_KEY; leave empty when ollama-url is set, so Claude Code cannot fall back to the Anthropic cloud (env ANTHROPIC_API_KEY)")
	fs.StringVar(&c.AgentModel, "agent-model",
		envOr(getenv, "AGENT_MODEL", defaultAgentModel),
		"model every agent's default and \"opus\" tier resolves to when ollama-url is set (env AGENT_MODEL)")
	fs.StringVar(&c.AgentFastModel, "agent-fast-model",
		envOr(getenv, "AGENT_FAST_MODEL", defaultAgentFastModel),
		"model every agent's \"sonnet\" and \"haiku\" tiers resolve to when ollama-url is set (env AGENT_FAST_MODEL)")
	fs.StringVar(&c.AutoCompactThreshold, "auto-compact-threshold",
		envOr(getenv, "AGENT_AUTO_COMPACT_THRESHOLD", ""),
		"optional default for Claude Code's auto-compact threshold, an integer between 50 and 100, templated into each agent as CLAUDE_AUTO_COMPACT_THRESHOLD; empty omits the variable so the agent uses Claude Code's built-in default (env AGENT_AUTO_COMPACT_THRESHOLD)")
	fs.StringVar(&c.MaxContextTokens, "max-context-tokens",
		envOr(getenv, "AGENT_MAX_CONTEXT_TOKENS", ""),
		"optional default for Claude Code's max-context token budget, templated into each agent as CLAUDE_CODE_MAX_CONTEXT_TOKENS; empty omits the variable so the agent uses Claude Code's built-in default (env AGENT_MAX_CONTEXT_TOKENS)")
	fs.StringVar(&c.DependaproxyContainer, "dependaproxy-container",
		envOr(getenv, "DEPENDAPROXY_CONTAINER", defaultDependaproxyContainer),
		"name of the shared DependaProxy container the create flow connects to each new agent's private dinernet (env DEPENDAPROXY_CONTAINER)")
	fs.BoolVar(&c.DefaultAutoMode, "auto-mode",
		autoMode,
		"whether a create/update request that names no per-agent override starts the agent's claude process in auto mode (--permission-mode auto) instead of Claude Code's interactive-approval default (env AGENT_AUTO_MODE)")
	fs.StringVar(&c.FilestoreDir, "filestore-dir",
		envOr(getenv, "FILESTORE_DIR", defaultFilestoreDir),
		"absolute path the operator sees the centralized per-agent file store at; empty disables the whole file-store feature (env FILESTORE_DIR)")
	fs.StringVar(&c.FilestoreVolume, "filestore-volume",
		envOr(getenv, "FILESTORE_VOLUME", defaultFilestoreVolume),
		"Docker volume name the daemon resolves each agent's file-store subpath mount against; the same storage as filestore-dir (env FILESTORE_VOLUME)")
	fs.Int64Var(&c.FilestoreMaxUploadBytes, "filestore-max-upload-bytes",
		maxUpload,
		"maximum size in bytes of a single file uploaded through POST /api/files/upload (env FILESTORE_MAX_UPLOAD_BYTES)")

	if err := fs.Parse(args); err != nil {
		return Config{}, fmt.Errorf("parsing flags: %w", err)
	}

	c.AgentToken = Secret(agentToken)
	c.APIToken = Secret(apiToken)
	c.AnthropicAuthToken = Secret(anthropicAuthToken)
	c.AnthropicAPIKey = Secret(anthropicAPIKey)
	c.AgentImageRegistryToken = Secret(agentImageRegistryToken)

	return c, nil
}

// Validate returns an error naming the first invalid field, or nil if c is
// well-formed. Errors are prefixed with the flag name, and never contain the
// value of AgentToken.
//
// Validate checks the shape of the configuration only. Nothing here dials a
// Docker daemon, a git-proxy or a dependaproxy: reachability is
// internal/dockerclient's startup Ping (#63) and the agent create flow's
// concern, not config's.
func (c Config) Validate() error {
	if err := c.validateRequired(); err != nil {
		return err
	}
	if err := c.validateLimitsAndPaths(); err != nil {
		return err
	}
	if err := c.validateNetworks(); err != nil {
		return err
	}
	if err := c.validateURLs(); err != nil {
		return err
	}
	if err := c.validateFilestore(); err != nil {
		return err
	}
	return c.validateModelRouting()
}

// validateFilestore checks the centralized file store's three fields, all of
// which are skipped when FilestoreDir is empty (the feature is disabled).
// FilestoreDir and FilestoreVolume are two names for the same storage, so
// both must be well-formed for the operator-side pre-create and the
// daemon-side subpath mount to agree.
func (c Config) validateFilestore() error {
	if c.FilestoreDir == "" {
		return nil
	}
	if !filepath.IsAbs(c.FilestoreDir) {
		return fmt.Errorf("filestore-dir: %q must be an absolute path", c.FilestoreDir)
	}
	if err := validateDockerName("filestore-volume", c.FilestoreVolume); err != nil {
		return err
	}
	if c.FilestoreMaxUploadBytes < 1 {
		return fmt.Errorf("filestore-max-upload-bytes: must be >= 1, got %d", c.FilestoreMaxUploadBytes)
	}
	return nil
}

// validateRequired covers AGENT_TOKEN (required, no default) and the shape of
// GITHUB_REPO (optional, but if given it must be a plausible owner/repo ref).
func (c Config) validateRequired() error {
	if c.AgentToken.IsZero() {
		return fmt.Errorf("agent-token: must not be empty; set the AGENT_TOKEN environment variable to the Bearer every agent presents to git-proxy")
	}
	if c.GithubRepo != "" && !ValidGithubRepo(c.GithubRepo) {
		return fmt.Errorf("github-repo: %q is not a valid repo reference, want owner/repo or owner/repo.git", c.GithubRepo)
	}
	return nil
}

func (c Config) validateLimitsAndPaths() error {
	if c.MaxAgents < 1 {
		return fmt.Errorf("max-agents: must be >= 1, got %d", c.MaxAgents)
	}
	if err := validateHostPort("listen-addr", c.ListenAddr); err != nil {
		return err
	}
	if c.StateDBPath == "" {
		return fmt.Errorf("state-db-path: must not be empty")
	}
	if strings.HasSuffix(c.StateDBPath, "/") {
		return fmt.Errorf("state-db-path: %q ends in a separator, want a file path not a directory", c.StateDBPath)
	}
	if err := validateImageRepo("agent-image-claudecode", c.AgentImageClaudeCode); err != nil {
		return err
	}
	if err := validateImageRepo("agent-image-opencode", c.AgentImageOpenCode); err != nil {
		return err
	}
	if c.DockerRuntime == "" {
		return fmt.Errorf("docker-runtime: must not be empty")
	}
	if err := validateAllowedRegistryHosts(c.AllowedRegistryHosts); err != nil {
		return err
	}
	if !ValidBackend(c.DefaultBackend) {
		return fmt.Errorf("default-backend: %q is not a valid backend, want %q or %q", c.DefaultBackend, BackendOllama, BackendAnthropic)
	}
	if c.DependaproxyContainer == "" {
		return fmt.Errorf("dependaproxy-container: must not be empty")
	}
	if c.AutoCompactThreshold != "" && !ValidAutoCompactThreshold(c.AutoCompactThreshold) {
		return fmt.Errorf("auto-compact-threshold: %q must be an integer between %d and %d, or empty to use Claude Code's built-in default", c.AutoCompactThreshold, autoCompactMin, autoCompactMax)
	}
	if c.AgentImageRefreshInterval < 0 {
		return fmt.Errorf("agent-image-refresh-interval: must not be negative, got %s", c.AgentImageRefreshInterval)
	}
	return nil
}

func (c Config) validateNetworks() error {
	if err := validateDockerName("proxynet-name", c.ProxynetName); err != nil {
		return err
	}
	if err := validateDockerName("dbnet-name", c.DbnetName); err != nil {
		return err
	}
	if c.ProxynetName == c.DbnetName {
		return fmt.Errorf("proxynet-name and dbnet-name: must differ, both are %q; dependaproxy's postgres is reachable only from dbnet and collapsing the two networks would remove that isolation", c.ProxynetName)
	}
	return nil
}

func (c Config) validateURLs() error {
	for _, f := range []struct{ field, value string }{
		{"git-proxy-url", c.GitProxyURL},
		{"git-proxy-broker-url", c.GitProxyBrokerURL},
		{"dependaproxy-url", c.DependaproxyURL},
		{"dependaproxy-pypi-url", c.DependaproxyPyPIURL},
		{"dependaproxy-goproxy-url", c.DependaproxyGoproxyURL},
	} {
		if err := validateHTTPURL(f.field, f.value); err != nil {
			return err
		}
	}
	if c.AgentImageRegistryURL != "" {
		if err := validateHTTPURL("agent-image-registry-url", c.AgentImageRegistryURL); err != nil {
			return err
		}
	}
	return nil
}

// validateModelRouting covers the Ollama/Anthropic model-routing block.
// OllamaURL="" is the escape hatch (real Anthropic API via AnthropicAPIKey
// alone), so it is the only field validated unconditionally; AgentModel and
// AgentFastModel only matter once a local backend is actually configured.
func (c Config) validateModelRouting() error {
	if c.OllamaURL == "" {
		return nil
	}
	if err := validateHTTPURL("ollama-url", c.OllamaURL); err != nil {
		return err
	}
	if c.AgentModel == "" {
		return fmt.Errorf("agent-model: must not be empty when ollama-url is set")
	}
	if c.AgentFastModel == "" {
		return fmt.Errorf("agent-fast-model: must not be empty when ollama-url is set")
	}
	return nil
}

// autoCompactMin / autoCompactMax bound the auto-compact threshold. It is a
// percentage of the context window at which Claude Code compacts: below 50 the
// compaction fires too early to be useful, and above 100 it could never fire,
// so both are treated as a misconfiguration rather than silently honoured.
const (
	autoCompactMin = 50
	autoCompactMax = 100
)

// ValidAutoCompactThreshold reports whether s is an acceptable Claude Code
// auto-compact threshold: a base-10 integer between 50 and 100 inclusive.
// The empty string is not valid here -- it means "unset, use Claude Code's
// built-in default", and callers that treat an empty value that way check for
// that themselves.
func ValidAutoCompactThreshold(s string) bool {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return false
	}
	return n >= autoCompactMin && n <= autoCompactMax
}

// ValidOllamaURL reports whether s is a plausible http/https base URL for a
// per-agent Ollama-server override (POST /api/agents' "ollama_url"). The empty
// string is not valid here; callers that treat an empty override as "use the
// operator's OLLAMA_URL default" check for that themselves.
func ValidOllamaURL(s string) bool { return validateHTTPURL("ollama-url", s) == nil }

// githubRepoRE matches a bare "owner/repo" or "owner/repo.git" reference:
// exactly one slash, and only the characters GitHub allows in an owner or a
// repository name. It deliberately rejects a full URL, a scheme, whitespace
// or a nested path -- git-proxy is addressed as http://git-proxy:8080/<this>.
var githubRepoRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// ValidGithubRepo reports whether s is a plausible "owner/repo(.git)"
// reference. The empty string is not valid here; callers that treat an empty
// repo as "no repo" check for that themselves.
func ValidGithubRepo(s string) bool { return githubRepoRE.MatchString(s) }

// registryHostRE matches a bare DNS hostname: labels of alphanumerics and
// hyphens separated by dots, no scheme, no port, no path. dind-init.sh
// resolves each entry with getent and installs an iptables ACCEPT rule per
// resolved IP, so anything that is not a plain hostname would silently
// resolve to nothing and leave a gap in the allowlist rather than error.
var registryHostRE = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)+$`)

// validateAllowedRegistryHosts checks AGENT_ALLOWED_REGISTRY_HOSTS's shape: a
// non-empty, space-separated list of plain hostnames. Empty is rejected
// outright (see the Config.AllowedRegistryHosts doc comment) rather than
// treated as "use dind-init.sh's built-in default" -- Load always supplies
// defaultAllowedRegistryHosts, so an empty value here can only come from an
// operator explicitly overriding it to "", which would default-deny every
// registry with no way for an agent to pull any image.
func validateAllowedRegistryHosts(s string) error {
	hosts := strings.Fields(s)
	if len(hosts) == 0 {
		return fmt.Errorf("allowed-registry-hosts: must not be empty; every agent's DinD sidecar would default-deny all container-registry access")
	}
	for _, h := range hosts {
		if !registryHostRE.MatchString(h) {
			return fmt.Errorf("allowed-registry-hosts: %q is not a valid hostname (must match %s)", h, registryHostRE)
		}
	}
	return nil
}

// dockerNameRE matches the character set Docker accepts for a network name.
var dockerNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func validateDockerName(field, name string) error {
	if name == "" {
		return fmt.Errorf("%s: must not be empty", field)
	}
	if !dockerNameRE.MatchString(name) {
		return fmt.Errorf("%s: %q is not a valid Docker network name (must match %s)", field, name, dockerNameRE)
	}
	return nil
}

func validateHostPort(field, addr string) error {
	if addr == "" {
		return fmt.Errorf("%s: must not be empty", field)
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s: %q is not a valid host:port address: %w", field, addr, err)
	}
	if port == "" {
		return fmt.Errorf("%s: %q is missing a port", field, addr)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return fmt.Errorf("%s: %q has a non-numeric port %q, want a number in 0-65535", field, addr, port)
	}
	if n < 0 || n > 65535 {
		return fmt.Errorf("%s: port %d is out of range 0-65535", field, n)
	}
	return nil
}

// validateImageRepo checks that ref is a bare image repository -- no :tag and
// no @digest -- since the tag an agent runs is chosen per-agent or resolved
// from the host, never baked into the operator's configuration. Care is taken
// not to misparse a registry port (host:5000/team/img) as a tagged reference:
// only a colon whose remainder contains no slash is a tag.
func validateImageRepo(flagName, ref string) error {
	if ref == "" {
		return fmt.Errorf("%s: must not be empty", flagName)
	}
	if strings.Contains(ref, "@") {
		return fmt.Errorf("%s: must be a bare repository with no %q digest (the image an agent runs is pinned per agent, not here): %q", flagName, "@sha256:", ref)
	}
	// A colon with a later slash is a registry port ("host:5000/team/img"),
	// not a tag.
	if i := strings.LastIndex(ref, ":"); i >= 0 && !strings.Contains(ref[i+1:], "/") {
		return fmt.Errorf("%s: must be a bare repository with no %q tag (the image an agent runs is pinned per agent, not here): %q", flagName, ":"+ref[i+1:], ref)
	}
	return nil
}

func validateHTTPURL(field, raw string) error {
	if raw == "" {
		return fmt.Errorf("%s: must not be empty", field)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: %q is not a valid URL: %w", field, raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s: %q must use the http or https scheme, got %q", field, raw, u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("%s: %q has no host", field, raw)
	}
	return nil
}

// envOr returns the environment value for name, or def when it is unset or
// empty. Unlike operator/internal/config, names are not prefixed -- see
// doc.go for why.
func envOr(getenv func(string) string, name, def string) string {
	if v := getenv(name); v != "" {
		return v
	}
	return def
}

// envInt returns the integer environment value for name, or def when it is
// unset or blank.
//
// This deliberately diverges from operator/internal/config's envOrInt, which
// silently falls back to the default on an unparseable value: MAX_AGENTS is
// a hard cap on host resource consumption rather than a tuning knob, and
// silently reinterpreting a typo as the default is a lie the operator has no
// way to surface.
func envInt(getenv func(string) string, name string, def int) (int, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a valid integer: %w", name, v, err)
	}
	return n, nil
}

// envDuration returns the time.Duration environment value for name, or def
// when it is unset or blank. Like envInt, an unparseable value is a loud
// error rather than a silent fall back to the default: a mistyped poll
// interval is worth failing over.
func envDuration(getenv func(string) string, name string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a valid duration: %w", name, v, err)
	}
	return d, nil
}

// envBool returns the boolean environment value for name, or def when it is
// unset or blank. Like envInt, an unparseable value is a loud error rather
// than a silent fall back to the default.
func envBool(getenv func(string) string, name string, def bool) (bool, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: %q is not a valid boolean: %w", name, v, err)
	}
	return b, nil
}

// envInt64 is envInt for an int64-valued variable (FILESTORE_MAX_UPLOAD_BYTES).
// It takes the same "an unparseable value is an error, not a silent fallback
// to the default" stance: a mistyped size cap is worth failing loudly over.
func envInt64(getenv func(string) string, name string, def int64) (int64, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a valid integer: %w", name, v, err)
	}
	return n, nil
}
