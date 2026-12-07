// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"runtime"
	"sort"
	"strings"
	"sync"
)

// The child's environment (rules v2, the lead's decision of 2026-11-23,
// checked against the official pages env-vars, network-config, data-usage
// and authentication of https://code.claude.com/docs/en/, read 2026-11-23).
// Every variable falls into one of four classes:
//
//   - KeepVars: the user's own network, certificate, privacy and platform
//     settings of the CLI. Inherited.
//   - Billing / routing variables (BillingVars; also every other ANTHROPIC_*
//     variable that is not in StripVars, and every CLAUDE_CODE_USE_* switch
//     that is not): with one of them the CLI may bill something other than
//     the subscription, and init's apiKeySource does not always tell
//     (2.1.330 reports "none" with ANTHROPIC_AUTH_TOKEN,
//     CLAUDE_CODE_OAUTH_TOKEN or Bedrock). With Request.IgnoreEnvAPIKey they
//     are removed; without it a non-empty one makes Run refuse to start
//     (KindWrongBilling; BillingVarsIn names them). ANTHROPIC_BASE_URL set
//     to the official default (defaultBaseURL) changes nothing and is
//     removed. Unknown names of these two families count as billing: a new
//     one is more likely a new provider or credential than harmless.
//   - Removed without a refusal: StripVars and StripVarPrefixes (the model
//     an alias resolves to — the request names its model with --model —,
//     settings that only work with a cloud provider, extra betas, the SDK's
//     request log, the PowerShell tool), and every other variable whose
//     name starts with CLAUDE_, or is CLAUDECODE: those of a Claude Code
//     session that started LectureFlow (a developer running it from a
//     Claude Code terminal, the desktop app), which would turn the child
//     into a sub-session of that host or change its behaviour
//     (CLAUDE_CODE_EFFORT_LEVEL wins over --effort, CLAUDE_CODE_SIMPLE
//     turns off the subscription login, CLAUDE_CODE_RETRY_WATCHDOG*, ...).
//   - Everything else (HTTPS_PROXY, NO_PROXY, NODE_EXTRA_CA_CERTS,
//     DISABLE_TELEMETRY, DO_NOT_TRACK, API_TIMEOUT_MS, ...): inherited.
//
// DISABLE_AUTOUPDATER=1 is added unless the variable is set: ending the
// CLI's process tree must not interrupt an update of the CLI. Names compare
// case-insensitively on Windows, whose environment is.
//
// Known limit: a subscription user who must go through a company gateway
// (an ANTHROPIC_BASE_URL other than the default) is refused without
// IgnoreEnvAPIKey and connects directly with it.

// KeepVars are the CLAUDE_* variables that are inherited (official
// env-vars and network-config pages, read 2026-11-23): where the CLI keeps
// its configuration and sign-in, its shell and temporary directory, client
// certificates and the certificate store, proxy handling, request
// compression, the privacy switches, and the retry and stream watchdog
// settings of a user's network.
var KeepVars = []string{
	"CLAUDE_CONFIG_DIR",
	"CLAUDE_CODE_GIT_BASH_PATH",
	"CLAUDE_CODE_SHELL",
	"CLAUDE_CODE_TMPDIR",
	"CLAUDE_CODE_CLIENT_CERT",
	"CLAUDE_CODE_CLIENT_KEY",
	"CLAUDE_CODE_CLIENT_KEY_PASSPHRASE",
	"CLAUDE_CODE_DISABLE_MTLS_RELOAD_ON_STALE_CONNECTION",
	"CLAUDE_CODE_CERT_STORE",
	"CLAUDE_CODE_PROXY_RESOLVES_HOSTS",
	"CLAUDE_CODE_DISABLE_PROXY_SCHEME_REPAIR",
	"CLAUDE_CODE_GZIP_REQUEST_BODIES",
	"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", // data-usage
	"CLAUDE_CODE_ENABLE_TELEMETRY",             // data-usage
	"CLAUDE_CODE_SKIP_PROMPT_HISTORY",          // data-usage
	"CLAUDE_CODE_DISABLE_FEEDBACK_SURVEY",      // data-usage
	"CLAUDE_CODE_MAX_RETRIES",
	"CLAUDE_STREAM_IDLE_TIMEOUT_MS",
	"CLAUDE_STREAM_FIRST_BYTE_TIMEOUT_MS",
	"CLAUDE_BYTE_STREAM_IDLE_TIMEOUT_MS",
	"CLAUDE_ENABLE_STREAM_WATCHDOG",
	"CLAUDE_ENABLE_BYTE_WATCHDOG",
}

