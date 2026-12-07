// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

// The account usage of the subscription providers (oai-step7, task brief
// oai-brief-6 T7a; design 4.5): the snapshot service (internal/planusage)
// with the Codex-compatible track's source (internal/codexusage over the
// sign-in manager), the passive values of each answer's headers
// (llm.HTTPClient.SetPlanUsageLoginBinder → BindForLogin), and when to ask:
//
//   - the settings page or the resource bar opens the account (GET
//     .../account: the API asks, without force), "重新查询" (force), after a
//     reset credit was used (the API);
//   - every usagePollInterval while the provider has running jobs, and once
//     after its last running job ended (usageActivity, here).
//
// Nothing asks while no job runs and no page looks. OnCodexLogin calls
// AdoptLogin with the confirmed lifetime. A replacement login gets a fresh
// entry and can publish passive values at once. The API calls Forget on
// sign-out, deletion and switching the type off. Changes reach the pages
// as SSE "changed" provider_usage (the provider's id).
//
// Using a reset credit is not here: only the API's consume route does it,
// for the user's own click.

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/codexauth"
	"lectureflow/internal/codexusage"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// changedProviderUsage is the SSE "changed" kind of a provider's account
// usage snapshot (id: the provider's id).
const changedProviderUsage = "provider_usage"

// usagePollInterval: how often the usage of a provider with running jobs is
// read (design 4.5).
const usagePollInterval = 5 * time.Minute

// usageQueryTimeout bounds one query the wiring starts.
const usageQueryTimeout = time.Minute

// usageQueryFloor is the shortest time between two queries this wiring
// starts for one provider, ticks and ends of jobs together (R115): the
// poll interval, less a little for the ticker's jitter.
const usageQueryFloor = usagePollInterval - 10*time.Second

// codexUsageAuth is codexusage.Auth over the sign-in manager, for one
// provider. Its errors are the manager's (*subauth.Error: NeedsUser).
type codexUsageAuth struct {
	m  *subauth.Manager
	id string
}

func (a codexUsageAuth) Token(ctx context.Context) (string, error) { return a.m.Token(ctx, a.id) }
func (a codexUsageAuth) Rejected(ctx context.Context, token string) (string, error) {
	return a.m.Rejected(ctx, a.id, token)
}
func (a codexUsageAuth) AccountID(ctx context.Context) (string, error) {
	return a.m.AccountID(ctx, a.id)
}

func (a codexUsageAuth) LoginMarker(ctx context.Context) (<-chan struct{}, error) {
	return a.m.CodexLoginMarker(ctx, a.id)
}
func (a codexUsageAuth) RequestCredentials(ctx context.Context, login <-chan struct{}, rejected string) (codexauth.RequestCredentials, error) {
	return a.m.CodexRequestCredentials(ctx, a.id, login, rejected)
}

var _ codexusage.SessionAuth = codexUsageAuth{}

// codexClients are the account clients of the codex_compat providers, one
// per provider, made on first use (each asks the sign-in manager for that
// provider's token and account id at every request, so it stays right
// across a new sign-in).
type codexClients struct {
	subs    func() *subauth.Manager
	version string
	adjust  func(*codexusage.Options) // tests: a fake server's Transport
	mu      sync.Mutex
	m       map[string]*codexusage.Client
}

// get is p's client (nil for a provider whose type has no reset credits or
// account usage of this track, or before the manager exists).
func (c *codexClients) get(p model.Provider) *codexusage.Client {
	if p.Caps().Auth != model.AuthOAuthCodex || c.subs() == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cl := c.m[p.ID]; cl != nil {
		return cl
	}
	o := codexusage.Options{Auth: codexUsageAuth{m: c.subs(), id: p.ID}, UserAgent: codexusage.UserAgent(c.version), Logger: slog.Default()}
	if c.adjust != nil {
		c.adjust(&o)
	}
	cl := codexusage.New(o)
	if c.m == nil {
		c.m = map[string]*codexusage.Client{}
	}
	c.m[p.ID] = cl
	return cl
}

