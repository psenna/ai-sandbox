package config

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"
)

func emptyEnv(string) string { return "" }

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// requiredEnv is a representative minimal deployment: AGENT_TOKEN (the one
// value with no default) plus a GITHUB_REPO -- optional now, but the common
// case. Everything else is expected to default.
func requiredEnv() map[string]string {
	return map[string]string{
		"GITHUB_REPO": "psenna/ai-sandbox.git",
		"AGENT_TOKEN": "agent-token-1",
	}
}

// envWith returns requiredEnv overlaid with extra. A "" value removes the
// key, so a case can drop a variable.
func envWith(extra map[string]string) func(string) string {
	m := requiredEnv()
	for k, v := range extra {
		if v == "" {
			delete(m, k)
			continue
		}
		m[k] = v
	}
	return envFrom(m)
}

// TestLoad_DefaultsWithOnlyRequiredEnv pins every default. The literals are
// spelled out rather than referencing the package constants on purpose: a
// change to any default must break this test.
func TestLoad_DefaultsWithOnlyRequiredEnv(t *testing.T) {
	c, err := Load(nil, envFrom(requiredEnv()))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	// Checked separately so a mismatch is legible: both sides of the struct
	// comparison below render the token as [REDACTED].
	if got := c.AgentToken.Reveal(); got != "agent-token-1" {
		t.Fatalf("AgentToken = %q, want the value from the environment", got)
	}

	want := Config{
		MaxAgents:                 5,
		ListenAddr:                ":8080",
		StateDBPath:               "/var/lib/docker-operator/state.db",
		AgentImageClaudeCode:      "ghcr.io/psenna/ai-sandbox-agent",
		AgentImageOpenCode:        "ghcr.io/psenna/ai-sandbox-agent-opencode",
		AgentImageRefreshInterval: time.Hour,
		AgentImageRegistryURL:     "",
		AgentImageRegistryToken:   Secret(""),
		ProxynetName:              "docker-operator-proxynet",
		DbnetName:                 "docker-operator-dbnet",
		GithubRepo:                "psenna/ai-sandbox.git",
		AgentToken:                Secret("agent-token-1"),
		APIToken:                  Secret(""),
		GitProxyURL:               "http://git-proxy:8080",
		GitProxyBrokerURL:         "http://git-proxy:8090",
		DependaproxyURL:           "http://dependaproxy:8080/npm",
		DependaproxyPyPIURL:       "http://dependaproxy:8080/pypi",
		DependaproxyGoproxyURL:    "http://dependaproxy:8080/goproxy",
		DockerRuntime:             "sysbox-runc",
		AllowedRegistryHosts:      defaultAllowedRegistryHosts,
		DefaultBackend:            "ollama",
		OllamaURL:                 "http://ollama:11434",
		AnthropicAuthToken:        Secret("ollama"),
		AnthropicAPIKey:           Secret(""),
		AgentModel:                "glm-5.3:cloud",
		AgentFastModel:            "deepseek-v4.1-flash:cloud",
		DependaproxyContainer:     "docker-operator-dependaproxy",
		DefaultAutoMode:           true,
		FilestoreDir:              "/var/lib/docker-operator/filestore",
		FilestoreVolume:           "docker-operator-filestore",
		FilestoreMaxUploadBytes:   104857600,
	}
	if c != want {
		t.Fatalf("Load defaults = %+v, want %+v", c, want)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate() on defaults: %v", err)
	}
}

