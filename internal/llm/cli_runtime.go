// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/model"
)

// The process-wide state of the Claude Code CLI wire (cli.go): how the CLI
// is run (ConfigureCLI), the preflight's cache, the last rate limit state
// the CLI reported per provider and the providers paused for paid overage.
// The HTTP client has no field for any of it (its file is not this wire's),
// so it lives here, behind one mutex.

// CLIRuntime is how the Claude Code CLI wire runs the CLI. Every field may
// be left empty: the wire then uses a safe default.
type CLIRuntime struct {
	// WorkDir is the root of the CLI's working directories (each run works
	// in a new empty folder of it, removed afterwards: claudecli.Request)
	// and TempDir holds the system prompt files. The caller makes sure both
	// exist and that TempDir is neither WorkDir nor inside it; what a crash
	// left in either (system prompt files, per-run folders) is removed
	// before their first run in this process (claudecli.SweepTemp). "" = a
	// directory of this process under os.TempDir(), created on first use.
	WorkDir, TempDir string
	// PathOverride returns the CLI executable the user chose; nil, or a
	// function that returns "", = claudecli.Locate's own search.
	PathOverride func() string
	// IgnoreEnvAPIKey reports whether the CLI processes of a provider run
	// without the billing variables (claudecli.BillingVars: an
	// ANTHROPIC_API_KEY of the environment would otherwise win over the
	// subscription and the requests would be refused as wrong billing).
	// nil = false for every provider.
	IgnoreEnvAPIKey func(providerID string) bool
	// AllowOverage reports whether a provider may keep running while the
	// CLI reports that paid overage (usage credits) is being used. nil =
	// false for every provider: the provider is paused (cli.go,
	// noteCLILimits).
	AllowOverage func(providerID string) bool
	// Background is the context of the preflights run in the background
	// (CLIReady, WarmCLI) and so of the processes they start: the
	// application cancels it when it stops (then WaitCLIBackground). nil =
	// context.Background().
	Background context.Context
	// OnLimits publishes the current login's passive rate-limit event. A nil
	// event discards a previous snapshot. Called in observation order under
	// the wire's lock: only update memory, never call back into the wire.
	OnLimits func(providerID, plan string, limits *claudecli.Limits, at time.Time)
}

// CLIStatusTTL is how long the preflight's result for one executable (its
// version and `claude auth status`) is used before the CLI is asked again.
// Only a usable result is kept: a CLI that is too old, signed out or not
// billed to the subscription is asked again by the next request, so that
// signing in (or switching the billing) takes effect at once, and a request
// that fails for such a reason forgets the kept result too.
// InvalidateCLIStatus forgets it at once.
const CLIStatusTTL = 60 * time.Second

// cliNow is the preflight's clock (tests move it).
var cliNow = time.Now

// cliRuntimeState is the wire's process-wide state.
type cliRuntimeState struct {
	mu sync.Mutex
	rt CLIRuntime
	// defWork / defTemp: the default directories, once created.
	defWork, defTemp string
	// swept: the working and temporary directories already swept (once
	// each per process).
	swept map[string]bool
	// status: the preflight's results by cliStatusKey. PathOverride and
	// automatic discovery select one executable for the whole application.
	status       map[string]cliStatusEntry
	resolvedPath string
	// gen counts the times the preflight's results were forgotten
	// (ConfigureCLI, InvalidateCLIStatus, ForgetCLIStatus, a run refused
	// for a sign-in reason): a preflight that started before leaves neither
	// a cached status nor a fresh readiness verdict.
	gen uint64
	// ready: the last preflight's verdict per provider id (CLIReady).
	ready map[string]cliReadyEntry
	// The background checks of CLIReady and WarmCLI: pending holds the
	// providers still to check, checking the one being checked; bgDone is
	// closed when the goroutine that runs them ends (nil: none runs).
	pending  map[string]bool
	checking string
	bgDone   chan struct{}
	// flights: the preflight probes running, by cliStatusKey (a request's
	// probe of a cold cache is shared by the requests and background checks
	// that need the same one meanwhile).
	flights map[string]*cliFlight
	// limits: the last rate limit state per provider id.
	limits map[string]cliLimitsEntry
	// overage: the providers paused because paid overage was in use.
	overage map[string]cliOverage
	// Identifies the one request admitted through a paid-overage pause.
	nextProbeID uint64
	// A test may replace OS creation with a count-only local refusal.
	createProcess func() error
	// nextPauseSeq identifies each pause for paid overage (cliOverage.seq).
	nextPauseSeq uint64
	// An open provider retains its last clearance generation. An attempt
	// admitted before that clearance cannot publish or impose a new pause.
	cleared map[string]uint64
	// overageWake is closed (and dropped) at every change of overage — a
	// pause set, changed or lifted, a probe ended — to wake the requests
	// waiting for a probe's answer (overageGate); nil until one waits.
	overageWake chan struct{}
	// auths: what the last preflight of each provider found (CLIAuthCached;
	// ccli-step4), by provider id: every preflight that ran to its end
	// leaves it — a usable result, one that is not, and one whose probe
	// failed for a passing reason — for the settings page only. Nothing on a
	// request's path reads it (a request runs its own preflight: the cache
	// above keeps usable results only).
	auths map[string]cliAuthEntry
	// onAuth is told the id of a provider whose findings changed
	// (OnCLIAuthChange); nil = no one.
	onAuth func(providerID string)
}

// cliAuthEntry is what a preflight of a provider found (CLIAuth's fields),
// read in generation gen.
type cliAuthEntry struct {
	info CLIAuthInfo
	gen  uint64
}

// cliOverage is a provider's pause for paid overage: until is when the
// binding limit resets (zero: the CLI gave no time); allowProbe that the
// user asked for one request to check (AllowCLIOverageProbe). probeID is
// the request admitted by overageGate, zero when none is in flight.
type cliOverage struct {
	until      time.Time
	allowProbe bool
	probeID    uint64
	// seq identifies this pause (every new pause has a new one, never 0).
	// Only an answer to an attempt admitted while this pause held (the
	// probe, or a request sent while overage was allowed) may lift or renew
	// it: an answer to a request sent before the pause began is older news
	// than the pause (another request in flight at the time), so its "not
	// in use" never ends a confirmed pause and its "in use" never resets the
	// pause's probe, check or reset time (noteCLIOverage).
	seq uint64
}

// cliAdmitCurrent is the admission of noteCLILimits: an answer taken as if
// sent under the provider's current pause (the callers that have no
// attempt; the wire passes the attempt's own admission, overageAdmission).
const cliAdmitCurrent = ^uint64(0)

