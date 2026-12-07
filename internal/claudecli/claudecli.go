// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Package claudecli runs the user's own, unmodified Claude Code CLI as a
// single-turn inference executor (the "claude_cli" provider; design note
// .claude/claude-cli-provider-design.md §1, §3–§5).
//
// One request is one `claude -p` child process: the system prompt goes in a
// temporary file (--system-prompt-file), the user part on stdin, and the
// answer comes back as stream-json events on stdout. The child gets no
// tools, no MCP servers, no customizations (--safe-mode), no session file
// and a single turn; its working directory is a new, empty folder inside
// the caller's WorkDir. A billing or routing variable in the environment
// (an API key, a token, a cloud provider switch) stops the run before the
// CLI starts, unless the caller asks for those variables to be removed. The
// system/init event is checked before anything else counts: an agent that
// reports tools or MCP servers, or that is not billed to the subscription
// (apiKeySource other than "none", not served by Anthropic), is stopped at
// once, and such a failure wins over a result that came before it.
//
// Boundaries (design note §1):
//   - The package never reads, stores or forwards a credential: no
//     ~/.claude files, no keychain, no tokens. Sign-in stays with the CLI
//     (`claude auth login`, run by the user); AuthStatus only runs
//     `claude auth status` and keeps the non-secret fields.
//   - It does not import internal/llm, internal/model or internal/settings:
//     the llm layer maps Response and *Error onto its own types.
//   - Nothing of an event's content (prompt, answer, thinking) reaches an
//     error text or Error.Detail; the package does not log at all. A detail
//     is built from fixed text, enum values, numbers and the redacted, cut
//     tail of the CLI's stderr.
//
// What is verified against a real CLI and what only follows the
// documentation is listed in UPSTREAM.md.
package claudecli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Kind classifies a failure (design note §5). The llm layer maps each kind
// to its own error codes and retry rules.
type Kind int

const (
	// KindNotInstalled: no CLI was found, or it could not be started.
	KindNotInstalled Kind = iota + 1
	// KindUnsupportedInstall: the CLI found is an install this package does
	// not run (Windows: an npm .cmd / .bat / .ps1 shim instead of the native
	// claude.exe; argument quoting through cmd.exe is not reliable).
	KindUnsupportedInstall
	// KindTooOld: the CLI is older than MinVersion.
	KindTooOld
	// KindSignedOut: the CLI is not signed in.
	KindSignedOut
	// KindLoginExpired: the CLI's sign-in has expired.
	KindLoginExpired
	// KindWrongBilling: the CLI is not using the subscription (an API key,
	// a Console login, a cloud provider).
	KindWrongBilling
	// KindPlanLimit: the subscription's usage limit is reached
	// (Error.ResetsAt when known).
	KindPlanLimit
	// KindThrottled: the service limited or rejected the request for now
	// (429 / 529, a server error).
	KindThrottled
	// KindBadModel: the model name is not one the CLI accepts.
	KindBadModel
	// KindRefusal: the model refused (stop_reason "refusal"); Error.Usage
	// holds the tokens.
	KindRefusal
	// KindTruncated: the answer hit the output limit (stop_reason
	// "max_tokens"); Error.Usage holds the tokens.
	KindTruncated
	// KindUnexpectedAgent: the CLI behaved as an agent (tools, MCP servers,
	// a tool call, more than the allowed turns, a permission denial).
	KindUnexpectedAgent
	// KindBadOutput: the output could not be read (not stream-json, too
	// long, no result, a result field of the wrong type).
	KindBadOutput
	// KindCrashed: the CLI ended without a result (non-zero exit), or
	// reported an error this package does not recognise.
	KindCrashed
	// KindIncompatible: the CLI does not accept the arguments or does not
	// report what this package needs (an unknown option, an init event
	// without the fields that are checked).
	KindIncompatible
	// KindTimeout: Request.Timeout passed.
	KindTimeout
	// KindIdleTimeout: no line arrived on stdout within Request.IdleTimeout.
	KindIdleTimeout
	// KindInputTooLarge: the user part is larger than MaxUserBytes.
	KindInputTooLarge
	// KindRejected: the API rejected the request as invalid (the
	// assistant's "invalid_request"); sending it again does not help.
	KindRejected
	// KindStartFailed: the CLI exists but could not be started (access
	// denied, out of resources, ...); Detail holds the redacted system
	// error.
	KindStartFailed
	// KindHooksActive: Claude Code ran a hook although --safe-mode was given
	// (most likely a managed hook of the organization's settings); a hook
	// may change the prompt, so the run is stopped. Detail names the hook's
	// event (SessionStart, ...).
	KindHooksActive
	// KindModelNeedsCredits: the model needs paid usage credits on this plan
	// (verified with 2.1.330 and Fable 5.2 on a Team plan): the CLI's
	// api_error "model_requires_usage_credits", or the code
	// "credits_required" (errorCode / api_error_code) with a rate limit
	// event that names no limit type and no window. The code alone, with a
	// limit type or a window, is a plan limit (KindPlanLimit): it may also
	// mean a used-up plan that more credits would extend (not verified),
	// and taking that for this permanent kind would fail every queued
	// request instead of waiting. Not a limit that resets: the request fails
	// the same until another model is chosen or credits are turned on. No
	// ResetsAt.
	KindModelNeedsCredits
)