// fieldCases enumerates every configurable field exactly once, so the three
// precedence tests below cover every env and flag override path in the
// package. Adding a field to Config without adding it here leaves an
// override path untested.
var fieldCases = []struct {
	name      string
	env       string
	flag      string
	envValue  string
	flagValue string
	get       func(Config) string
}{
	{"MaxAgents", "MAX_AGENTS", "max-agents", "7", "9",
		func(c Config) string { return strconv.Itoa(c.MaxAgents) }},
	{"ListenAddr", "LISTEN_ADDR", "listen-addr", "127.0.0.1:9000", "127.0.0.1:9100",
		func(c Config) string { return c.ListenAddr }},
	{"StateDBPath", "STATE_DB_PATH", "state-db-path", "/env/state.db", "/flag/state.db",
		func(c Config) string { return c.StateDBPath }},
	{"AgentImageClaudeCode", "AGENT_IMAGE_CLAUDECODE", "agent-image-claudecode", "example.com/env", "example.com/flag",
		func(c Config) string { return c.AgentImageClaudeCode }},
	{"AgentImageOpenCode", "AGENT_IMAGE_OPENCODE", "agent-image-opencode", "example.com/env-oc", "example.com/flag-oc",
		func(c Config) string { return c.AgentImageOpenCode }},
	{"AgentImageRefreshInterval", "AGENT_IMAGE_REFRESH_INTERVAL", "agent-image-refresh-interval", "2h0m0s", "3h0m0s",
		func(c Config) string { return c.AgentImageRefreshInterval.String() }},
	{"AgentImageRegistryURL", "AGENT_IMAGE_REGISTRY_URL", "agent-image-registry-url", "http://env-registry:1", "http://flag-registry:1",
		func(c Config) string { return c.AgentImageRegistryURL }},
	{"AgentImageRegistryToken", "AGENT_IMAGE_REGISTRY_TOKEN", "agent-image-registry-token", "env-reg-token", "flag-reg-token",
		func(c Config) string { return c.AgentImageRegistryToken.Reveal() }},
	{"ProxynetName", "PROXYNET_NAME", "proxynet-name", "env-proxynet", "flag-proxynet",
		func(c Config) string { return c.ProxynetName }},
	{"DbnetName", "DBNET_NAME", "dbnet-name", "env-dbnet", "flag-dbnet",
		func(c Config) string { return c.DbnetName }},
	{"GithubRepo", "GITHUB_REPO", "github-repo", "env/repo.git", "flag/repo.git",
		func(c Config) string { return c.GithubRepo }},
	{"AgentToken", "AGENT_TOKEN", "agent-token", "env-bearer", "flag-bearer",
		func(c Config) string { return c.AgentToken.Reveal() }},
	{"APIToken", "OPERATOR_API_TOKEN", "api-token", "env-api-token", "flag-api-token",
		func(c Config) string { return c.APIToken.Reveal() }},
	{"GitProxyURL", "GIT_PROXY_URL", "git-proxy-url", "http://env-proxy:1", "http://flag-proxy:1",
		func(c Config) string { return c.GitProxyURL }},
	{"GitProxyBrokerURL", "GIT_PROXY_BROKER_URL", "git-proxy-broker-url", "http://env-broker:1", "http://flag-broker:1",
		func(c Config) string { return c.GitProxyBrokerURL }},
	{"DependaproxyURL", "DEPENDAPROXY_URL", "dependaproxy-url", "http://env-dp:1/npm", "http://flag-dp:1/npm",
		func(c Config) string { return c.DependaproxyURL }},
	{"DependaproxyPyPIURL", "DEPENDAPROXY_PYPI_URL", "dependaproxy-pypi-url", "http://env-dp:1/pypi", "http://flag-dp:1/pypi",
		func(c Config) string { return c.DependaproxyPyPIURL }},
	{"DependaproxyGoproxyURL", "DEPENDAPROXY_GOPROXY_URL", "dependaproxy-goproxy-url", "http://env-dp:1/goproxy", "http://flag-dp:1/goproxy",
		func(c Config) string { return c.DependaproxyGoproxyURL }},
	{"DockerRuntime", "DOCKER_RUNTIME", "docker-runtime", "env-runc", "flag-runc",
		func(c Config) string { return c.DockerRuntime }},
	{"AllowedRegistryHosts", "AGENT_ALLOWED_REGISTRY_HOSTS", "allowed-registry-hosts", "env-registry.example.com", "flag-registry.example.com",
		func(c Config) string { return c.AllowedRegistryHosts }},
	{"DefaultBackend", "DEFAULT_AGENT_BACKEND", "default-backend", "anthropic", "ollama",
		func(c Config) string { return c.DefaultBackend }},
	{"OllamaURL", "OLLAMA_URL", "ollama-url", "http://env-ollama:11434", "http://flag-ollama:11434",
		func(c Config) string { return c.OllamaURL }},
	{"AnthropicAuthToken", "ANTHROPIC_AUTH_TOKEN", "anthropic-auth-token", "env-auth", "flag-auth",
		func(c Config) string { return c.AnthropicAuthToken.Reveal() }},
	{"AnthropicAPIKey", "ANTHROPIC_API_KEY", "anthropic-api-key", "env-key", "flag-key",
		func(c Config) string { return c.AnthropicAPIKey.Reveal() }},
	{"AgentModel", "AGENT_MODEL", "agent-model", "env-model", "flag-model",
		func(c Config) string { return c.AgentModel }},
	{"AgentFastModel", "AGENT_FAST_MODEL", "agent-fast-model", "env-fast-model", "flag-fast-model",
		func(c Config) string { return c.AgentFastModel }},
	{"AutoCompactThreshold", "AGENT_AUTO_COMPACT_THRESHOLD", "auto-compact-threshold", "85", "90",
		func(c Config) string { return c.AutoCompactThreshold }},
	{"MaxContextTokens", "AGENT_MAX_CONTEXT_TOKENS", "max-context-tokens", "150000", "200000",
		func(c Config) string { return c.MaxContextTokens }},
	{"DependaproxyContainer", "DEPENDAPROXY_CONTAINER", "dependaproxy-container", "env-dependaproxy", "flag-dependaproxy",
		func(c Config) string { return c.DependaproxyContainer }},
	{"DefaultAutoMode", "AGENT_AUTO_MODE", "auto-mode", "false", "true",
		func(c Config) string { return strconv.FormatBool(c.DefaultAutoMode) }},
	{"FilestoreDir", "FILESTORE_DIR", "filestore-dir", "/env/filestore", "/flag/filestore",
		func(c Config) string { return c.FilestoreDir }},
	{"FilestoreVolume", "FILESTORE_VOLUME", "filestore-volume", "env-filestore-vol", "flag-filestore-vol",
		func(c Config) string { return c.FilestoreVolume }},
	{"FilestoreMaxUploadBytes", "FILESTORE_MAX_UPLOAD_BYTES", "filestore-max-upload-bytes", "1048576", "2097152",
		func(c Config) string { return strconv.FormatInt(c.FilestoreMaxUploadBytes, 10) }},
}