// cliFlight is one running probe (probeCLI) and, once done is closed, what
// it found.
type cliFlight struct {
	login *cliLogin
	done  chan struct{}
	e     cliStatusEntry
	err   error
}

var cliRT = &cliRuntimeState{}

// ConfigureCLI sets how the Claude Code CLI wire runs the CLI (the
// application's start-up; tests). It may be called again: the next request
// uses the new values, requests already running keep theirs. The
// preflight's cache is forgotten, since the executable or the environment
// it was read with may have changed (CLIReady answers its last verdicts
// until they are checked again), and so is what CLIAuthCached shows.
func ConfigureCLI(rt CLIRuntime) {
	s := cliRT
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetStatusLocked()
	s.auths = nil
	s.rt = rt
}

// InvalidateCLIStatus forgets the preflight's results (the settings page's
// "重新检测": after the user signed in, updated or reinstalled the CLI) and
// lifts every pause for paid overage; the next request or test asks the CLI
// again, and CLIReady checks again in the background when next asked.
func InvalidateCLIStatus() {
	s := cliRT
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetStatusLocked()
	s.overage = nil
	s.notifyOverageLocked()
}

// ForgetCLIStatus is InvalidateCLIStatus without lifting the pauses for
// paid overage: for a change of the settings the preflight depends on (the
// CLI's path, the billing-variable switch, the providers that use the CLI),
// which says nothing about the account's billing — lifting a pause there
// would let a request spend paid credits the user did not allow again.
func ForgetCLIStatus() {
	s := cliRT
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetStatusLocked()
}

func (s *cliRuntimeState) forgetStatusLocked() {
	s.dropLimitsLocked(nil)
	s.status = nil
	s.gen++
}

// CLILimits returns the last rate limit state the CLI reported for a
// provider in this process (a deep copy; utilization exactly as the CLI
// sent it, not converted) and when it was read; ok is false when none was.
func CLILimits(providerID string) (limits claudecli.Limits, fetchedAt time.Time, ok bool) {
	s := cliRT
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.limits[providerID]
	if !ok {
		return claudecli.Limits{}, time.Time{}, false
	}
	return cloneCLILimits(e.limits), e.at, true
}

// CLIOveragePaused reports whether a provider is paused because the CLI
// reported paid overage in use while the provider does not allow it (once
// the binding limit has reset, or after AllowCLIOverageProbe, one request
// may go through to see again: overageGate).
func CLIOveragePaused(providerID string) bool {
	s := cliRT
	allow := s.runtime().allowOverage(providerID)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, paused := s.overage[providerID]
	return paused && !allow
}

// overageGate decides whether the next attempt of a request of a provider
// may run while the provider is paused for paid overage: before a
// request's first attempt, again once the attempt has its API pool slot
// (the pause, or another request's probe, may have begun while it waited
// for one), and before each retry. A nonzero probe identifies an attempt
// previously admitted for this request; it keeps that slot while it owns it.
//
//   - Not paused, or overage allowed: it runs.
//   - Paused, nothing let through yet, and either the reset time has
//     passed or the user asked for a check (AllowCLIOverageProbe): this
//     request runs (probe true; the caller ends it with endOverageProbe) to
//     see whether the CLI still draws on paid overage. Its answer decides
//     (noteCLILimits: the pause is lifted or set again;
//     concludeOverageProbe: an answer that says nothing of overage keeps the
//     pause); one that got no answer (a crash, a cancel) leaves the next
//     request to try.
//   - Another request is the one let through: this one waits for its answer
//     (wait: closed at the next change; the caller waits without an API
//     pool slot, then asks again) — it then runs, gets the overage wait, or
//     becomes the next probe. So from the moment one is let through until
//     its answer, exactly one attempt of the provider runs the CLI, and the
//     requests behind it neither fail nor get a wait signal before the
//     answer is known.
//   - Otherwise the overage wait (paused true; until the reset time, zero
//     when the CLI gave none).
//
// The scheduler's wait for paid overage does not end by itself: the user
// ends it ("重新检测", which allows a check here, "现在重试",
// "允许付费超额"). A request sent while the pause holds and no check is
// allowed is refused again without running the CLI ("现在重试" before the
// reset time: no request is sent). Without a reset time only
// AllowCLIOverageProbe, InvalidateCLIStatus or AllowOverage lets a request
// through.
func (s *cliRuntimeState) overageGate(providerID string, probe uint64) (paused bool, until time.Time, nowProbe uint64, wait <-chan struct{}) {
	paused, until, nowProbe, wait, _ = s.overageAdmission(providerID, probe)
	return paused, until, nowProbe, wait
}

// overageAdmission is overageGate with the admission of an attempt that may
// run (paused false, wait nil): the seq of the pause it is admitted under
// (as the probe, or because overage is allowed), 0 when the provider was
// not paused. Read under the same lock as the decision, so that a pause
// that begins right after it is never taken for the one the attempt was
// admitted under (noteCLIOverage).
func (s *cliRuntimeState) overageAdmission(providerID string, probe uint64) (paused bool, until time.Time, nowProbe uint64, wait <-chan struct{}, admitted uint64) {
	return s.overageCheck(providerID, probe, true)
}

// Before Acquire, inspect admission but never claim the wire trial: the
// pool may already have nominated a different job. Only the slot owner
// may claim, after Acquire. A pre-existing wire owner can still be awaited.
func (s *cliRuntimeState) overageCheck(providerID string, probe uint64, claim bool) (paused bool, until time.Time, nowProbe uint64, wait <-chan struct{}, admitted uint64) {
	allow := s.runtime().allowOverage(providerID)
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.overage[providerID]
	if !ok {
		return false, time.Time{}, probe, nil, s.cleared[providerID]
	}
	if allow {
		return false, time.Time{}, probe, nil, o.seq
	}
	if o.probeID != 0 {
		if o.probeID == probe {
			return false, o.until, probe, nil, o.seq // still this request's attempt
		}
		return false, o.until, 0, s.overageWakeLocked(), 0 // wait for the current probe
	}
	if o.allowProbe || !o.until.IsZero() && !cliNow().Before(o.until) {
		if !claim {
			return false, o.until, 0, nil, o.seq
		}
		s.nextProbeID++
		o.probeID = s.nextProbeID
		s.overage[providerID] = o
		return false, o.until, o.probeID, nil, o.seq
	}
	return true, o.until, 0, nil, 0
}