var kindNames = map[Kind]string{
	KindNotInstalled:       "not_installed",
	KindUnsupportedInstall: "unsupported_install",
	KindTooOld:             "too_old",
	KindSignedOut:          "signed_out",
	KindLoginExpired:       "login_expired",
	KindWrongBilling:       "wrong_billing",
	KindPlanLimit:          "plan_limit",
	KindThrottled:          "throttled",
	KindBadModel:           "bad_model",
	KindRefusal:            "refusal",
	KindTruncated:          "truncated",
	KindUnexpectedAgent:    "unexpected_agent",
	KindBadOutput:          "bad_output",
	KindCrashed:            "crashed",
	KindIncompatible:       "incompatible",
	KindTimeout:            "timeout",
	KindIdleTimeout:        "idle_timeout",
	KindInputTooLarge:      "input_too_large",
	KindRejected:           "rejected",
	KindStartFailed:        "start_failed",
	KindHooksActive:        "hooks_active",
	KindModelNeedsCredits:  "model_needs_credits",
}

// String is the kind's stable snake_case name ("unknown" for an invalid
// kind).
func (k Kind) String() string {
	if s, ok := kindNames[k]; ok {
		return s
	}
	return "unknown"
}

// Error is a classified failure of the CLI. Detail never holds event
// content (see the package comment).
type Error struct {
	Kind   Kind
	Detail string
	// Usage holds the counts reported by the CLI's result, or its zero value
	// if no result arrived. A model refusal may carry incomplete usage.
	Usage Usage
	// ReportedCostUSD is the CLI's estimate, not a payment. nil when omitted.
	ReportedCostUSD *float64
	// ResetsAt is when a plan limit resets, when the CLI said so.
	ResetsAt *time.Time
	// Limits is the last rate_limit_event of the stream (nil when none
	// arrived), for the caller's plan-limit handling.
	Limits *Limits
	// CLIVersion is the version the CLI reported in its init event ("" when
	// none arrived).
	CLIVersion string
	// Status is the HTTP status of the API's answer as the CLI reported it
	// for an error result (the result's api_error_status, else the
	// assistant's, else the last api_retry's); 0 = none was reported.
	Status int
	// Model is the full model ID that answered, for a failure with a result
	// (the first key of modelUsage, else the assistant message's model, else
	// the init event's); "" when not known. The caller prices a billed
	// failure's Usage by it.
	Model string
	// MultiModel: the result's modelUsage named more than one model (Model
	// is the first); the tokens cannot be priced by one model.
	MultiModel bool
	// Answering and SinceOutput (KindTimeout): whether the answer had begun
	// (a stream event or a message of the model, not one of the CLI's
	// synthetic error messages, arrived since the last api_retry) when
	// Request.Timeout passed, and how long before that moment the last such
	// line arrived (-1: none arrived). system events, rate_limit_event and
	// api_retry are not output of the answer. An answer still coming at its
	// timeout is longer than a run may take; one that stalled earlier is
	// not.
	Answering   bool
	SinceOutput time.Duration
}