// BillingVars are the billing / routing variables known by name (official
// env-vars and authentication pages, read 2026-11-23): credentials,
// federation and profile settings, endpoints and the provider switches.
// Other ANTHROPIC_* names (outside StripVars) and other CLAUDE_CODE_USE_*
// names count as well (isBillingVar).
var BillingVars = []string{
	// credentials and billing
	"ANTHROPIC_API_KEY",
	"ANTHROPIC_AUTH_TOKEN",
	"ANTHROPIC_FOUNDRY_API_KEY",
	"ANTHROPIC_FOUNDRY_AUTH_TOKEN",
	"ANTHROPIC_AWS_API_KEY",
	"CLAUDE_CODE_OAUTH_TOKEN",
	// federation and profiles
	"ANTHROPIC_PROFILE",
	"ANTHROPIC_FEDERATION_RULE_ID",
	"ANTHROPIC_ORGANIZATION_ID",
	"ANTHROPIC_WORKSPACE_ID",
	"ANTHROPIC_AWS_WORKSPACE_ID",
	"ANTHROPIC_GOOGLE_CLOUD_WORKSPACE_ID",
	// endpoints (ANTHROPIC_BASE_URL set to defaultBaseURL does not count)
	"ANTHROPIC_BASE_URL",
	"ANTHROPIC_AWS_BASE_URL",
	"ANTHROPIC_BEDROCK_BASE_URL",
	"ANTHROPIC_BEDROCK_MANTLE_BASE_URL",
	"ANTHROPIC_FOUNDRY_BASE_URL",
	"ANTHROPIC_FOUNDRY_RESOURCE",
	"ANTHROPIC_GOOGLE_CLOUD_BASE_URL",
	"ANTHROPIC_VERTEX_BASE_URL",
	"ANTHROPIC_CUSTOM_HEADERS",
	// provider switches
	"CLAUDE_CODE_USE_BEDROCK",
	"CLAUDE_CODE_USE_VERTEX",
	"CLAUDE_CODE_USE_FOUNDRY",
	"CLAUDE_CODE_USE_MANTLE",
	"CLAUDE_CODE_USE_ANTHROPIC_AWS",
	"CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD",
}

// StripVars are removed without a refusal (official env-vars page, read
// 2026-11-23, except ANTHROPIC_LOG): the model an alias or the default
// resolves to (the request passes --model, and an alias must not be
// pointed elsewhere by the environment), settings that only work with a
// cloud provider, extra betas, the SDK's request log (ANTHROPIC_LOG, not
// on the page; the SDK writes request bodies to stderr with it) and the
// PowerShell tool switch.
var StripVars = []string{
	"ANTHROPIC_MODEL",
	"ANTHROPIC_DEFAULT_MODEL",
	"ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL_NAME",
	"ANTHROPIC_DEFAULT_OPUS_MODEL_DESCRIPTION", "ANTHROPIC_DEFAULT_OPUS_MODEL_SUPPORTED_CAPABILITIES",
	"ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL_NAME",
	"ANTHROPIC_DEFAULT_SONNET_MODEL_DESCRIPTION", "ANTHROPIC_DEFAULT_SONNET_MODEL_SUPPORTED_CAPABILITIES",
	"ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL_NAME",
	"ANTHROPIC_DEFAULT_HAIKU_MODEL_DESCRIPTION", "ANTHROPIC_DEFAULT_HAIKU_MODEL_SUPPORTED_CAPABILITIES",
	"ANTHROPIC_DEFAULT_FABLE_MODEL", "ANTHROPIC_DEFAULT_FABLE_MODEL_NAME",
	"ANTHROPIC_DEFAULT_FABLE_MODEL_DESCRIPTION", "ANTHROPIC_DEFAULT_FABLE_MODEL_SUPPORTED_CAPABILITIES",
	"ANTHROPIC_CUSTOM_MODEL_OPTION",
	"ANTHROPIC_SMALL_FAST_MODEL",
	"ANTHROPIC_SMALL_FAST_MODEL_AWS_REGION",
	"ANTHROPIC_GOOGLE_CLOUD_PROJECT",
	"ANTHROPIC_VERTEX_PROJECT_ID",
	"ANTHROPIC_GOOGLE_CLOUD_LOCATION",
	"ANTHROPIC_BEDROCK_REGION_PREFIX",
	"ANTHROPIC_BEDROCK_SERVICE_TIER",
	"ANTHROPIC_BETAS",
	"ANTHROPIC_LOG",
	"CLAUDE_CODE_USE_POWERSHELL_TOOL",
}

// StripVarPrefixes extend StripVars to the suffixed forms of a name
// (ANTHROPIC_CUSTOM_MODEL_OPTION_NAME, ..._DESCRIPTION, ...).
var StripVarPrefixes = []string{"ANTHROPIC_CUSTOM_MODEL_OPTION_"}

// HostSessionVars lists, for documentation, some of the variables a host
// Claude Code session sets. Informational only: every CLAUDE_* variable
// outside KeepVars and the billing / routing variables, and CLAUDECODE, is
// removed.
var HostSessionVars = []string{
	"CLAUDECODE",
	"CLAUDE_CODE_ENTRYPOINT",
	"CLAUDE_CODE_EFFORT_LEVEL",
	"CLAUDE_CODE_SESSION_ID",
	"CLAUDE_CODE_HOST_SESSION_ID",
	"CLAUDE_CODE_CHILD_SESSION",
	"CLAUDE_CODE_MESSAGING_SOCKET",
	"CLAUDE_CODE_MESSAGING_TOKEN",
	"CLAUDE_CODE_SDK_HAS_HOST_AUTH_REFRESH",
	"CLAUDE_CODE_SIMPLE",
	"CLAUDE_AGENT_SDK_VERSION",
}