// overageWakeLocked is the channel closed at the next change of the pauses
// for paid overage. Under mu.
func (s *cliRuntimeState) overageWakeLocked() <-chan struct{} {
	if s.overageWake == nil {
		s.overageWake = make(chan struct{})
	}
	return s.overageWake
}

// notifyOverageLocked wakes the requests waiting for a probe's answer (the
// pauses changed). Under mu.
func (s *cliRuntimeState) notifyOverageLocked() {
	if s.overageWake != nil {
		close(s.overageWake)
		s.overageWake = nil
	}
}

// AllowCLIOverageProbe lets one request of a provider paused for paid
// overage go to the CLI to see whether overage is still used, as when the
// binding limit's reset time has passed (overageGate): only one — the other
// requests, those already waiting for an API pool slot included, wait for
// that request's answer (still used: they get the overage wait, paused
// again; not used: the pause is lifted and they run; an answer that says
// nothing of overage: the pause stays, no further check; no answer: one of
// them is the next probe). It reports whether the provider was paused (as
// CLIOveragePaused);
// a provider that is not, or that allows overage, is left as it is. The
// preflight's results are not forgotten (ForgetCLIStatus does that; the
// settings page's "重新检测" calls both).
func AllowCLIOverageProbe(providerID string) bool {
	s := cliRT
	allow := s.runtime().allowOverage(providerID)
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.overage[providerID]
	if !ok || allow {
		return false
	}
	o.allowProbe = true
	s.overage[providerID] = o
	s.notifyOverageLocked()
	return true
}

// endOverageProbe ends the request overageGate let through, however it
// ends (completeCLI defers it: a crash, a cancel and a panic too): when no
// answer decided (noteCLILimits, concludeOverageProbe), the pause stays and
// the next request may try (a check the user asked for stays asked). The
// requests waiting for its answer are woken in every case.
func (s *cliRuntimeState) endOverageProbe(providerID string, probe uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o, ok := s.overage[providerID]; ok && probe != 0 && o.probeID == probe {
		o.probeID = 0
		s.overage[providerID] = o
		s.notifyOverageLocked()
	}
}

// concludeOverageProbe decides the pause after the request let through got
// an answer that said nothing of overage (no rate limit event, or one
// without isUsingOverage): the pause stays, the check the user asked for is
// used, and a reset time that has passed no longer lets requests through —
// the next check waits for the user or a new reset time, instead of one
// request after the other becoming the probe. ok false when the pause was
// decided already (lifted or set again) or no request is being let
// through; otherwise paused and its reset time (zero: none), for the API
// pool.
func (s *cliRuntimeState) concludeOverageProbe(providerID string, probe uint64) (until time.Time, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, found := s.overage[providerID]
	if !found || probe == 0 || o.probeID != probe {
		return time.Time{}, false
	}
	o.probeID, o.allowProbe = 0, false
	if !o.until.IsZero() && !cliNow().Before(o.until) {
		o.until = time.Time{}
	}
	s.overage[providerID] = o
	s.notifyOverageLocked()
	return o.until, true
}

func (s *cliRuntimeState) runtime() CLIRuntime {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rt
}

// allowOverage and ignoreAPIKey call the caller's functions (never under
// cliRuntimeState.mu).
func (rt CLIRuntime) allowOverage(providerID string) bool {
	return rt.AllowOverage != nil && rt.AllowOverage(providerID)
}

func (rt CLIRuntime) ignoreAPIKey(providerID string) bool {
	return rt.IgnoreEnvAPIKey != nil && rt.IgnoreEnvAPIKey(providerID)
}

// dirs returns the working and temporary directories of the next run; each
// is swept before its first run in this process.
func (s *cliRuntimeState) dirs() (work, temp string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	work, temp = s.rt.WorkDir, s.rt.TempDir
	if work == "" || temp == "" {
		if s.defWork == "" {
			// A new folder of an unpredictable name (another user of the
			// machine cannot prepare it), private to this user.
			base, err := os.MkdirTemp("", "lectureflow-claudecli-*")
			if err != nil {
				return "", "", fmt.Errorf("claude cli: create a temporary folder: %w", err)
			}
			dw, dt := filepath.Join(base, "cwd"), filepath.Join(base, "tmp")
			for _, d := range []string{dw, dt} {
				if err := os.Mkdir(d, 0o700); err != nil {
					return "", "", fmt.Errorf("claude cli: create %s: %w", d, err)
				}
			}
			s.defWork, s.defTemp = dw, dt
		}
		if work == "" {
			work = s.defWork
		}
		if temp == "" {
			temp = s.defTemp
		}
	}
	for _, d := range []string{temp, work} {
		if s.swept[d] {
			continue
		}
		if s.swept == nil {
			s.swept = map[string]bool{}
		}
		s.swept[d] = true
		_, _ = claudecli.SweepTemp(d) // what cannot be removed now stays; it is never read
	}
	return work, temp, nil
}

// ---------- the preflight ----------

// cliLogin identifies one auth-status observation in this process. The CLI
// can switch between two accounts with identical public fields. A new probe
// therefore starts a new scope even when it reports the same plan and expiry.
// Only requests that shared that observation may publish its usage.
type cliLogin struct{ key string }

// cliStatusEntry is what the preflight read from one executable.
type cliStatusEntry struct {
	login   *cliLogin
	version string
	// versionErr: the version is below claudecli.MinVersion (status was not
	// read).
	versionErr error
	status     claudecli.Status
	at         time.Time
}

// usable: the CLI may run (only such an entry is cached).
func (e cliStatusEntry) usable(now time.Time) bool {
	return e.versionErr == nil && cliStatusUsable(e.status, now)
}

// cliStatusKey: the cache is per executable and per environment (with or
// without the billing variables, which change what `auth status` says).
func cliStatusKey(path string, ignoreAPIKey bool) string {
	return path + "\x00" + strconv.FormatBool(ignoreAPIKey)
}

func (s *cliRuntimeState) cachedLocked(key string, now time.Time) (cliStatusEntry, bool) {
	e, ok := s.status[key]
	if !ok || e.at.IsZero() || now.Sub(e.at) >= CLIStatusTTL || now.Before(e.at) {
		return cliStatusEntry{}, false
	}
	return e, true
}