func (e *Error) Error() string {
	if e.Detail == "" {
		return "claudecli: " + e.Kind.String()
	}
	return "claudecli: " + e.Kind.String() + ": " + e.Detail
}

// Canceled is Run's error when its ctx ended after the CLI had reported
// its rate limit state: errors.Is(err, context.Canceled) (or
// DeadlineExceeded) holds as for the bare ctx.Err() Run returns otherwise,
// and Limits is the last rate_limit_event read by then (never nil). A run
// cancelled mid-answer may already have drawn on paid overage; the caller
// handles that state as it does an answer's.
type Canceled struct {
	Err    error // ctx.Err()
	Limits *Limits
}

func (e *Canceled) Error() string { return e.Err.Error() }

// Unwrap returns ctx.Err().
func (e *Canceled) Unwrap() error { return e.Err }

// KindOf returns the kind of a *Error in err's chain (0 when there is none).
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

// ErrInvalidRequest wraps the errors of a Request (or an argument) that is
// unusable as given: nothing was started.
var ErrInvalidRequest = errors.New("claudecli: invalid request")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidRequest, fmt.Sprintf(format, a...))
}

// Usage is the token usage of the CLI's result event.
type Usage struct {
	// Present is true when the result reports both input and output token
	// counts as nonnegative integers, including an explicit pair of zeros.
	// With partial usage, reported counts are retained and missing counts
	// have their zero value.
	Present                  bool
	InputTokens              int64
	OutputTokens             int64
	CacheCreationInputTokens int64
	CacheReadInputTokens     int64
	// CacheWrite1hTokens / CacheWrite5mTokens split CacheCreationInputTokens
	// by cache lifetime (usage.cache_creation.ephemeral_1h_input_tokens /
	// ephemeral_5m_input_tokens; 2.1.330 writes the 1-hour cache).
	CacheWrite1hTokens int64
	CacheWrite5mTokens int64
	// ThinkingTokens is usage.output_tokens_details.thinking_tokens (part of
	// OutputTokens).
	ThinkingTokens      int64
	ThinkingTokensKnown bool // includes an explicitly reported zero
}

// Limits is the subscription's rate limit state as the CLI reported it in a
// rate_limit_event (verified with 2.1.330: one event per request, before the
// result, camelCase fields inside rate_limit_info). The Agent SDK's
// snake_case spelling is accepted as well. Every field is optional and read
// leniently: a missing or mistyped field is left empty and never fails the
// run.
type Limits struct {
	// Status is the binding limit's status: "allowed", "allowed_warning"
	// (SDK documentation) or "rejected".
	Status string
	// Type is the binding limit ("five_hour", "seven_day", ...).
	Type     string
	ResetsAt *time.Time
	// Windows are the unifiedWindows entries, sorted by ID. With the SDK's
	// shape (no windows, a top-level utilization) there is one window whose
	// ID is Type.
	Windows []Window
	Overage Overage
	// ErrorCode is the event's errorCode as the CLI sent it ("" when none;
	// "credits_required": paid usage credits are needed — for the model, in
	// an event without a limit type or window, KindModelNeedsCredits,
	// verified with 2.1.330).
	ErrorCode string
}

// Window is one usage window of a rate_limit_event.
type Window struct {
	// ID is the window's key in unifiedWindows ("five_hour", "seven_day").
	ID string
	// Utilization is stored as the CLI sent it, not converted: its scale is
	// not verified (2.1.330 only ever sent 0; the SDK documentation says
	// 0.0–1.0).
	Utilization *float64
	ResetsAt    *time.Time
	Status      string
}