func TestLoad_EnvOverride(t *testing.T) {
	for _, tc := range fieldCases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(nil, envWith(map[string]string{tc.env: tc.envValue}))
			if err != nil {
				t.Fatalf("Load returned error: %v", err)
			}
			if got := tc.get(c); got != tc.envValue {
				t.Errorf("%s = %q, want %q from %s", tc.name, got, tc.envValue, tc.env)
			}
			if err := c.Validate(); err != nil {
				t.Errorf("Validate() after %s override: unexpected error: %v", tc.env, err)
			}
		})
	}
}

func TestLoad_FlagBeatsEnv(t *testing.T) {
	for _, tc := range fieldCases {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"--" + tc.flag + "=" + tc.flagValue}
			c, err := Load(args, envWith(map[string]string{tc.env: tc.envValue}))
			if err != nil {
				t.Fatalf("Load returned error: %v", err)
			}
			if got := tc.get(c); got != tc.flagValue {
				t.Errorf("%s = %q, want %q (flag must beat env)", tc.name, got, tc.flagValue)
			}
		})
	}
}

func TestLoad_MaxAgentsEnvParsing(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		want    int
		wantErr bool
	}{
		{"valid", "12", 12, false},
		{"surrounding whitespace tolerated", "  12  ", 12, false},
		{"blank falls back to default", "   ", 5, false},
		{"negative parses, rejected by Validate", "-3", -3, false},
		{"not a number", "twenty", 0, true},
		{"float", "5.5", 0, true},
		{"trailing junk", "5x", 0, true},
		{"overflows int64", "99999999999999999999999", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(nil, envWith(map[string]string{"MAX_AGENTS": tc.value}))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Load with MAX_AGENTS=%q: expected error, got nil", tc.value)
				}
				if !strings.Contains(err.Error(), "MAX_AGENTS") {
					t.Errorf("Load error = %v, want it to name MAX_AGENTS", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load with MAX_AGENTS=%q: unexpected error: %v", tc.value, err)
			}
			if c.MaxAgents != tc.want {
				t.Errorf("MaxAgents = %d, want %d", c.MaxAgents, tc.want)
			}
		})
	}
}

func TestLoad_AgentImageRefreshIntervalEnvParsing(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		want    time.Duration
		wantErr bool
	}{
		{"hours", "2h", 2 * time.Hour, false},
		{"seconds", "90s", 90 * time.Second, false},
		{"blank falls back to the 1h default", "", time.Hour, false},
		{"nonsense", "nonsense", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(nil, envWith(map[string]string{"AGENT_IMAGE_REFRESH_INTERVAL": tc.value}))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Load with AGENT_IMAGE_REFRESH_INTERVAL=%q: expected error, got nil", tc.value)
				}
				if !strings.Contains(err.Error(), "AGENT_IMAGE_REFRESH_INTERVAL") {
					t.Errorf("Load error = %v, want it to name AGENT_IMAGE_REFRESH_INTERVAL", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load with AGENT_IMAGE_REFRESH_INTERVAL=%q: unexpected error: %v", tc.value, err)
			}
			if c.AgentImageRefreshInterval != tc.want {
				t.Errorf("AgentImageRefreshInterval = %s, want %s", c.AgentImageRefreshInterval, tc.want)
			}
		})
	}
}

func TestLoad_AutoModeEnvParsing(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		want    bool
		wantErr bool
	}{
		{"true", "true", true, false},
		{"false", "false", false, false},
		{"blank falls back to the true default", "", true, false},
		{"nonsense", "nonsense", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(nil, envWith(map[string]string{"AGENT_AUTO_MODE": tc.value}))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Load with AGENT_AUTO_MODE=%q: expected error, got nil", tc.value)
				}
				if !strings.Contains(err.Error(), "AGENT_AUTO_MODE") {
					t.Errorf("Load error = %v, want it to name AGENT_AUTO_MODE", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load with AGENT_AUTO_MODE=%q: unexpected error: %v", tc.value, err)
			}
			if c.DefaultAutoMode != tc.want {
				t.Errorf("DefaultAutoMode = %v, want %v", c.DefaultAutoMode, tc.want)
			}
		})
	}
}

func TestEnvBool(t *testing.T) {
	get := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	if b, err := envBool(get(nil), "X", true); err != nil || b != true {
		t.Errorf("envBool(unset) = (%v, %v), want (true, nil)", b, err)
	}
	if b, err := envBool(get(map[string]string{"X": "  "}), "X", true); err != nil || b != true {
		t.Errorf("envBool(blank) = (%v, %v), want (true, nil)", b, err)
	}
	if b, err := envBool(get(map[string]string{"X": "false"}), "X", true); err != nil || b != false {
		t.Errorf("envBool(false) = (%v, %v), want (false, nil)", b, err)
	}
	if _, err := envBool(get(map[string]string{"X": "garbage"}), "X", true); err == nil || !strings.Contains(err.Error(), "X") {
		t.Errorf("envBool(garbage) err = %v, want one naming X", err)
	}
}