// startCurrent holds the observation stable through process creation. Request
// hooks, event publication and waiting for the child all run outside mu.
func (s *cliRuntimeState) startCurrent(ctx context.Context, r cliReady, call callInfo, create func() error) (admitted bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if r.gen != s.gen || !s.currentLoginLocked(r.login) {
		return false, errors.New("claude cli: sign-in observation changed before the request started")
	}
	now := cliNow()
	e, ok := s.cachedLocked(r.login.key, now)
	if !ok {
		return false, errors.New("claude cli: preflight expired before the request started")
	}
	if err := cliStatusError(call.provider, call.providerName, e.status, now); err != nil {
		return false, err
	}
	if s.createProcess != nil {
		create = s.createProcess
	}
	return true, create()
}

// The observation is current even while its probe is running (at is then
// zero). A late answer cannot reinstate a login or clear a newer one.
func (s *cliRuntimeState) currentLoginLocked(login *cliLogin) bool {
	return login != nil && s.status[login.key].login == login
}

// Older generations may still leave a stale readiness verdict while the
// next check is queued. Within one generation only the latest probe of the
// executable can update readiness or the account shown alongside usage.
func (s *cliRuntimeState) supersededLocked(gen uint64, login *cliLogin) bool {
	return gen == s.gen && login != nil && !s.currentLoginLocked(login)
}

func (s *cliRuntimeState) forgetLogin(login *cliLogin) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.currentLoginLocked(login) {
		s.dropLimitsLocked(login)
		s.status[login.key] = cliStatusEntry{login: login}
	}
}

// probeShared returns a cached status or shares an ongoing probe of this
// executable and environment. A fresh check starts its own probe. A caller
// whose ctx ends stops waiting, and a live caller can retry a cancelled probe.
func (s *cliRuntimeState) probeShared(ctx context.Context, r cliReady, gen uint64, fresh bool) (cliStatusEntry, error) {
	key := cliStatusKey(r.path, r.ignoreAPIKey)
	for {
		s.mu.Lock()
		if gen != s.gen {
			s.mu.Unlock()
			return cliStatusEntry{}, errors.New("claude cli: settings changed during preflight")
		}
		// Automatic discovery can select a new installation without a
		// settings change. No response of the previous path may republish.
		if s.resolvedPath != r.path {
			s.dropLimitsLocked(nil)
			s.status = nil
			s.resolvedPath = r.path
		}
		if e, ok := s.cachedLocked(key, cliNow()); !fresh && ok {
			s.mu.Unlock()
			return e, nil
		}
		if f := s.flights[key]; !fresh && f != nil && s.currentLoginLocked(f.login) {
			s.mu.Unlock()
			select {
			case <-f.done:
			case <-ctx.Done():
				return cliStatusEntry{}, ctx.Err()
			}
			if (errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded)) && ctx.Err() == nil {
				continue // its caller gave up, this one did not
			}
			return f.e, f.err
		}
		// A probe that panics leaves this error to the callers waiting for
		// it (the flight is removed and they are woken in any case).
		f := &cliFlight{login: &cliLogin{key: key}, done: make(chan struct{}), err: errProbeUnfinished}
		if old := s.status[key].login; old != nil {
			s.dropLimitsLocked(old)
		}
		if s.status == nil {
			s.status = map[string]cliStatusEntry{}
		}
		s.status[key] = cliStatusEntry{login: f.login}
		if s.flights == nil {
			s.flights = map[string]*cliFlight{}
		}
		s.flights[key] = f
		s.mu.Unlock()
		return s.fly(ctx, key, f, r.path, claudecli.CleanEnv(r.env, r.ignoreAPIKey))
	}
}

// errProbeUnfinished is a shared probe's result when it did not return.
var errProbeUnfinished = errors.New("claude cli: the preflight's probe did not finish")

// fly runs the probe of flight f and, however it ends, removes the flight
// and wakes the callers waiting for it.
func (s *cliRuntimeState) fly(ctx context.Context, key string, f *cliFlight, path string, env []string) (cliStatusEntry, error) {
	defer func() {
		s.mu.Lock()
		if s.flights[key] == f {
			delete(s.flights, key)
		}
		if s.currentLoginLocked(f.login) && f.err == nil && f.e.usable(cliNow()) {
			s.status[key] = f.e
		}
		// A failed probe keeps its identity with no cached verdict (at is
		// zero). Older probes must not replace even a signed-out result.
		s.mu.Unlock()
		close(f.done)
	}()
	f.e, f.err = probeCLI(ctx, path, env)
	f.e.login = f.login
	return f.e, f.err
}

func (s *cliRuntimeState) generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// refused: a run of a provider failed for a sign-in, billing or
// installation reason (err, coded; returned as it is). The preflight's
// results are forgotten (the next request asks again; CLIReady checks the
// other providers again when next asked) and the provider is not ready
// from now on; the pauses for paid overage stay. OnCLIAuthChange's function
// is told: what CLIAuthCached showed for the provider no longer stands.
func (s *cliRuntimeState) refused(providerID string, login *cliLogin, err error) error {
	s.mu.Lock()
	if !s.currentLoginLocked(login) {
		s.mu.Unlock()
		return err
	}
	s.forgetStatusLocked()
	gen := s.gen
	f := s.onAuth
	s.mu.Unlock()
	s.noteReady(providerID, gen, nil, err)
	if f != nil {
		f(providerID)
	}
	return err
}

// cliReady is what the preflight found: a CLI ready to run when it returned
// no error; otherwise as far as it got (CLIAuth shows that much).
type cliReady struct {
	gen     uint64
	login   *cliLogin
	path    string
	version string
	// status is `claude auth status` (statusRead: it was read).
	status     claudecli.Status
	statusRead bool
	// ignoreAPIKey: the runs go without the billing variables.
	ignoreAPIKey bool
	// env is the environment the runs start from: the one `claude auth
	// status` was read with (claudecli.CleanEnv applies the same cleaning
	// to it in Run).
	env []string
	// billingVars: the billing / routing variables of env that refused the
	// CLI (without IgnoreEnvAPIKey).
	billingVars []string
	// checkedAt: when the CLI was asked (a cached result: when it was read).
	checkedAt time.Time
	// probeFailed: `claude --version` or `claude auth status` could not be
	// run to the end for a reason that says nothing about the CLI (a crash,
	// a time-out, a failed start, a cancel): the preflight leaves no
	// verdict for CLIReady.
	probeFailed bool
}

// cliEnvBillingVars are the billing / routing variables the runs would get
// (none with IgnoreEnvAPIKey, which removes them).
func cliEnvBillingVars(r cliReady) []string {
	if r.ignoreAPIKey {
		return nil
	}
	return claudecli.BillingVarsIn(r.env)
}