// source is the planusage source of a codex_compat provider: its client,
// only while the provider is signed in and its risk notice is confirmed
// here (otherwise there is no account to read: nothing is asked, and no
// failure is recorded for it).
func (c *codexClients) source(set *settings.Service) planusage.SourceFunc {
	return func(p model.Provider) (planusage.Source, bool) {
		subs := c.subs()
		if subs == nil {
			return nil, false
		}
		if ok, err := set.ExperimentalAcked(p.Type); err != nil || !ok {
			return nil, false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		login, err := subs.CodexLoginMarker(ctx, p.ID)
		if err != nil || login == nil {
			return nil, false
		}
		cl := c.get(p)
		if cl == nil {
			return nil, false
		}
		return signedInUsageSource{cl, login}, true
	}
}

// This lookup never follows a replacement login, including during a renewal.
type signedInUsageSource struct {
	cl    *codexusage.Client
	login <-chan struct{}
}

func (s signedInUsageSource) Usage(ctx context.Context) (model.PlanUsage, error) {
	return s.cl.Usage(codexusage.WithCreditLogin(ctx, s.login))
}

// newPlanUsage builds the snapshot service: the Codex-compatible track's
// source, SSE provider_usage for each change.
func newPlanUsage(set *settings.Service, hub *api.Hub, clients *codexClients) *planusage.Service {
	return planusage.New(planusage.Options{
		Sources:  map[string]planusage.SourceFunc{model.AuthOAuthCodex: clients.source(set)},
		Logger:   slog.Default(),
		OnChange: func(providerID string) { hub.Changed(changedProviderUsage, providerID) },
	})
}

// usageQuerier is what usageActivity needs of planusage.Service.
type usageQuerier interface {
	Refresh(ctx context.Context, p model.Provider, force bool) (model.PlanUsage, error)
}

// usageActivity follows actively queryable providers with running jobs (the
// scheduler's job events, sched.Events.Job) and reads their usage every
// usagePollInterval while they do, and once after the last one ended.
// Without running jobs it asks nothing.
type usageActivity struct {
	q         usageQuerier
	providers func(id string) (model.Provider, bool)
	roleOf    func(role string) (model.LLMSnapshot, error) // a course job's provider (settings.RoleTarget)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	now func() time.Time // the floor between two of its queries (tests: a fake clock)

	mu      sync.Mutex
	byJob   map[string]string          // running job id → provider id
	running map[string]map[string]bool // provider id → its running job ids
	asked   map[string]time.Time       // provider id → when it last asked (usageQueryFloor)
}

func newUsageActivity(q usageQuerier, set *settings.Service) *usageActivity {
	ctx, cancel := context.WithCancel(context.Background())
	return &usageActivity{q: q, providers: set.Provider, roleOf: set.RoleTarget, ctx: ctx, cancel: cancel, now: time.Now,
		byJob: map[string]string{}, running: map[string]map[string]bool{}, asked: map[string]time.Time{}}
}

// Job takes a job event: a running LLM job of an actively queryable provider is
// counted; when a provider's last running job leaves "running" (done,
// failed, cancelled, queued again to wait), its usage is read once —
// unless this wiring asked within usageQueryFloor (R115: a provider that
// runs one job at a time ends a job at every stage).
func (a *usageActivity) Job(j model.Job) {
	role := model.RoleOfStage(j.Stage)
	if role == "" {
		return
	}
	a.mu.Lock()
	pid, known := a.byJob[j.ID]
	if j.Status == model.StatusRunning {
		if !known {
			if p, ok := a.providerOf(j, role); ok {
				a.byJob[j.ID] = p
				if a.running[p] == nil {
					a.running[p] = map[string]bool{}
				}
				a.running[p][j.ID] = true
			}
		}
		a.mu.Unlock()
		return
	}
	var ended string
	if known {
		delete(a.byJob, j.ID)
		delete(a.running[pid], j.ID)
		if len(a.running[pid]) == 0 {
			delete(a.running, pid)
			ended = pid
		}
	}
	a.mu.Unlock()
	if ended != "" {
		a.refresh(ended)
	}
}

// providerOf returns the job's provider only when it supports active usage
// queries. Course jobs without a snapshot use the role's current provider.
func (a *usageActivity) providerOf(j model.Job, role string) (string, bool) {
	id := ""
	if snap, ok := model.ParseLLMSnapshot(j.ConfigSnapshot); ok {
		id = snap.ProviderID
	} else if a.roleOf != nil {
		if t, err := a.roleOf(role); err == nil {
			id = t.ProviderID
		}
	}
	p, ok := a.providers(id)
	if !ok || !p.Caps().CanQueryPlanUsage() {
		return "", false
	}
	return id, true
}

// busy is the providers with running jobs.
func (a *usageActivity) busy() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.running))
	for id := range a.running {
		out = append(out, id)
	}
	return out
}

// poll reads the usage of every provider with running jobs (one tick).
func (a *usageActivity) poll() {
	for _, id := range a.busy() {
		a.refresh(id)
	}
}

// refresh reads one provider's usage in the background (without force:
// planusage does not ask again within its MinInterval), at most once per
// usageQueryFloor for the ticks and the ends of jobs together.
func (a *usageActivity) refresh(id string) {
	p, ok := a.providers(id)
	if !ok || !p.Caps().CanQueryPlanUsage() || a.ctx.Err() != nil {
		return
	}
	now := a.now()
	a.mu.Lock()
	if last, ok := a.asked[id]; ok {
		if d := now.Sub(last); d >= 0 && d < usageQueryFloor {
			a.mu.Unlock()
			return
		}
	}
	a.asked[id] = now
	a.mu.Unlock()
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		ctx, cancel := context.WithTimeout(a.ctx, usageQueryTimeout)
		defer cancel()
		_, _ = a.q.Refresh(ctx, p, false)
	}()
}

// start polls every usagePollInterval until stop.
func (a *usageActivity) start() {
	t := time.NewTicker(usagePollInterval)
	a.run(t.C, t.Stop)
}

// run polls on every tick until stop (then stopTick).
func (a *usageActivity) run(tick <-chan time.Time, stopTick func()) {
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer stopTick()
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-tick:
				a.poll()
			}
		}
	}()
}

// stop ends the polling and the queries it started (waiting at most wait).
func (a *usageActivity) stop(wait time.Duration) {
	a.cancel()
	done := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wait):
		slog.Warn("graceful stop: did not end in time", "what", "account usage queries")
	}
}

// usageEvents passes the scheduler's events on to the hub and its job
// events to usageActivity as well.
type usageEvents struct {
	*api.Hub
	act *usageActivity
}

func (e usageEvents) Job(j model.Job) {
	e.Hub.Job(j)
	e.act.Job(j)
}

// stopPlanUsage takes the snapshot service out of the LLM client and closes
// it (its queries are cancelled), after the polling stopped.
func (a *App) stopPlanUsage(wait time.Duration) {
	if a.usageAct != nil {
		a.usageAct.stop(wait)
	}
	if a.llm != nil {
		a.llm.SetPlanUsageBinder(nil)
	}
	if a.PlanUsage != nil {
		a.PlanUsage.Close()
	}
}