func TestEnvDuration(t *testing.T) {
	get := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	if d, err := envDuration(get(nil), "X", 5*time.Minute); err != nil || d != 5*time.Minute {
		t.Errorf("envDuration(unset) = (%s, %v), want (5m0s, nil)", d, err)
	}
	if d, err := envDuration(get(map[string]string{"X": "  "}), "X", 5*time.Minute); err != nil || d != 5*time.Minute {
		t.Errorf("envDuration(blank) = (%s, %v), want (5m0s, nil)", d, err)
	}
	if d, err := envDuration(get(map[string]string{"X": "45s"}), "X", 5*time.Minute); err != nil || d != 45*time.Second {
		t.Errorf("envDuration(45s) = (%s, %v), want (45s, nil)", d, err)
	}
	if _, err := envDuration(get(map[string]string{"X": "later"}), "X", 5*time.Minute); err == nil || !strings.Contains(err.Error(), "X") {
		t.Errorf("envDuration(garbage) err = %v, want one naming X", err)
	}
}

func TestValidate_AgentImageFields(t *testing.T) {
	base, err := Load(nil, envFrom(requiredEnv()))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	neg := base
	neg.AgentImageRefreshInterval = -time.Second
	if err := neg.Validate(); err == nil || !strings.Contains(err.Error(), "agent-image-refresh-interval") {
		t.Errorf("Validate(negative interval) = %v, want an error naming agent-image-refresh-interval", err)
	}

	badURL := base
	badURL.AgentImageRegistryURL = "not-a-url"
	if err := badURL.Validate(); err == nil || !strings.Contains(err.Error(), "agent-image-registry-url") {
		t.Errorf("Validate(bad registry URL) = %v, want an error naming agent-image-registry-url", err)
	}

	okURL := base
	okURL.AgentImageRegistryURL = "https://ghcr.io"
	if err := okURL.Validate(); err != nil {
		t.Errorf("Validate(valid registry URL) = %v, want nil", err)
	}
}

// TestValidate_AgentImageMustBeBareRepo covers both agent-image flags: empty
// is rejected (already covered by TestValidate_Errors, repeated here for
// completeness), a bare repository is accepted, a :tag or @digest suffix is
// rejected with a message naming the flag, and a registry-port repository
// (host:5000/team/img) is accepted -- it must not be misdetected as tagged.
func TestValidate_AgentImageMustBeBareRepo(t *testing.T) {
	cases := []struct {
		name    string
		flag    string
		value   string
		wantErr bool
	}{
		{"empty", "agent-image-claudecode", "", true},
		{"bare repo", "agent-image-claudecode", "ghcr.io/psenna/ai-sandbox-agent", false},
		{"latest tag", "agent-image-claudecode", "ghcr.io/psenna/ai-sandbox-agent:latest", true},
		{"digest", "agent-image-claudecode", "ghcr.io/psenna/ai-sandbox-agent@sha256:" + hex64, true},
		{"registry port", "agent-image-claudecode", "localhost:5000/team/img", false},

		{"empty (opencode)", "agent-image-opencode", "", true},
		{"bare repo (opencode)", "agent-image-opencode", "ghcr.io/psenna/ai-sandbox-agent-opencode", false},
		{"latest tag (opencode)", "agent-image-opencode", "ghcr.io/psenna/ai-sandbox-agent-opencode:latest", true},
		{"digest (opencode)", "agent-image-opencode", "ghcr.io/psenna/ai-sandbox-agent-opencode@sha256:" + hex64, true},
		{"registry port (opencode)", "agent-image-opencode", "localhost:5000/team/img-oc", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load([]string{"--" + tc.flag + "=" + tc.value}, envFrom(requiredEnv()))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			err = c.Validate()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Validate() with %s=%q = nil, want an error", tc.flag, tc.value)
				}
				if !strings.Contains(err.Error(), tc.flag) {
					t.Errorf("Validate() error = %v, want it to name %q", err, tc.flag)
				}
				return
			}
			if err != nil {
				t.Errorf("Validate() with %s=%q = %v, want nil", tc.flag, tc.value, err)
			}
		})
	}
}

const hex64 = "0000000000000000000000000000000000000000000000000000000000000000"