// cliPreflight locates the CLI, checks the environment, its version and its
// sign-in, and returns it ready to run, or the error of the first check that
// failed (cli_errors.go) with what it found so far. Nothing here sends an
// inference request. fresh skips the cache (the result is cached all the
// same).
//
// Without IgnoreEnvAPIKey a billing / routing variable of the environment
// (claudecli.BillingVarsIn: an ANTHROPIC_* variable, CLAUDE_CODE_OAUTH_TOKEN,
// CLAUDE_CODE_USE_*) refuses the CLI at once, naming the variables: with
// one of them the CLI bills something other than the subscription, and Run
// would refuse to start anyway.
//
// Every preflight leaves its verdict for CLIReady (ready or not, and why),
// except one its ctx ended or whose probe failed for a passing reason
// (cliReady.probeFailed): those say nothing about the CLI, so a verdict
// already there stays as it is and none is made up.
//
// What it found is kept for CLIAuthCached unless its ctx ended (a cancelled
// preflight says nothing): also a probe that failed for a passing reason,
// which the settings page shows as it is (state error) until the next check.
func cliPreflight(ctx context.Context, providerID, providerName, role string, fresh bool) (cliReady, error) {
	gen := cliRT.generation()
	r, err := cliPreflightIn(ctx, providerID, providerName, role, fresh, gen)
	if err == nil || ctx.Err() == nil && !r.probeFailed {
		if err != nil && r.login == nil {
			// The executable disappeared or its billing environment changed
			// before an auth probe could run. Its old login no longer applies.
			cliRT.mu.Lock()
			if gen == cliRT.gen {
				cliRT.dropLimitsLocked(nil)
				cliRT.status = nil
			}
			cliRT.mu.Unlock()
		}
		cliRT.noteReady(providerID, gen, r.login, err)
	}
	if ctx.Err() == nil {
		cliRT.noteAuth(providerID, gen, r.login, cliAuthInfoOf(r, err))
	}
	return r, err
}

// cliProbeTransient: a probe's error that says nothing about the CLI — a
// cancel, a crash, a time-out or a failed start of `claude --version` /
// `claude auth status`, or an error that is not claudecli's (these are
// llm.cli.crashed, not permanent: cliPreflightError).
func cliProbeTransient(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ce *claudecli.Error
	if !errors.As(err, &ce) {
		return true
	}
	switch ce.Kind {
	case claudecli.KindCrashed, claudecli.KindTimeout, claudecli.KindIdleTimeout, claudecli.KindStartFailed:
		return true
	}
	return false
}

// cliPreflightIn is cliPreflight in generation gen (what it reads is cached
// only while the results have not been forgotten since gen).
func cliPreflightIn(ctx context.Context, providerID, providerName, role string, fresh bool, gen uint64) (cliReady, error) {
	rt := cliRT.runtime()
	override := ""
	if rt.PathOverride != nil {
		override = strings.TrimSpace(rt.PathOverride())
	}
	r := cliReady{checkedAt: cliNow(), gen: gen}
	path, err := claudecli.Locate(override)
	if err != nil {
		return r, cliPreflightError(providerID, providerName, role, err)
	}
	r.path, r.ignoreAPIKey, r.env = path, rt.ignoreAPIKey(providerID), os.Environ()
	if vars := cliEnvBillingVars(r); len(vars) > 0 {
		r.billingVars = vars
		return r, cliWrongBillingError(providerID, providerName, "", vars,
			"the environment sets "+strings.Join(vars, ", "))
	}
	e, err := cliRT.probeShared(ctx, r, gen, fresh)
	r.login = e.login
	if err != nil {
		r.probeFailed = cliProbeTransient(err)
		return r, cliPreflightError(providerID, providerName, role, err)
	}
	r.version, r.checkedAt = e.version, e.at
	if e.versionErr != nil {
		return r, cliPreflightError(providerID, providerName, role, e.versionErr)
	}
	r.status, r.statusRead = e.status, true
	if err := cliStatusError(providerID, providerName, e.status, cliNow()); err != nil {
		cliRT.forgetLogin(e.login) // a cached login may have expired before its TTL
		return r, err
	}
	return r, nil
}

// CLIAuthInfo is where the sign-in of a provider's Claude Code CLI stands
// (CLIAuth).
type CLIAuthInfo struct {
	// State is auth.state of the shared contract: "signed_in"; "none" (not
	// signed in); "expired"; "not_installed" (no CLI, only npm's launcher,
	// or a version below claudecli.MinVersion); "wrong_billing" (an API
	// key, a token, a cloud provider, or a billing / routing variable of the
	// environment); "error" (the CLI could not be asked).
	State string
	// Path is the executable found and Version its version ("" when the
	// preflight did not get that far).
	Path, Version string
	// Plan is the CLI's subscriptionType ("team", "pro", …; "" when not
	// reported) and ExpiresAt its loginExpiresAt (nil when not reported).
	Plan      string
	ExpiresAt *time.Time
	// BillingVars names the environment variables that refused the CLI
	// (State wrong_billing for that reason; never their values).
	BillingVars []string
	// Err is the coded error (llm.cli.*) when State is not signed_in. Its
	// param provider holds the provider id (CLIAuth has no name): a caller
	// that shows it puts the provider's name there.
	Err error
	// CheckedAt is when the CLI was asked (of a cached result: when it was
	// read).
	CheckedAt time.Time
}

// The values of CLIAuthInfo.State.
const (
	CLIAuthSignedIn     = "signed_in"
	CLIAuthNone         = "none"
	CLIAuthExpired      = "expired"
	CLIAuthNotInstalled = "not_installed"
	CLIAuthWrongBilling = "wrong_billing"
	CLIAuthError        = "error"
)

// CLIAuth runs the preflight of a provider's CLI — locate it, check the
// environment, its version and `claude auth status` — and says where its
// sign-in stands, for the settings page (its verdict is CLIReady's from
// then on). It waits for the CLI: settings.CredentialReady uses CLIReady,
// which does not. No inference request is sent and nothing of the plan is
// used. fresh asks the CLI again (the cached result is not read; the new
// one is kept). The account fields of `claude auth status` (e-mail,
// organization) are never read.
func CLIAuth(ctx context.Context, providerID string, fresh bool) CLIAuthInfo {
	r, err := cliPreflight(ctx, providerID, providerID, "", fresh)
	return cliAuthInfoOf(r, err)
}