// Overage is the paid-overage ("usage credits") state of a
// rate_limit_event. InUse is not an error here: the caller decides what to
// do when the CLI draws on paid credits.
type Overage struct {
	// Status is overageStatus ("rejected" when overage is not allowed).
	Status string
	// DisabledReason is overageDisabledReason ("org_level_disabled", ...).
	DisabledReason string
	// InUse is isUsingOverage; Known says whether the event carried it.
	InUse bool
	Known bool
}

// rejecting: a status that rejects requests (set, and not "allowed" or
// "allowed_warning").
func rejecting(status string) bool {
	return status != "" && !strings.HasPrefix(status, "allowed")
}

// binding is the window of the binding limit (its ID is Type), or nil.
func (l *Limits) binding() *Window {
	if l == nil || l.Type == "" {
		return nil
	}
	for i := range l.Windows {
		if l.Windows[i].ID == l.Type {
			return &l.Windows[i]
		}
	}
	return nil
}

// rejected reports whether the binding limit rejects requests: the
// top-level status, or the status of the window whose ID is Type. Another
// window's status does not count.
func (l *Limits) rejected() bool {
	if l == nil {
		return false
	}
	if rejecting(l.Status) {
		return true
	}
	w := l.binding()
	return w != nil && rejecting(w.Status)
}

// resetsAt is when the binding limit resets: the top-level time, else the
// binding window's.
func (l *Limits) resetsAt() *time.Time {
	if l == nil {
		return nil
	}
	if l.ResetsAt != nil {
		return cloneTime(l.ResetsAt)
	}
	if w := l.binding(); w != nil {
		return cloneTime(w.ResetsAt)
	}
	return nil
}

// clone is a deep copy (Responses and errors do not share state).
func (l *Limits) clone() *Limits {
	if l == nil {
		return nil
	}
	c := *l
	c.ResetsAt = cloneTime(l.ResetsAt)
	c.Windows = make([]Window, len(l.Windows))
	for i, w := range l.Windows {
		w.ResetsAt = cloneTime(w.ResetsAt)
		if w.Utilization != nil {
			u := *w.Utilization
			w.Utilization = &u
		}
		c.Windows[i] = w
	}
	return &c
}

func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	c := *t
	return &c
}

// Response is a successful answer.
type Response struct {
	// Text is the result's "result" text, or the one assistant text answer
	// accepted by the narrow schema enforcement fallback. The caller parses
	// and checks fallback text with the same path as other providers.
	Text string
	// Structured is the result's structured_output (--json-schema); nil when
	// it is missing (the CLI found no valid output: the caller falls back to
	// parsing Text).
	Structured json.RawMessage
	Usage      Usage
	// ReportedCostUSD is the CLI's total_cost_usd: a client-side estimate,
	// not billing data.
	ReportedCostUSD *float64
	// StopReason is the result's stop_reason ("end_turn"; "tool_use" with
	// --json-schema, where the answer is the StructuredOutput call).
	StopReason string
	// Model is the full model ID that answered: the first key of the
	// result's modelUsage (an alias resolved by the CLI), else the
	// assistant message's model, else the init event's.
	Model string
	// MultiModel: the result's modelUsage named more than one model (Model
	// is the first); the tokens cannot be priced by one model.
	MultiModel bool
	// NumTurns is the result's num_turns (2 with --json-schema: the tool
	// call and its result count as a turn).
	NumTurns int
	// Limits is the last rate_limit_event (nil when none arrived).
	Limits *Limits
	// APIKeySource is the init event's apiKeySource (always "none" in a
	// response: anything else is KindWrongBilling).
	APIKeySource string
	// APIRetries counts the system/api_retry events (the CLI retried the
	// API request itself).
	APIRetries int
	// CLIVersion is the init event's claude_code_version.
	CLIVersion string

	// peakMemory is the child's peak committed memory (Windows job object;
	// 0 elsewhere). Read by the realclaude PoC only.
	peakMemory uint64
}