func TestNormalizeHarness(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", HarnessClaudeCode},
		{"claude-code", HarnessClaudeCode},
		{"bogus", HarnessClaudeCode},
		{"opencode", HarnessOpenCode},
	}
	for _, tc := range cases {
		if got := NormalizeHarness(tc.in); got != tc.want {
			t.Errorf("NormalizeHarness(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHarnesses(t *testing.T) {
	got := Harnesses()
	want := []string{HarnessClaudeCode, HarnessOpenCode}
	if len(got) != len(want) {
		t.Fatalf("Harnesses() = %v, want %v", got, want)
	}
	for i, h := range got {
		if h != want[i] {
			t.Errorf("Harnesses()[%d] = %q, want %q", i, h, want[i])
		}
		if !ValidHarness(h) {
			t.Errorf("Harnesses()[%d] = %q, want it to pass ValidHarness", i, h)
		}
	}
}

func TestConfigAgentImageFor(t *testing.T) {
	c := Config{AgentImageClaudeCode: "a", AgentImageOpenCode: "b"}
	if got := c.AgentImageFor("opencode"); got != "b" {
		t.Errorf(`AgentImageFor("opencode") = %q, want "b"`, got)
	}
	if got := c.AgentImageFor("claude-code"); got != "a" {
		t.Errorf(`AgentImageFor("claude-code") = %q, want "a"`, got)
	}
	if got := c.AgentImageFor(""); got != "a" {
		t.Errorf(`AgentImageFor("") = %q, want "a"`, got)
	}
}

func TestLoad_FilestoreMaxUploadEnvParsing(t *testing.T) {
	if _, err := Load(nil, envWith(map[string]string{"FILESTORE_MAX_UPLOAD_BYTES": "abc"})); err == nil {
		t.Fatal("Load with FILESTORE_MAX_UPLOAD_BYTES=abc: expected error, got nil")
	} else if !strings.Contains(err.Error(), "FILESTORE_MAX_UPLOAD_BYTES") {
		t.Errorf("Load error = %v, want it to name FILESTORE_MAX_UPLOAD_BYTES", err)
	}
}

func TestFilestoreEnabled(t *testing.T) {
	enabled, err := Load(nil, envFrom(requiredEnv()))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !enabled.FilestoreEnabled() {
		t.Errorf("FilestoreEnabled() = false with the default FILESTORE_DIR, want true")
	}
	disabled, err := Load([]string{"--filestore-dir="}, envFrom(requiredEnv()))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if disabled.FilestoreEnabled() {
		t.Errorf("FilestoreEnabled() = true with an empty FILESTORE_DIR, want false")
	}
}

func TestValidate_Filestore(t *testing.T) {
	// Rejected when enabled.
	bad := []struct {
		name string
		args []string
		want string
	}{
		{"relative dir", []string{"--filestore-dir=relative/store"}, "filestore-dir"},
		{"invalid volume name", []string{"--filestore-volume=-bad"}, "filestore-volume"},
		{"max upload zero", []string{"--filestore-max-upload-bytes=0"}, "filestore-max-upload-bytes"},
		{"max upload negative", []string{"--filestore-max-upload-bytes=-1"}, "filestore-max-upload-bytes"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(tc.args, envFrom(requiredEnv()))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if err := c.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want an error mentioning %q", err, tc.want)
			}
		})
	}

	// All of the above pass once the file store is disabled (FilestoreDir "").
	// The trailing --filestore-dir= wins over any --filestore-dir in tc.args.
	for _, tc := range bad {
		t.Run(tc.name+" ignored when disabled", func(t *testing.T) {
			args := append(append([]string{}, tc.args...), "--filestore-dir=")
			c, err := Load(args, envFrom(requiredEnv()))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if err := c.Validate(); err != nil {
				t.Errorf("Validate() with the file store disabled = %v, want nil", err)
			}
		})
	}
}