// cliAuthInfoOf is what a preflight found, as CLIAuthInfo.
func cliAuthInfoOf(r cliReady, err error) CLIAuthInfo {
	info := CLIAuthInfo{State: cliAuthState(err), Path: r.path, Version: r.version,
		BillingVars: append([]string(nil), r.billingVars...), Err: err, CheckedAt: r.checkedAt}
	if len(info.BillingVars) == 0 {
		info.BillingVars = nil
	}
	if r.statusRead {
		info.Plan = cleanPlan(r.status.SubscriptionType)
		info.ExpiresAt = cloneTimePtr(r.status.LoginExpiresAt)
	}
	return info
}

// ---------- what the settings page shows (ccli-step4) ----------

// CLIAuthCached returns, without waiting and without running the CLI, what
// the last preflight of a provider found (CLIAuth's fields) — the account
// the settings page and the provider list show:
//
//   - ok false: nothing is known for the current settings — no preflight
//     of the provider ran to its end in this process, or its result was
//     forgotten since (InvalidateCLIStatus, ForgetCLIStatus, ConfigureCLI, a
//     run refused for a sign-in reason, as for CLIReady). A background check
//     is queued (CLIReady's: one at a time, a provider already queued or
//     being checked is not queued again), and OnCLIAuthChange's function is
//     told when it has found something.
//   - ok true: the last result, of any state (a probe that failed for a
//     passing reason is state error with llm.cli.crashed until the next
//     check). When it is older than CLIStatusTTL it is answered all the same
//     and a background check is queued, as CLIReady does.
//
// Every preflight leaves its result here (a request's, CLIAuth's, the
// background checks'), except one whose ctx ended. As in CLIAuthInfo, the
// param provider of Err holds the provider's id or name: a caller that
// shows it puts the provider's name there. The account fields of `claude
// auth status` (e-mail, organization) are never read, so never here.
func CLIAuthCached(providerID string) (CLIAuthInfo, bool) {
	s := cliRT
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.auths[providerID]
	if !ok || e.gen != s.gen {
		s.checkLocked(providerID)
		return CLIAuthInfo{}, false
	}
	now := cliNow()
	if at := e.info.CheckedAt; at.IsZero() || now.Sub(at) >= CLIStatusTTL || now.Before(at) {
		s.checkLocked(providerID)
	}
	return cloneCLIAuthInfo(e.info), true
}

// OnCLIAuthChange sets the function told the id of a provider whenever what
// CLIAuthCached answers for it may have changed: a preflight of it found
// something other than the one before (another state, executable, version,
// plan, expiry, billing variables or error), or found anything at all after
// the results were forgotten; and when a run of it was refused for a
// sign-in reason (CLIAuthCached then answers "not known" until the next
// check). The application refreshes the settings page on it (SSE "changed"
// provider_auth). f is called outside the wire's lock, in the goroutine of
// the preflight or the run, and must not block. nil removes it.
// Process-wide, like ConfigureCLI.
func OnCLIAuthChange(f func(providerID string)) {
	s := cliRT
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onAuth = f
}

// noteAuth keeps what a preflight of a provider found, read in generation
// gen (an entry of a later generation already there stays), and tells
// OnCLIAuthChange's function when it differs from the entry before.
func (s *cliRuntimeState) noteAuth(providerID string, gen uint64, login *cliLogin, info CLIAuthInfo) {
	s.mu.Lock()
	old, had := s.auths[providerID]
	if s.supersededLocked(gen, login) || (had && old.gen > gen) {
		s.mu.Unlock()
		return
	}
	if s.auths == nil {
		s.auths = map[string]cliAuthEntry{}
	}
	s.auths[providerID] = cliAuthEntry{info: cloneCLIAuthInfo(info), gen: gen}
	changed := !had || old.gen != gen || cliAuthKey(old.info) != cliAuthKey(info)
	f := s.onAuth
	s.mu.Unlock()
	if changed && f != nil {
		f(providerID)
	}
}

// cliAuthKey is what of a CLIAuthInfo the settings page shows: two infos
// with the same key look the same (CheckedAt, and the params that name the
// provider or the request, are left out: a request's preflight and a
// background check of the same CLI give the same key).
func cliAuthKey(i CLIAuthInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\x00%s\x00%s\x00%s\x00%s\x00", i.State, i.Path, i.Version, i.Plan, strings.Join(i.BillingVars, ","))
	if i.ExpiresAt != nil {
		b.WriteString(i.ExpiresAt.UTC().Format(time.RFC3339Nano))
	}
	b.WriteByte(0)
	var ce *model.CodedError
	if errors.As(i.Err, &ce) {
		params := map[string]any{}
		for k, v := range ce.Info.Params {
			switch k {
			case "provider", "role", "retries":
			default:
				params[k] = v
			}
		}
		j, _ := json.Marshal(params) // keys sorted
		b.WriteString(ce.Info.Code)
		b.Write(j)
	} else if i.Err != nil {
		b.WriteString("uncoded")
	}
	return b.String()
}

// cloneCLIAuthInfo is a copy that shares no slice or pointer with i (Err,
// immutable, is shared).
func cloneCLIAuthInfo(i CLIAuthInfo) CLIAuthInfo {
	c := i
	if i.BillingVars != nil {
		c.BillingVars = append([]string(nil), i.BillingVars...)
	}
	c.ExpiresAt = cloneTimePtr(i.ExpiresAt)
	return c
}

// cliAuthState is CLIAuthInfo.State of a preflight's error.
func cliAuthState(err error) string {
	if err == nil {
		return CLIAuthSignedIn
	}
	var ce *model.CodedError
	if !errors.As(err, &ce) {
		return CLIAuthError
	}
	switch ce.Info.Code {
	case CodeCLINotInstalled, CodeCLITooOld:
		return CLIAuthNotInstalled
	case CodeCLISignedOut:
		if expired, _ := ce.Info.Params["expired"].(bool); expired {
			return CLIAuthExpired
		}
		return CLIAuthNone
	case CodeCLIWrongBilling:
		return CLIAuthWrongBilling
	}
	return CLIAuthError
}