// Request is one inference.
type Request struct {
	// Path is the CLI executable (Locate). Windows: a .exe.
	Path string
	// Model is an alias ("sonnet") or a full model name.
	Model string
	// Effort is the --effort level; "" = the model's default (no flag).
	Effort string
	// System is the whole system prompt (it replaces the CLI's own); it is
	// written to a temporary file in TempDir. It must not be empty.
	System string
	// User is the user part, written to the CLI's stdin (at most
	// MaxUserBytes).
	User string
	// Schema, when set, is passed as --json-schema (compact JSON).
	Schema json.RawMessage
	// MaxTurns is --max-turns; <= 0 means 1, more than 3 means 3. Whatever
	// it is, a run of more turns than the request needs (1; 2 with a
	// Schema: the StructuredOutput call and its result) is
	// KindUnexpectedAgent.
	MaxTurns int
	// Timeout bounds the whole run; 0 = none (ctx still applies).
	Timeout time.Duration
	// IdleTimeout ends the run when no line arrives on stdout for this long,
	// counted from the start of the process; 0 = none.
	IdleTimeout time.Duration
	// WorkDir is the root of the child's working directories: it must
	// exist. Every run creates a new, empty directory in it
	// ("lfclaude-cwd-*") as the child's working directory and removes it
	// afterwards, however the run ends; SweepTemp(WorkDir) removes what a
	// crash left. Nothing else in WorkDir is touched.
	WorkDir string
	// TempDir holds the system prompt's temporary file (removed after the
	// run, however it ends; SweepTemp removes what a crash left). It must
	// exist and must not be WorkDir or inside it.
	TempDir string
	// Env is the environment the child starts from (nil = os.Environ());
	// CleanEnv is applied to it.
	Env []string
	// IgnoreEnvAPIKey removes the billing / routing variables (BillingVars
	// and the other ANTHROPIC_* and CLAUDE_CODE_USE_* names outside
	// StripVars: env.go) from the child's environment. Default false: when
	// Env sets any of them to a non-empty value (BillingVarsIn), Run returns
	// KindWrongBilling without starting the CLI.
	IgnoreEnvAPIKey bool
	// OnFirstEvent is called once, on the stdout reading goroutine, when the
	// first stream_event or assistant event arrives (a synthetic error
	// message of the CLI does not count). It must not block.
	OnFirstEvent func()
	// StartProcess optionally wraps the OS start in the caller's final
	// admission check. It must synchronously call create once and return
	// its error, or return a refusal without calling create.
	StartProcess func(create func() error) error

	// resultGrace is how long the process may keep running after its result
	// line (0 = defaultResultGrace); tests shorten it.
	resultGrace time.Duration
	// timeoutStart is a test synchronization point: begin the overall timeout
	// after the fake CLI has emitted the output being measured.
	timeoutStart <-chan struct{}
	// observe, when set, sees every stdout line's type and subtype and the
	// line itself (the realclaude PoC only: it prints shapes, never content).
	observe func(typ, subtype string, line []byte)
}

// Status is what `claude auth status` reported. It holds no secret and no
// personal data: the command's account fields (email, orgId, orgName) are
// never read.
type Status struct {
	LoggedIn bool
	// AuthMethod is "none", "claude.ai", "oauth_token", "api_key",
	// "api_key_helper" or "third_party" (an unknown value is kept as is).
	AuthMethod string
	// APIKeySource and APIProvider are reported by 2.1.328 / 2.1.330 but not
	// documented; informational only.
	APIKeySource   string
	APIProvider    string
	LoginExpiresAt *time.Time
	// SubscriptionType is the plan as the CLI names it ("team", "pro",
	// "max", ...; seen with 2.1.330: "team"); "" when not reported.
	SubscriptionType string
	// Subscription: signed in with a Claude subscription (LoggedIn,
	// AuthMethod "claude.ai", APIProvider "" or "firstParty"), the only
	// state in which Run is meant to be used.
	Subscription bool
}

// Expired reports whether the sign-in's expiry is known and not after now.
func (s Status) Expired(now time.Time) bool {
	return s.LoginExpiresAt != nil && !s.LoginExpiresAt.After(now)
}