// TestValidate_Errors covers every failure branch in Validate. Each case
// asserts a non-nil error naming the offending flag -- never a panic, and
// never a bare "invalid config".
func TestValidate_Errors(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string // overlaid on requiredEnv; "" deletes the key
		args []string
		want string // substring the error must contain
	}{
		{name: "GITHUB_REPO is a full URL", env: map[string]string{"GITHUB_REPO": "https://github.com/psenna/ai-sandbox"}, want: "github-repo"},
		{name: "GITHUB_REPO has no owner", args: []string{"--github-repo=ai-sandbox.git"}, want: "github-repo"},
		{name: "GITHUB_REPO has a nested path", args: []string{"--github-repo=psenna/ai-sandbox/tree/main"}, want: "github-repo"},
		{name: "AGENT_TOKEN missing", env: map[string]string{"AGENT_TOKEN": ""}, want: "agent-token"},
		{name: "AGENT_TOKEN empty via flag", args: []string{"--agent-token="}, want: "agent-token"},

		{name: "max-agents zero", args: []string{"--max-agents=0"}, want: "max-agents"},
		{name: "max-agents negative", args: []string{"--max-agents=-3"}, want: "max-agents"},

		{name: "listen-addr empty", args: []string{"--listen-addr="}, want: "listen-addr"},
		{name: "listen-addr missing port", args: []string{"--listen-addr=8080"}, want: "listen-addr"},
		{name: "listen-addr blank port", args: []string{"--listen-addr=localhost:"}, want: "listen-addr"},
		{name: "listen-addr named port", args: []string{"--listen-addr=localhost:http"}, want: "listen-addr"},
		{name: "listen-addr port out of range", args: []string{"--listen-addr=:70000"}, want: "listen-addr"},

		{name: "state-db-path empty", args: []string{"--state-db-path="}, want: "state-db-path"},
		{name: "state-db-path is a directory", args: []string{"--state-db-path=/var/lib/docker-operator/"}, want: "state-db-path"},

		{name: "agent-image-claudecode empty", args: []string{"--agent-image-claudecode="}, want: "agent-image-claudecode"},
		{name: "agent-image-opencode empty", args: []string{"--agent-image-opencode="}, want: "agent-image-opencode"},
		{name: "docker-runtime empty", args: []string{"--docker-runtime="}, want: "docker-runtime"},

		{name: "allowed-registry-hosts empty", args: []string{"--allowed-registry-hosts="}, want: "allowed-registry-hosts"},
		{name: "allowed-registry-hosts blank", args: []string{"--allowed-registry-hosts=   "}, want: "allowed-registry-hosts"},
		{name: "allowed-registry-hosts has a scheme", args: []string{"--allowed-registry-hosts=https://docker.io"}, want: "allowed-registry-hosts"},
		{name: "allowed-registry-hosts has a path", args: []string{"--allowed-registry-hosts=docker.io/library"}, want: "allowed-registry-hosts"},
		{name: "allowed-registry-hosts has a port", args: []string{"--allowed-registry-hosts=docker.io:443"}, want: "allowed-registry-hosts"},
		{name: "allowed-registry-hosts one bad entry among good ones", args: []string{"--allowed-registry-hosts=docker.io not a host ghcr.io"}, want: "allowed-registry-hosts"},

		{name: "default-backend empty", args: []string{"--default-backend="}, want: "default-backend"},
		{name: "default-backend unknown", args: []string{"--default-backend=vertex"}, want: "default-backend"},

		{name: "proxynet-name empty", args: []string{"--proxynet-name="}, want: "proxynet-name"},
		{name: "proxynet-name has a space", args: []string{"--proxynet-name=bad name"}, want: "proxynet-name"},
		{name: "proxynet-name has a slash", args: []string{"--proxynet-name=a/b"}, want: "proxynet-name"},
		{name: "dbnet-name empty", args: []string{"--dbnet-name="}, want: "dbnet-name"},
		{name: "dbnet-name leading dash", args: []string{"--dbnet-name=-leading"}, want: "dbnet-name"},
		{name: "network names identical", args: []string{"--proxynet-name=shared", "--dbnet-name=shared"}, want: "must differ"},

		{name: "git-proxy-url empty", args: []string{"--git-proxy-url="}, want: "git-proxy-url"},
		{name: "git-proxy-url no scheme", args: []string{"--git-proxy-url=//git-proxy:8080"}, want: "git-proxy-url"},
		{name: "git-proxy-url wrong scheme", args: []string{"--git-proxy-url=ftp://git-proxy:8080"}, want: "git-proxy-url"},
		{name: "git-proxy-url no host", args: []string{"--git-proxy-url=http://"}, want: "git-proxy-url"},
		{name: "git-proxy-url unparseable", args: []string{"--git-proxy-url=http://[::1"}, want: "git-proxy-url"},
		{name: "git-proxy-broker-url empty", args: []string{"--git-proxy-broker-url="}, want: "git-proxy-broker-url"},
		{name: "dependaproxy-url wrong scheme", args: []string{"--dependaproxy-url=ftp://dependaproxy:8080/npm"}, want: "dependaproxy-url"},
		{name: "dependaproxy-pypi-url empty", args: []string{"--dependaproxy-pypi-url="}, want: "dependaproxy-pypi-url"},
		{name: "dependaproxy-goproxy-url no host", args: []string{"--dependaproxy-goproxy-url=http://"}, want: "dependaproxy-goproxy-url"},

		{name: "ollama-url wrong scheme", args: []string{"--ollama-url=ftp://ollama:11434"}, want: "ollama-url"},
		{name: "ollama-url no host", args: []string{"--ollama-url=http://"}, want: "ollama-url"},
		{name: "agent-model empty while ollama-url is set", args: []string{"--agent-model="}, want: "agent-model"},
		{name: "agent-fast-model empty while ollama-url is set", args: []string{"--agent-fast-model="}, want: "agent-fast-model"},
		{name: "dependaproxy-container empty", args: []string{"--dependaproxy-container="}, want: "dependaproxy-container"},

		{name: "auto-compact-threshold below the range", args: []string{"--auto-compact-threshold=49"}, want: "auto-compact-threshold"},
		{name: "auto-compact-threshold above the range", args: []string{"--auto-compact-threshold=101"}, want: "auto-compact-threshold"},
		{name: "auto-compact-threshold not an integer", args: []string{"--auto-compact-threshold=abc"}, want: "auto-compact-threshold"},
		{name: "auto-compact-threshold fractional", args: []string{"--auto-compact-threshold=85.5"}, want: "auto-compact-threshold"},
		{name: "auto-compact-threshold negative", args: []string{"--auto-compact-threshold=-20"}, want: "auto-compact-threshold"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(tc.args, envWith(tc.env))
			if err != nil {
				t.Fatalf("Load returned error: %v", err)
			}
			err = c.Validate()
			if err == nil {
				t.Fatalf("Validate() = nil, want an error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Validate() error = %v, want it to mention %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "agent-token-1") {
				t.Errorf("Validate() error leaked the agent token: %v", err)
			}
		})
	}
}