// rePlan is what a plan name of the CLI must look like to be passed on.
var rePlan = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,40}$`)

// cleanPlan returns the CLI's subscriptionType when it is a short
// identifier, else "".
func cleanPlan(s string) string {
	if rePlan.MatchString(s) {
		return s
	}
	return ""
}

// probeCLI runs `claude --version` and, for a version that is new enough,
// `claude auth status` with env (the cleaned environment the runs get). A
// failure to run either is returned; a version below the minimum is a
// result.
func probeCLI(ctx context.Context, path string, env []string) (cliStatusEntry, error) {
	v, err := claudecli.VersionEnv(ctx, path, env)
	if err != nil {
		return cliStatusEntry{}, err
	}
	e := cliStatusEntry{version: v}
	if err := claudecli.CheckVersion(v); err != nil {
		e.versionErr = err
		e.at = cliNow()
		return e, nil
	}
	st, err := claudecli.AuthStatus(ctx, path, env)
	if err != nil {
		return cliStatusEntry{}, err
	}
	e.status = st
	e.at = cliNow()
	return e, nil
}

// ---------- readiness without waiting (settings.CredentialReady) ----------

// cliReadyEntry is the last preflight's verdict for one provider.
type cliReadyEntry struct {
	ready bool
	// state is CLIAuthInfo.State of the verdict (for the log: a change is
	// logged once).
	state string
	at    time.Time
	// gen: the generation the preflight started in (fresh only while it is
	// the current one).
	gen uint64
}

// noteReady keeps a preflight's verdict (err nil: ready) for a provider,
// read in generation gen; a verdict of a later generation already there
// stays. A change of the provider's state is logged (the state and the
// code, never the CLI's path or output).
func (s *cliRuntimeState) noteReady(providerID string, gen uint64, login *cliLogin, err error) {
	e := cliReadyEntry{ready: err == nil, state: cliAuthState(err), at: cliNow(), gen: gen}
	s.mu.Lock()
	old, had := s.ready[providerID]
	if s.supersededLocked(gen, login) || (had && old.gen > gen) {
		s.mu.Unlock()
		return
	}
	if s.ready == nil {
		s.ready = map[string]cliReadyEntry{}
	}
	s.ready[providerID] = e
	s.mu.Unlock()
	if had && old.state == e.state {
		return
	}
	if e.ready {
		slog.Info("claude cli: ready", "provider", providerID)
		return
	}
	code := ""
	var ce *model.CodedError
	if errors.As(err, &ce) {
		code = ce.Info.Code
	}
	slog.Warn("claude cli: not ready", "provider", providerID, "state", e.state, "code", code)
}

// fresh reports whether a verdict is young enough (CLIStatusTTL) and of
// the current generation. Under mu.
func (s *cliRuntimeState) fresh(e cliReadyEntry) bool {
	now := cliNow()
	return e.gen == s.gen && now.Sub(e.at) < CLIStatusTTL && !now.Before(e.at)
}

// CLIReady reports, without waiting, whether the Claude Code CLI of a
// provider was ready to run at its last preflight: found, new enough,
// signed in with a subscription and not refused by a billing variable of
// the environment. It is the cli_login checker of settings.CredentialReady,
// which the scheduler and the API call on their paths, so it never runs
// the CLI itself:
//
//   - a verdict younger than CLIStatusTTL, not forgotten since
//     (InvalidateCLIStatus, ForgetCLIStatus, ConfigureCLI), is answered;
//   - an older or forgotten one is checked again in the background and
//     answered as true meanwhile, ready or not: a "not ready" that old may
//     no longer hold (the user signed in in a terminal, then selected
//     "重试"), and a request's own preflight decides — it costs nothing of
//     the plan, and when it fails the request waits again;
//   - without any verdict the answer is false, and the provider is checked
//     in the background.
//
// A preflight whose probe failed for a passing reason (a crash, a
// time-out, a failed start of the CLI, a cancel) leaves the verdict as it
// was (cliPreflight).
//
// Every preflight leaves its verdict here: a request's, CLIAuth's (the
// settings page), a run refused for a sign-in reason and the background
// checks. Those run one at a time, in one goroutine for every provider (a
// provider already queued or being checked is not queued again), read the
// cached result like a request does (CLIStatusTTL), send no inference
// request (`claude --version` and `claude auth status` only) and stop with
// CLIRuntime.Background.
func CLIReady(providerID string) bool {
	s := cliRT
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.ready[providerID]
	if !ok {
		s.checkLocked(providerID)
		return false
	}
	if !s.fresh(e) {
		s.checkLocked(providerID)
		return true
	}
	return e.ready
}

// WarmCLI queues a background check of each provider (CLIReady's), as if
// CLIReady had found no fresh verdict for it: the application's start, so
// that the first CredentialReady of a provider that uses the CLI already
// knows. Returns at once.
func WarmCLI(providerIDs ...string) {
	s := cliRT
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range providerIDs {
		if id != "" {
			s.checkLocked(id)
		}
	}
}

// WaitCLIBackground waits up to d for the background checks to end (the
// application's stop, after cancelling CLIRuntime.Background, which ends
// the check running and its processes) and reports whether they did.
func WaitCLIBackground(d time.Duration) bool {
	s := cliRT
	s.mu.Lock()
	done := s.bgDone
	s.mu.Unlock()
	if done == nil {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// checkLocked queues a background check of a provider and starts the
// goroutine that runs them when none runs. Under mu.
func (s *cliRuntimeState) checkLocked(providerID string) {
	if providerID == s.checking || s.pending[providerID] {
		return
	}
	if s.pending == nil {
		s.pending = map[string]bool{}
	}
	s.pending[providerID] = true
	if s.bgDone != nil {
		return // the running goroutine takes it
	}
	done := make(chan struct{})
	s.bgDone = done
	go s.checkLoop(done)
}

// checkLoop runs the queued checks one after the other until none is left
// or CLIRuntime.Background is done (what is queued then is dropped).
func (s *cliRuntimeState) checkLoop(done chan struct{}) {
	defer close(done)
	for {
		s.mu.Lock()
		ctx := s.rt.Background
		if ctx == nil {
			ctx = context.Background()
		}
		id := ""
		if ctx.Err() == nil {
			for p := range s.pending {
				id = p
				break
			}
		}
		if id == "" {
			s.pending, s.checking, s.bgDone = nil, "", nil
			s.mu.Unlock()
			return
		}
		delete(s.pending, id)
		s.checking = id
		s.mu.Unlock()
		_, _ = cliPreflight(ctx, id, id, "", false)
		s.mu.Lock()
		s.checking = ""
		s.mu.Unlock()
	}
}

// ---------- rate limits and paid overage ----------

type cliLimitsEntry struct {
	login  *cliLogin
	limits claudecli.Limits
	at     time.Time
}

// A path change or explicit recheck invalidates all CLI rows; a new auth
// probe invalidates the rows that shared the previous login on that path.
// Discarding display data never lifts a paid-overage pause.
func (s *cliRuntimeState) dropLimitsLocked(login *cliLogin) {
	for id, e := range s.limits {
		if login == nil || login == e.login {
			delete(s.limits, id)
			if f := s.rt.OnLimits; f != nil {
				f(id, "", nil, time.Time{})
			}
		}
	}
}

// noteCLILimits keeps a rate limit state the CLI reported for a provider
// and follows its paid overage: when the CLI says it is using overage and
// the provider does not allow it, the provider is paused (completeCLI
// refuses its next requests with a plan-limit error, reason overage), with
// the binding limit's reset time when the CLI gave one in the future;
// paused then reports it (the caller tells the API pool at once). The pause
// ends with InvalidateCLIStatus, with a later state that says overage is
// not in use, or when the one request let through (overageGate: after the
// reset time, or after AllowCLIOverageProbe) says so; if it still draws on
// overage, the provider is paused again (a new pause: no check allowed,
// until the next reset). A state that does not say either way changes
// nothing.
func (r cliReady) noteCLILimits(providerID string, l *claudecli.Limits) (paused bool, until time.Time) {
	v := r.noteCLIOverage(providerID, l, cliAdmitCurrent)
	return v.paused, v.until
}

// cliOverageVerdict is what one answer's rate limit state did to a
// provider's pause for paid overage (noteCLIOverage).
type cliOverageVerdict struct {
	stale bool // this attempt preceded a later clearance
	// paused: this answer paused the provider (a new pause, or a renewed one
	// after its probe still drew on overage); the API pool is told.
	paused bool
	// held: a pause this answer could not decide holds — it began after the
	// attempt was admitted, so the answer is older news than the pause
	// (cliOverage.seq). Neither lifted nor renewed; nothing to tell the pool.
	held bool
	// until: the reset time of the pause (paused or held; zero: none).
	until time.Time
}

// noteCLIOverage is noteCLILimits for an attempt admitted under the pause
// admitted (overageAdmission: 0 = the provider was not paused; or
// cliAdmitCurrent). The state of an attempt admitted before the provider's
// pause began is kept from all of it: the pause, the cached limits and
// OnLimits (the verdict says the pause holds).
func (r cliReady) noteCLIOverage(providerID string, l *claudecli.Limits, admitted uint64) cliOverageVerdict {
	if l == nil {
		return cliOverageVerdict{}
	}
	s := cliRT
	allow := s.runtime().allowOverage(providerID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, paused := s.overage[providerID]; !paused && admitted != cliAdmitCurrent && admitted != s.cleared[providerID] {
		return cliOverageVerdict{stale: true}
	}
	if !s.currentLoginLocked(r.login) || s.status[r.login.key].at.IsZero() {
		// A late report of spending can still require a pause. Never import
		// its reset time into the new account or change an existing pause.
		if o, paused := s.overage[providerID]; paused {
			return cliOverageVerdict{held: !allow && l.Overage.Known, until: o.until}
		}
		if !l.Overage.InUse {
			return cliOverageVerdict{}
		}
		return s.applyOverageLocked(providerID, &claudecli.Limits{Overage: l.Overage}, allow, admitted)
	}
	if o, ok := s.overage[providerID]; ok && admitted != cliAdmitCurrent && admitted != o.seq {
		// Sent before this pause began: older news than the state the pause
		// came with. Besides leaving the pause as it is (applyOverageLocked),
		// it replaces neither the cached limits nor what OnLimits last got
		// (review finding 4, 2026-11-28).
		return s.applyOverageLocked(providerID, l, allow, admitted)
	}
	if s.limits == nil {
		s.limits = map[string]cliLimitsEntry{}
	}
	at := cliNow()
	s.limits[providerID] = cliLimitsEntry{login: r.login, limits: cloneCLILimits(*l), at: at}
	if f := s.rt.OnLimits; f != nil {
		f(providerID, cleanPlan(r.status.SubscriptionType), l, at)
	}
	return s.applyOverageLocked(providerID, l, allow, admitted)
}

func (s *cliRuntimeState) applyOverageLocked(providerID string, l *claudecli.Limits, allow bool, admitted uint64) cliOverageVerdict {
	if !l.Overage.Known {
		return cliOverageVerdict{}
	}
	if o, ok := s.overage[providerID]; ok && admitted != cliAdmitCurrent && admitted != o.seq {
		// Sent before this pause began: it neither ends the confirmed pause
		// nor resets its probe, the user's check or its reset time.
		return cliOverageVerdict{held: !allow, until: o.until}
	}
	switch {
	case l.Overage.InUse && !allow:
		if s.overage == nil {
			s.overage = map[string]cliOverage{}
		}
		var until time.Time
		if t := cliBindingReset(l); t != nil && t.After(cliNow()) {
			until = t.UTC()
		}
		s.nextPauseSeq++
		s.overage[providerID] = cliOverage{until: until, seq: s.nextPauseSeq}
		s.notifyOverageLocked()
		return cliOverageVerdict{paused: true, until: until}
	case !l.Overage.InUse:
		if _, ok := s.overage[providerID]; ok {
			s.nextPauseSeq++
			if s.cleared == nil {
				s.cleared = make(map[string]uint64)
			}
			s.cleared[providerID] = s.nextPauseSeq
			delete(s.overage, providerID)
			s.notifyOverageLocked()
		}
	}
	return cliOverageVerdict{}
}

// cliBindingReset is when the binding limit of a rate limit state resets:
// the top-level time, else the window whose ID is the limit's type; nil
// when the CLI gave neither.
func cliBindingReset(l *claudecli.Limits) *time.Time {
	if l.ResetsAt != nil {
		return cloneTimePtr(l.ResetsAt)
	}
	for _, w := range l.Windows {
		if l.Type != "" && w.ID == l.Type {
			return cloneTimePtr(w.ResetsAt)
		}
	}
	return nil
}

// cloneCLILimits is a deep copy (the snapshot shares nothing with a caller).
func cloneCLILimits(l claudecli.Limits) claudecli.Limits {
	c := l
	c.ResetsAt = cloneTimePtr(l.ResetsAt)
	if l.Windows != nil {
		c.Windows = make([]claudecli.Window, len(l.Windows))
		for i, w := range l.Windows {
			w.ResetsAt = cloneTimePtr(w.ResetsAt)
			if w.Utilization != nil {
				u := *w.Utilization
				w.Utilization = &u
			}
			c.Windows[i] = w
		}
	}
	return c
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	c := *t
	return &c
}