// defaultBaseURL is the official API endpoint: ANTHROPIC_BASE_URL set to it
// (a trailing slash aside) is the same as not set.
const defaultBaseURL = "https://api.anthropic.com"

// envName is a variable name as the system compares it.
func envName(k string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(k)
	}
	return k
}

// varClass is what CleanEnv does with a variable.
type varClass int

const (
	varInherit varClass = iota // not ours to judge: inherited
	varKeep                    // KeepVars: inherited
	varBilling                 // a billing / routing variable
	varStrip                   // removed without a refusal
)

func inList(n string, list []string) bool {
	for _, v := range list {
		if n == v {
			return true
		}
	}
	return false
}

// classOf classifies a variable by its name (the order matters: the lists
// before the prefixes).
func classOf(k string) varClass {
	n := envName(k)
	switch {
	case inList(n, KeepVars):
		return varKeep
	case inList(n, BillingVars):
		return varBilling
	case inList(n, StripVars):
		return varStrip
	}
	for _, p := range StripVarPrefixes {
		if strings.HasPrefix(n, p) {
			return varStrip
		}
	}
	switch {
	case strings.HasPrefix(n, "ANTHROPIC_"), strings.HasPrefix(n, "CLAUDE_CODE_USE_"):
		return varBilling // unknown: counted as billing
	case strings.HasPrefix(n, "CLAUDE_"), n == "CLAUDECODE":
		return varStrip
	}
	return varInherit
}

func isBillingVar(k string) bool { return classOf(k) == varBilling }

func isDefaultBaseURL(k, v string) bool {
	return envName(k) == "ANTHROPIC_BASE_URL" && strings.TrimRight(strings.TrimSpace(v), "/") == defaultBaseURL
}

// AppKeyVars are LectureFlow's built-in provider key sources, never needed
// by the CLI. Only names are kept here; their values are never consulted.
var AppKeyVars = []string{"DEEPSEEK_API_KEY", "GEMINI_API_KEY", "ZHIPUAI_API_KEY", "OPENAI_API_KEY"}

var configuredKeys struct {
	sync.RWMutex
	source func() []string
}

// SetConfiguredKeyVarSource replaces the source of additional provider key
// names. A nil source clears it. CleanEnv asks for the names on every call.
func SetConfiguredKeyVarSource(src func() []string) {
	configuredKeys.Lock()
	defer configuredKeys.Unlock()
	configuredKeys.source = src
}

func appKeyNames() map[string]bool {
	configuredKeys.RLock()
	source := configuredKeys.source
	configuredKeys.RUnlock()
	var extra []string
	if source != nil {
		extra = source() // never run application code under the registration lock
	}
	names := make(map[string]bool, len(AppKeyVars)+len(extra))
	for _, group := range [][]string{AppKeyVars, extra} {
		for _, key := range group {
			switch name := envName(key); name {
			case "", "PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "COMSPEC", "HOME", "USERPROFILE",
				"APPDATA", "LOCALAPPDATA", "TEMP", "TMP", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY":
				// A provider setting must not remove the CLI's runtime or proxy.
			default:
				names[name] = true
			}
		}
	}
	return names
}

// CleanEnv returns the child's environment made from base (KEY=VALUE
// entries) by the rules above; ignoreAPIKey also removes the billing /
// routing variables. Empty billing / routing variables are removed either
// way. Windows' "=C:=C:\…" entries (an empty key) stay.
func CleanEnv(base []string, ignoreAPIKey bool) []string {
	keys := appKeyNames()
	out := make([]string, 0, len(base)+1)
	autoUpdater := false
	for _, kv := range base {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			out = append(out, kv)
			continue
		}
		switch classOf(k) {
		case varStrip:
			continue
		case varBilling:
			if ignoreAPIKey || v == "" || isDefaultBaseURL(k, v) {
				continue
			}
		case varInherit:
			name := envName(k)
			if keys[name] {
				continue
			}
			if name == "DISABLE_AUTOUPDATER" {
				autoUpdater = true
			}
		}
		out = append(out, kv)
	}
	if !autoUpdater {
		out = append(out, "DISABLE_AUTOUPDATER=1")
	}
	return out
}

// BillingVarsIn returns the names of the billing / routing variables that
// env sets to a non-empty value (ANTHROPIC_BASE_URL set to the official
// default does not count; the variables CleanEnv only removes never do),
// sorted and without duplicates. A Run without IgnoreEnvAPIKey refuses to
// start when there is any; the caller can show the names (never the
// values) to say why.
func BillingVarsIn(env []string) []string {
	seen := map[string]bool{}
	var names []string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || v == "" || !isBillingVar(k) || isDefaultBaseURL(k, v) {
			continue
		}
		if n := envName(k); !seen[n] {
			seen[n] = true
			names = append(names, k)
		}
	}
	sort.Strings(names)
	return names
}