func TestValidate_AcceptsBoundaryValues(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"max-agents at the lower bound", []string{"--max-agents=1"}},
		{"listen-addr with port 0", []string{"--listen-addr=:0"}},
		{"listen-addr with the maximum port", []string{"--listen-addr=:65535"}},
		{"listen-addr with an IPv6 host", []string{"--listen-addr=[::1]:8080"}},
		{"listen-addr with a bare colon port", []string{"--listen-addr=:8080"}},
		{"https service URL", []string{"--git-proxy-url=https://git-proxy.internal"}},
		{"relative state db path", []string{"--state-db-path=state.db"}},
		{"network name with dots and underscores", []string{"--proxynet-name=a.b_c-1"}},
		{"empty ollama-url is the escape hatch, even with agent-model/agent-fast-model empty too",
			[]string{"--ollama-url=", "--agent-model=", "--agent-fast-model="}},
		{"https ollama-url", []string{"--ollama-url=https://ollama.internal:11434"}},
		{"default-backend anthropic", []string{"--default-backend=anthropic"}},
		{"default-backend ollama", []string{"--default-backend=ollama"}},
		{"empty github-repo is allowed -- the agent boots as a bare terminal", []string{"--github-repo="}},
		{"github-repo without a .git suffix", []string{"--github-repo=psenna/ai-sandbox"}},
		{"auto-compact-threshold at the lower bound", []string{"--auto-compact-threshold=50"}},
		{"auto-compact-threshold at the upper bound", []string{"--auto-compact-threshold=100"}},
		{"empty auto-compact-threshold omits the variable, even out-of-range values aside", []string{"--auto-compact-threshold="}},
		{"max-context-tokens set", []string{"--max-context-tokens=200000"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(tc.args, envFrom(requiredEnv()))
			if err != nil {
				t.Fatalf("Load returned error: %v", err)
			}
			if err := c.Validate(); err != nil {
				t.Errorf("Validate() with %v: unexpected error: %v", tc.args, err)
			}
		})
	}
}

func TestValidGithubRepo(t *testing.T) {
	valid := []string{
		"psenna/ai-sandbox.git", "psenna/ai-sandbox", "a/b",
		"my-org/my_repo.v2", "Owner123/repo-name",
	}
	for _, s := range valid {
		if !ValidGithubRepo(s) {
			t.Errorf("ValidGithubRepo(%q) = false, want true", s)
		}
	}
	invalid := []string{
		"", "no-slash", "psenna/ai-sandbox/tree/main",
		"https://github.com/psenna/ai-sandbox", "git@github.com:psenna/ai-sandbox.git",
		"psenna /ai-sandbox", "/leading", "trailing/", "owner/re po",
	}
	for _, s := range invalid {
		if ValidGithubRepo(s) {
			t.Errorf("ValidGithubRepo(%q) = true, want false", s)
		}
	}
}

func TestValidOllamaURL(t *testing.T) {
	valid := []string{
		"http://ollama:11434", "https://gpu-box.internal:11434",
		"http://127.0.0.1:11434/v1", "https://ollama.example.com",
	}
	for _, s := range valid {
		if !ValidOllamaURL(s) {
			t.Errorf("ValidOllamaURL(%q) = false, want true", s)
		}
	}
	invalid := []string{
		"", "ollama:11434", "gpu-box.internal", "ftp://ollama:11434",
		"://ollama", "http://", " ",
	}
	for _, s := range invalid {
		if ValidOllamaURL(s) {
			t.Errorf("ValidOllamaURL(%q) = true, want false", s)
		}
	}
}

func TestValidAutoMode(t *testing.T) {
	valid := []string{"", AutoModeOn, AutoModeOff}
	for _, s := range valid {
		if !ValidAutoMode(s) {
			t.Errorf("ValidAutoMode(%q) = false, want true", s)
		}
	}
	invalid := []string{"On", "OFF", "true", "false", "1", "0", " "}
	for _, s := range invalid {
		if ValidAutoMode(s) {
			t.Errorf("ValidAutoMode(%q) = true, want false", s)
		}
	}
}

func TestValidHarness(t *testing.T) {
	valid := []string{HarnessClaudeCode, HarnessOpenCode}
	for _, s := range valid {
		if !ValidHarness(s) {
			t.Errorf("ValidHarness(%q) = false, want true", s)
		}
	}
	invalid := []string{"", "claude", "Claude-Code", "opencode ", "OPENCODE", "claude_code"}
	for _, s := range invalid {
		if ValidHarness(s) {
			t.Errorf("ValidHarness(%q) = true, want false", s)
		}
	}
}

func TestHarnessSupportsBackend(t *testing.T) {
	tests := []struct {
		harness, backend string
		want             bool
	}{
		{HarnessClaudeCode, BackendOllama, true},
		{HarnessClaudeCode, BackendAnthropic, true},
		{HarnessOpenCode, BackendOllama, true},
		{HarnessOpenCode, BackendAnthropic, false},
	}
	for _, tt := range tests {
		if got := HarnessSupportsBackend(tt.harness, tt.backend); got != tt.want {
			t.Errorf("HarnessSupportsBackend(%q, %q) = %v, want %v", tt.harness, tt.backend, got, tt.want)
		}
	}
}

func TestAutoModeString(t *testing.T) {
	if got := AutoModeString(true); got != AutoModeOn {
		t.Errorf("AutoModeString(true) = %q, want %q", got, AutoModeOn)
	}
	if got := AutoModeString(false); got != AutoModeOff {
		t.Errorf("AutoModeString(false) = %q, want %q", got, AutoModeOff)
	}
}

// TestLoadValidate_NeverPanics is the acceptance criterion's "clear error,
// not a panic" stated directly: every variable gets every hostile value, and
// the only acceptable outcomes are a Config or an error.
func TestLoadValidate_NeverPanics(t *testing.T) {
	hostile := []string{
		"", " ", "\t", "\n", "\x00", "-1", "0", "!!!", "://", "%%%%",
		"http://[::1", ":", "::::", "abc", strings.Repeat("a", 4096),
	}
	names := []string{
		"MAX_AGENTS", "LISTEN_ADDR", "STATE_DB_PATH", "AGENT_IMAGE_CLAUDECODE", "AGENT_IMAGE_OPENCODE",
		"PROXYNET_NAME", "DBNET_NAME", "GITHUB_REPO", "AGENT_TOKEN",
		"OPERATOR_API_TOKEN",
		"GIT_PROXY_URL", "GIT_PROXY_BROKER_URL", "DEPENDAPROXY_URL",
		"DEPENDAPROXY_PYPI_URL", "DEPENDAPROXY_GOPROXY_URL", "DOCKER_RUNTIME",
		"OLLAMA_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY",
		"AGENT_MODEL", "AGENT_FAST_MODEL", "DEPENDAPROXY_CONTAINER",
		"AGENT_AUTO_MODE",
	}

	for _, name := range names {
		for _, v := range hostile {
			t.Run(name+"="+strconv.Quote(v), func(t *testing.T) {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("Load/Validate panicked with %s=%q: %v", name, v, r)
					}
				}()
				m := requiredEnv()
				m[name] = v
				c, err := Load(nil, envFrom(m))
				if err != nil {
					return // an error is a correct outcome; a panic is not
				}
				if err := c.Validate(); err != nil {
					return
				}
			})
		}
	}
}

func TestLoad_UnknownFlagErrors(t *testing.T) {
	if _, err := Load([]string{"--does-not-exist=1"}, emptyEnv); err == nil {
		t.Fatal("Load with an unknown flag: expected error, got nil")
	}
}

// TestLoad_HelpIsReportedAsErrHelp keeps `docker-operator -h` distinguishable
// from a real failure, so cmd/docker-operator can exit 0 for it.
func TestLoad_HelpIsReportedAsErrHelp(t *testing.T) {
	_, err := Load([]string{"-h"}, emptyEnv)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("Load(-h) error = %v, want it to wrap flag.ErrHelp", err)
	}
}

// TestAgentToken_NeverLeaksThroughStringification mirrors
// operator/internal/storage's credentials_test.go: every rendering path a
// log line or an error message could plausibly take must redact. Both Secret
// fields loaded from the environment (AgentToken and APIToken) are exercised.
func TestAgentToken_NeverLeaksThroughStringification(t *testing.T) {
	sentinel := "correct-horse-battery-staple"
	apiSentinel := "hunter2-operator-api-sentinel"

	c, err := Load(nil, envWith(map[string]string{"AGENT_TOKEN": sentinel, "OPERATOR_API_TOKEN": apiSentinel}))
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if got := c.AgentToken.Reveal(); got != sentinel {
		t.Fatalf("Reveal() = %q, want the real value %q", got, sentinel)
	}
	if got := c.APIToken.Reveal(); got != apiSentinel {
		t.Fatalf("APIToken.Reveal() = %q, want the real value %q", got, apiSentinel)
	}

	jsonSecret, err := json.Marshal(c.AgentToken)
	if err != nil {
		t.Fatalf("json.Marshal(Secret): %v", err)
	}
	// G117 flags a *-Token/-Key struct field being marshaled; here that is the
	// property under test -- config.Secret.MarshalJSON redacts, and the
	// assertions below prove neither sentinel survives.
	jsonConfig, err := json.Marshal(c) //nolint:gosec // G117: Secret.MarshalJSON redacts every credential field; this test verifies it
	if err != nil {
		t.Fatalf("json.Marshal(Config): %v", err)
	}
	text, err := c.AgentToken.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText: %v", err)
	}

	var logged strings.Builder
	slog.New(slog.NewTextHandler(&logged, nil)).Info("resolved configuration", "agentToken", c.AgentToken, "config", c)

	renderings := map[string]string{
		"%v on Config":     fmt.Sprintf("%v", c),
		"%+v on Config":    fmt.Sprintf("%+v", c),
		"%#v on Config":    fmt.Sprintf("%#v", c),
		"%v on Secret":     fmt.Sprintf("%v", c.AgentToken),
		"%s on Secret":     fmt.Sprintf("%s", c.AgentToken), //nolint:staticcheck // S1025: deliberately exercising the %s verb (fmt.Sprintf, not Secret.String) to prove this specific stringification path is also redacted
		"%q on Secret":     fmt.Sprintf("%q", c.AgentToken),
		"%#v on Secret":    fmt.Sprintf("%#v", c.AgentToken),
		"String()":         c.AgentToken.String(),
		"GoString()":       c.AgentToken.GoString(),
		"MarshalText":      string(text),
		"json on Secret":   string(jsonSecret),
		"json on Config":   string(jsonConfig),
		"slog TextHandler": logged.String(),
	}
	for path, out := range renderings {
		if strings.Contains(out, sentinel) {
			t.Errorf("%s leaked the agent token: %s", path, out)
		}
		if strings.Contains(out, apiSentinel) {
			t.Errorf("%s leaked the operator API token: %s", path, out)
		}
		if !strings.Contains(out, redacted) {
			t.Errorf("%s = %s, want it to contain %s", path, out, redacted)
		}
	}
}

func TestSecret_IsZero(t *testing.T) {
	if !Secret("").IsZero() {
		t.Error("Secret(\"\").IsZero() = false, want true")
	}
	if Secret("x").IsZero() {
		t.Error("Secret(\"x\").IsZero() = true, want false")
	}
}
