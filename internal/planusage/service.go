// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"sync"
	"time"

	"lectureflow/internal/model"
)

// Source reads one provider's account usage as the service reports it.
// Errors that carry a code implement Info() model.ErrorInfo (or are a
// *model.CodedError); their text must not hold a token or an account id.
type Source interface {
	Usage(ctx context.Context) (model.PlanUsage, error)
}

// SourceFunc gives the Source of a provider; ok is false when the provider
// has no account usage to read (the service keeps no snapshot for it then).
type SourceFunc func(p model.Provider) (Source, bool)

// Options configure a Service.
type Options struct {
	// Sources by model.ProviderCaps.Auth (model.AuthOAuthCodex, …).
	Sources map[string]SourceFunc
	// Now (nil = time.Now): the MinInterval checks and the FetchedAt of an
	// answer that has none.
	Now func() time.Time
	// Logger (nil = slog.Default()): failed queries, by provider id and code.
	Logger *slog.Logger
	// MinInterval: a query that ran within it is not repeated by a Refresh
	// without force (0 = DefaultMinInterval).
	MinInterval time.Duration
	// OnChange is called after a provider's snapshot or error changed
	// (also when it was dropped). It runs in a goroutine of the service,
	// one call at a time, and may call back into the service.
	OnChange func(providerID string)
}

// DefaultMinInterval is Options.MinInterval's default.
const DefaultMinInterval = 30 * time.Second

// ForceMinInterval is the shortest time between two queries of a provider
// even with force (the user clicking "重新查询" twice in a row).
const ForceMinInterval = 5 * time.Second

// fetchTimeout bounds one query (the source's own timeouts are shorter).
const fetchTimeout = time.Minute

// closeWait bounds how long Close waits for the queries in progress.
const closeWait = 5 * time.Second

// Errors of Refresh.
var (
	// ErrNoSource: the provider's sign-in kind registers no source, or the
	// source has nothing to read for this provider.
	ErrNoSource = errors.New("planusage: the provider has no account usage to read")
	// ErrClosed: the service was closed.
	ErrClosed = errors.New("planusage: closed")
)

// CodeUnavailable is LastError's code for a failure whose error carries no
// code of its own.
const CodeUnavailable = "planusage.unavailable"

// ErrorCodes lists the codes this package defines (none has params).
var ErrorCodes = []string{CodeUnavailable}

// Service is the in-memory store of the providers' account usage. Safe for
// concurrent use.
type Service struct {
	o      Options
	ctx    context.Context // the queries' parent: cancelled by Close
	cancel context.CancelFunc

	mu              sync.Mutex
	m               map[string]*entry
	epochs          map[string]uint64 // changes even when Reset finds no entry
	gen             uint64            // the last entry generation handed out
	closed          bool              // Close has begun
	pending         map[string]bool   // providers whose OnChange is due
	gone            map[string]bool   // forgotten: Note is dropped until an active answer
	wake            chan struct{}     // wakes the notifier (buffer 1)
	selectSlots     chan struct{}     // bounds detached source factories
	queries         sync.WaitGroup    // queries in progress
	callbackRunning bool              // an admitted OnChange may itself call Close
	done            chan struct{}     // closed when the notifier ended

	forgottenLogin map[string]<-chan struct{} // bounds the next active read after Forget
}

// entry is one provider's state (s.mu).
type entry struct {
	login        <-chan struct{}  // native lifetime when supplied by an OAuth source
	validUntil   <-chan struct{}  // login closure that expires this entry, retained across Forget
	gen          uint64           // a query started for another generation is dropped
	base         model.PlanUsage  // full active answer, or the snapshot retained by Expire
	usage        model.PlanUsage  // published snapshot, valid when has
	notes        passiveReports   // passive fields observed since the last active answer or Expire
	has          bool             // an answer (active or passive) arrived
	lastErr      *model.ErrorInfo // the last active query's failure; nil after a success
	attempt      time.Time        // when the last active query started (zero: none)
	flight       *flight          // the running query
	next         *flight          // one requested refresh after Expire, owned by the service
	epoch        uint64           // raised by Expire: a query of an older epoch is not joined
	activeSerial uint64           // latest successful active request's boundary for bound observations
	serial       uint64           // breaks ties for passive requests started at the same instant
}

// A source factory may reenter Refresh. Bound concurrent selections without
// holding a cache lock or forcing that caller to join its own lookup.
type selection struct {
	request context.Context
	done    chan struct{}
	epoch   uint64
	force   bool
	flight  *flight
	usage   model.PlanUsage
	err     error
}

// flight is one active query; its result is set before done is closed.
type flight struct {
	serial  uint64
	request context.Context
	done    chan struct{}
	src     Source
	epoch   uint64
	usage   model.PlanUsage
	err     error
}

// New returns a Service. It does no I/O.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.MinInterval <= 0 {
		o.MinInterval = DefaultMinInterval
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{o: o, ctx: ctx, cancel: cancel, m: map[string]*entry{}, epochs: map[string]uint64{}, pending: map[string]bool{},
		gone: map[string]bool{}, forgottenLogin: make(map[string]<-chan struct{}),
		wake: make(chan struct{}, 1), done: make(chan struct{}), selectSlots: make(chan struct{}, 32)}
	go s.notifier()
	return s
}

// Get is the provider's last known usage (a copy); ok is false when nothing
// is known (never answered, or forgotten). It only reads memory.
func (s *Service) Get(providerID string) (model.PlanUsage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[providerID].visibleSnapshot()
}

// LastError is the coded error of the provider's last active query when it
// failed (a copy; nil when it succeeded, none ran, or it was forgotten).
func (s *Service) LastError(providerID string) *model.ErrorInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.m[providerID]; e.live() && e.lastErr != nil {
		return cloneInfo(e.lastErr)
	}
	return nil
}

// Refresh queries the provider's usage now, unless a query ran within
// MinInterval (ForceMinInterval with force): then it returns what is known
// without asking. A query already running for the provider is joined. ctx
// bounds only this caller's wait (the query goes on and its result is kept).
// It returns the provider's snapshot afterwards (Available false when
// nothing is known) and the query's error; a failure keeps the previous
// answer, Stale, and is also LastError. ErrNoSource when the provider has
// no usage to read, ErrClosed after Close.
func (s *Service) Refresh(ctx context.Context, p model.Provider, force bool) (model.PlanUsage, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return model.PlanUsage{}, ErrClosed
	}
	selectSource := s.o.Sources[p.Caps().Auth]
	if selectSource == nil || p.ID == "" {
		s.mu.Unlock()
		return model.PlanUsage{}, ErrNoSource
	}
	// The source factory can capture credentials and call back into the service.
	// Pin this sign-in and reset epoch before letting it run outside the lock.
	if ctx.Value(entryPinKey{}) != nil && !s.pinnedLocked(ctx, p.ID) {
		s.mu.Unlock()
		return model.PlanUsage{}, context.Canceled
	}
	e := s.entry(p.ID)
	epoch := e.epoch
	s.mu.Unlock()
	select {
	case s.selectSlots <- struct{}{}:
	case <-ctx.Done():
		return model.PlanUsage{}, ctx.Err()
	case <-s.ctx.Done():
		return model.PlanUsage{}, ErrClosed
	}
	s.mu.Lock()
	if s.closed || !e.live() || s.m[p.ID] != e || e.epoch != epoch {
		s.mu.Unlock()
		<-s.selectSlots
		return model.PlanUsage{}, context.Canceled
	}
	pick := &selection{done: make(chan struct{}), epoch: epoch, force: force, request: context.WithoutCancel(ctx)}
	s.queries.Add(1)
	login := e.login
	s.mu.Unlock()
	go s.selectFlight(p, e, pick, login, selectSource)
	wait := func(done <-chan struct{}) error {
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-s.ctx.Done():
			return context.Canceled
		}
	}
	cancelled := func(err error) (model.PlanUsage, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.closed && s.m[p.ID] == e {
			return e.snapshot(), err
		}
		return model.PlanUsage{}, err
	}
	if err := wait(pick.done); err != nil {
		return cancelled(err)
	}
	if pick.flight == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || !e.live() || s.m[p.ID] != e || e.epoch != epoch {
			return model.PlanUsage{}, context.Canceled
		}
		return clone(pick.usage), pick.err
	}
	f := pick.flight
	if err := wait(f.done); err != nil {
		return cancelled(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !e.live() || s.m[p.ID] != e {
		return model.PlanUsage{}, context.Canceled
	}
	if e.epoch != epoch {
		return clone(f.usage), context.Canceled
	}
	return clone(f.usage), f.err
}

func (s *Service) selectFlight(p model.Provider, e *entry, pick *selection, login <-chan struct{}, selectSource SourceFunc) {
	defer s.queries.Done()
	defer close(pick.done)
	defer func() { <-s.selectSlots }()
	var src Source
	var ok bool
	for {
		src, ok = selectSource(p)
		s.mu.Lock()
		if s.closed || !e.live() || s.m[p.ID] != e || pick.epoch != e.epoch {
			s.mu.Unlock()
			pick.err = context.Canceled
			return
		}
		if e.login == login {
			break
		}
		// The empty entry was adopted during selection. Its pin is still
		// current, but the factory may have captured the previous credentials.
		login = e.login
		s.mu.Unlock()
	}
	defer s.mu.Unlock()
	if !ok || src == nil {
		pick.err = ErrNoSource
		return
	}
	f := e.flight
	switch {
	case f == nil:
		floor := s.o.MinInterval
		if pick.force {
			floor = ForceMinInterval
		}
		now := s.o.Now()
		if d := now.Sub(e.attempt); !e.attempt.IsZero() && d >= 0 && d < floor {
			pick.usage = e.snapshot()
			if e.lastErr != nil {
				pick.err = &model.CodedError{Info: *cloneInfo(e.lastErr)}
			}
			return
		}
		f = &flight{done: make(chan struct{}), src: src, epoch: pick.epoch, request: pick.request}
		s.startLocked(p.ID, e, f, now)
	case f.epoch != pick.epoch:
		if e.next == nil {
			e.next = &flight{done: make(chan struct{}), src: src, epoch: pick.epoch, request: pick.request}
		}
		f = e.next
	}
	pick.flight = f
}

// Pin scopes a local follow-up to the current cache entry, excluding later
// logins but accepting expiration of this login's usage. The pin is private.
type entryPinKey struct{}
type entryPin struct {
	id string
	e  *entry
}

func (s *Service) Pin(ctx context.Context, id string) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	var e *entry
	if !s.closed && id != "" {
		e = s.entry(id)
	}
	return context.WithValue(ctx, entryPinKey{}, entryPin{id, e})
}
func (s *Service) pinnedLocked(ctx context.Context, id string) bool {
	pin, ok := ctx.Value(entryPinKey{}).(entryPin)
	return !s.closed && ok && pin.id == id && pin.e.live() && s.m[id] == pin.e
}

// IfCurrent performs a short non-reentrant observation/action in the pinned
// generation. It serializes with lifecycle changes and never opens a source.
func (s *Service) IfCurrent(ctx context.Context, id string, action func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.pinnedLocked(ctx, id) {
		return false
	}
	if action != nil {
		action()
	}
	return true
}
func (s *Service) ExpireCurrent(ctx context.Context, id string) bool {
	return s.IfCurrent(ctx, id, func() { s.expireLocked(id) })
}

// Expire says that the provider's snapshot is out of date (a reset credit
// was used): the next Refresh asks the source whatever the intervals, and
// does not join a query that started before. The snapshot itself stays
// until that answer replaces it.
func (s *Service) Expire(providerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked(providerID)
}
func (s *Service) expireLocked(providerID string) {
	if e := s.m[providerID]; e != nil {
		e.attempt = time.Time{}
		e.epoch++
		e.base = e.usage
		e.notes = passiveReports{}
		e.cancelNext()
	}
}

// cancelNext releases the waiters of a batch invalidated before it ran (s.mu held).
func (e *entry) cancelNext() {
	if e.next != nil {
		e.next.err = context.Canceled
		close(e.next.done)
		e.next = nil
	}
}

// Note takes a passive usage report for the current sign-in. Fields retain
// their individual observation times. The timestamp and Stale flag of an
// active snapshot still describe its last active answer. Forget seals Note
// until a new successful active query. Use BindNote for in-flight requests.
func (s *Service) Note(providerID string, u model.PlanUsage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || providerID == "" || s.gone[providerID] {
		return
	}
	if e := s.entry(providerID); e.live() {
		s.noteLocked(providerID, e, u, reportTime{})
	}
}

// BindNote returns a passive usage receiver for the current sign-in. Forget
// and Reset invalidate it, even if its first answer has yet to arrive. An
// intervening Expire also invalidates a request made before the credit reset.
// A closed service or a provider that cannot accept usage has no receiver.
func (s *Service) BindNote(providerID string) func(model.PlanUsage) {
	note, _ := s.Bind(providerID)
	return note
}

// Bind is BindNote with a check of the binding, for a caller that binds
// before it knows which sign-in it acts for (a request that reads its
// credentials next). stale reports whether BindNote would now give another
// receiver than note: a login change, Forget, Reset, ClearPassive or Expire
// invalidated note, or the seal of a forgotten provider (which has no
// receiver) was lifted. The caller then binds again. Close makes nothing
// stale: no receiver can be had any more. Both are nil when none ever can
// (a closed service, no provider id).
func (s *Service) Bind(providerID string) (note func(model.PlanUsage), stale func() bool) {
	return s.bind(providerID, nil)
}

// BindForLogin binds an admitted Codex request's observations to its exact
// local lifetime. A missing or retired lifetime cannot publish or unseal a
// forgotten provider. Bind remains available for sources without a lifetime.
func (s *Service) BindForLogin(providerID string, expected <-chan struct{}) (note func(model.PlanUsage), stale func() bool) {
	if expected == nil {
		return nil, nil
	}
	return s.bind(providerID, expected)
}

func (s *Service) bind(providerID string, expected <-chan struct{}) (note func(model.PlanUsage), stale func() bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || providerID == "" || loginEnded(expected) {
		return nil, nil
	}
	if s.gone[providerID] {
		return nil, func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return !s.closed && !s.gone[providerID]
		}
	}
	var bound *entry
	if expected == nil {
		bound = s.entry(providerID) // provider-only receiver
	} else {
		if e := s.m[providerID]; e != nil && e.login != nil && e.login != expected && e.live() {
			return nil, nil // an attempt is not a notification replacing another live login
		}
		bound = s.adoptLoginLocked(providerID, expected)
	}
	gen, epoch, login := bound.gen, bound.epoch, bound.login
	bound.serial++
	stamp := reportTime{started: s.o.Now(), serial: bound.serial}
	// live is the provider's entry when it is still the bound sign-in and
	// reset epoch (s.mu held).
	live := func() *entry {
		if e := s.m[providerID]; e.live() && e.gen == gen && e.epoch == epoch && e.login == login {
			return e
		}
		return nil
	}
	note = func(u model.PlanUsage) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if e := live(); !s.closed && e != nil {
			s.noteLocked(providerID, e, u, stamp)
		}
	}
	stale = func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.closed && live() == nil
	}
	return note, stale
}

func (s *Service) noteLocked(providerID string, e *entry, u model.PlanUsage, stamp reportTime) {
	if u.FetchedAt.IsZero() {
		u.FetchedAt = s.o.Now()
	}
	stamp.observed = u.FetchedAt
	if stamp.serial == 0 {
		stamp.started = stamp.observed // direct synchronous report
	}
	active := e.has && !e.usage.Passive
	if active && (u.FetchedAt.Before(e.usage.FetchedAt) || stamp.serial != 0 && stamp.serial <= e.activeSerial) {
		return
	}
	u = clone(u)
	if c := u.Credits; c != nil && c.UnlimitedOmitted {
		if previous := e.usage.Credits; previous != nil {
			c.Unlimited = previous.Unlimited
		}
		c.UnlimitedOmitted = false
	}
	if !e.live() {
		return // the lifetime may have closed while the report was being prepared
	}
	accepted := e.notes.record(u, stamp)
	if e.has && !accepted && (e.usage.Available || !u.Available) {
		return
	}
	next := e.notes.apply(e.base)
	next.Available = next.Available || u.Available || e.usage.Available
	if active {
		next.Stale = e.usage.Stale
	} else {
		next.Passive, next.Stale = true, false
		next.FetchedAt = e.usage.FetchedAt
		if !e.has || u.FetchedAt.After(next.FetchedAt) {
			next.FetchedAt = u.FetchedAt
		}
	}
	if e.has && reflect.DeepEqual(e.usage, next) {
		return
	}
	e.usage, e.has = next, true
	s.notifyLocked(providerID)
}

// AdoptLogin makes the confirmed sign-in visible to the cache. A delayed
// notification for a closed lifetime can neither attach to nor clear another
// generation. A cold store load may complete during an empty cache lookup.
func (s *Service) AdoptLogin(id string, login <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || id == "" || login == nil || loginEnded(login) {
		return
	}
	s.adoptLoginLocked(id, login)
}

// A cold lookup can confirm the login on its existing pin before dispatch.
// Once a query has started, its result and retry interval belong to its source.
func (s *Service) adoptLoginLocked(id string, login <-chan struct{}) *entry {
	e := s.m[id]
	if e != nil && e.login == login {
		return e
	}
	if e == nil || e.login != nil || s.gone[id] || e.has || e.flight != nil || e.next != nil ||
		e.lastErr != nil || !e.attempt.IsZero() {
		s.dropLocked(id, false)
		e = s.entry(id)
	} else {
		// An empty entry can be adopted in place, but its former sign-out
		// binding must no longer own this provider generation.
		s.epochs[id]++
	}
	e.login, e.validUntil = login, login
	return e
}

func (e *entry) live() bool { return e != nil && !loginEnded(e.validUntil) }

// A nil lifetime is the existing provider-only cache, not a closed login.
func loginEnded(login <-chan struct{}) bool {
	select {
	case <-login:
		return true
	default:
		return false
	}
}

// Forget drops the provider's snapshot and error; the result of a query
// running for it is dropped as well, and so are passive values (Note)
// until its next successful active query, which only a signed-in account
// gives. Pages are told (OnChange) when there was anything.
func (s *Service) Forget(providerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked(providerID, true)
}

// BindForget captures the provider epoch before a conditional sign-out without
// creating an entry. On success, its caller drops the old generation, even
// if the cache entry appeared later. Adoption and Reset advance the epoch,
// so a replacement login keeps its own entry.
func (s *Service) BindForget(id string) func() {
	s.mu.Lock()
	epoch := s.epochs[id]
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.closed && s.epochs[id] == epoch {
			s.dropLocked(id, true)
		}
	}
}

// Reset is for a new sign-in of the provider (possibly another account):
// like Forget its snapshot, its error and the result of a query running
// for it are dropped, but passive values are taken again at once — the
// new account's answers show even while active queries fail. Receivers bound
// before the new sign-in are invalidated. Use Forget for a sign-out, a
// deletion or a type switched off.
func (s *Service) Reset(providerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked(providerID, false)
}

// ClearPassive ends the observation of a passive-only source (the Claude
// Code CLI: a new sign-in check, another executable, a refused sign-in) in
// one step: its snapshot is dropped and so is every receiver bound so far,
// including one whose first answer has yet to arrive. Unlike Reset it keeps
// Forget's seal on a provider deleted or turned off; unlike Forget it seals
// nothing, so the next answer's values are taken at once (such a source has
// no active query that could unseal it). It does nothing while the provider
// has an active snapshot or a running query: a source with active queries
// uses Reset or Forget.
func (s *Service) ClearPassive(providerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.m[providerID]; e != nil && e.flight == nil && (!e.has || e.usage.Passive) {
		s.dropLocked(providerID, s.gone[providerID])
	}
}

// dropLocked drops the provider's entry (s.mu held); seal: Note is dropped
// until the next successful active query, else it is taken again.
func (s *Service) dropLocked(providerID string, seal bool) {
	if providerID != "" {
		s.epochs[providerID]++
		if seal {
			s.gone[providerID] = true
		} else {
			delete(s.gone, providerID)
			delete(s.forgottenLogin, providerID)
		}
	}
	e := s.m[providerID]
	if e == nil {
		return
	}
	e.cancelNext()
	delete(s.m, providerID)
	if seal && e.validUntil != nil {
		s.forgottenLogin[providerID] = e.validUntil
	}
	if (e.has || e.lastErr != nil) && !s.closed {
		s.notifyLocked(providerID)
	}
}

// Close cancels the queries in progress (waiting a few seconds for them),
// stops admitting change callbacks and refuses further queries. An already
// running OnChange may finish after Close returns, including its own call to
// Close. Get and LastError keep working.
func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	inCallback := s.callbackRunning
	for _, e := range s.m {
		e.cancelNext()
	}
	s.cancel()
	s.mu.Unlock()
	waited := make(chan struct{})
	go func() {
		s.queries.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(closeWait):
		s.o.Logger.Warn("planusage: queries did not stop in time")
	}
	if !inCallback {
		<-s.done
	}
}

// ---- internals ----

// startLocked launches the next batch under the service's lifetime. Only the
// running batch's completion can start its successor (s.mu held).
func (s *Service) startLocked(id string, e *entry, f *flight, now time.Time) {
	// Forget cleared ownership. A new read may still use the old login,
	// so its closure must expire the result even before the first typed bind.
	if login := s.forgottenLogin[id]; login != nil {
		e.validUntil = login
		delete(s.forgottenLogin, id)
	}
	e.flight, e.attempt = f, now
	f.serial = e.serial
	s.queries.Add(1)
	go s.query(id, e, f)
}

// entry is the provider's entry, made when missing (s.mu held).
func (s *Service) entry(id string) *entry {
	e := s.m[id]
	if e == nil {
		s.gen++
		e = &entry{gen: s.gen}
		s.m[id] = e
	}
	return e
}

// snapshot is the entry's visible usage (s.mu held), including for a cancelled
// refresh. Closing a login doesn't need s.mu, so visibility is checked on read
// even if a publisher was already past its under-lock check when it closed.
func (e *entry) snapshot() model.PlanUsage {
	u, _ := e.visibleSnapshot()
	return u
}

func (e *entry) visibleSnapshot() (model.PlanUsage, bool) {
	if !e.live() || !e.has {
		return model.PlanUsage{}, false
	}
	return clone(e.usage), true
}

// query stores only answers for the sign-in and reset epoch that requested them.
func (s *Service) query(id string, e *entry, f *flight) {
	defer s.queries.Done()
	ctx, cancel := context.WithTimeout(f.request, fetchTimeout)
	stop := context.AfterFunc(s.ctx, cancel)
	if s.ctx.Err() != nil {
		cancel()
	}
	u, err := safeUsage(ctx, f.src)
	stop()
	cancel()
	s.mu.Lock()
	changed := false
	var logInfo *model.ErrorInfo
	f.err = err
	switch {
	case s.closed || !e.live() || s.m[id] != e:
		f.err = context.Canceled
	case e.epoch != f.epoch:
		// This sign-in's original waiter can inspect its own answer, but no
		// caller can mistake it for a successful refresh after the reset.
		if err == nil {
			f.usage = clone(u)
		}
		f.err = context.Canceled
	case err == nil:
		u = clone(u)
		u.Passive, u.Stale = false, false
		if u.FetchedAt.IsZero() {
			u.FetchedAt = s.o.Now()
		}
		e.activeSerial = f.serial
		e.notes.discardThrough(u.FetchedAt, f.serial)
		e.base = u
		next := e.notes.apply(u)
		changed = !e.has || !reflect.DeepEqual(e.usage, next) || e.lastErr != nil
		e.usage, e.has, e.lastErr = next, true, nil
		delete(s.gone, id) // the signed-in account answered: passive values count again
		f.usage = e.snapshot()
	default:
		info := errorInfo(err)
		if e.has && !e.usage.Stale {
			e.usage.Stale = true
			changed = true
		}
		if !reflect.DeepEqual(e.lastErr, info) {
			changed = true
		}
		e.lastErr = info
		logInfo = info
		f.usage = e.snapshot()
	}
	e.flight = nil
	if next := e.next; next != nil {
		e.next = nil
		s.startLocked(id, e, next, s.o.Now())
	}
	if changed {
		s.notifyLocked(id)
	}
	s.mu.Unlock()
	if logInfo != nil {
		s.o.Logger.Warn("planusage: reading the account usage failed", "provider_id", id, "code", logInfo.Code)
	}
	close(f.done)
}

// safeUsage calls the source; a panic is an error (its value is not kept).
func safeUsage(ctx context.Context, src Source) (u model.PlanUsage, err error) {
	defer func() {
		if recover() != nil {
			u, err = model.PlanUsage{}, errSourcePanicked
		}
	}()
	return src.Usage(ctx)
}

var errSourcePanicked = errors.New("planusage: the source panicked")

// errorInfo is the coded error of a failed query: the error's own code
// (Info, or a *model.CodedError) with its params, else CodeUnavailable.
func errorInfo(err error) *model.ErrorInfo {
	var ie interface{ Info() model.ErrorInfo }
	if errors.As(err, &ie) {
		if info := ie.Info(); info.Code != "" {
			return cloneInfo(&info)
		}
	}
	var ce *model.CodedError
	if errors.As(err, &ce) && ce.Info.Code != "" {
		return cloneInfo(&ce.Info)
	}
	return &model.ErrorInfo{Code: CodeUnavailable}
}

// Bound requests can finish in reverse order. Their headers are timestamped
// on receipt, so compare request starts first, and receipt times for repeated
// reports of the same request. Synchronous Notes use their observation time.
// Only the actual observation time is displayed or compared to an active answer.
type reportTime struct {
	started, observed time.Time
	serial            uint64
}

func (t reportTime) before(other reportTime) bool {
	if !t.started.Equal(other.started) {
		return t.started.Before(other.started)
	}
	if t.serial != other.serial {
		return t.serial < other.serial
	}
	return t.observed.Before(other.observed)
}

// Each nonempty field has its own observation time. A later report that
// omits the field neither erases it nor advances that field's clock.
// Percentages use pointers so that a reported zero is a value.
type reported[T comparable] struct {
	value T
	at    reportTime
}

func (r *reported[T]) take(v T, t reportTime) bool {
	var absent T
	if v == absent || (r.value != absent && t.before(r.at)) {
		return false
	}
	r.value, r.at = v, t
	return true
}

func (t reportTime) superseded(at time.Time, serial uint64) bool {
	return !t.observed.After(at) || t.serial != 0 && t.serial <= serial
}

func (r *reported[T]) discardThrough(t time.Time, serial uint64) {
	if r.at.superseded(t, serial) {
		*r = reported[T]{}
	}
}

type passiveWindow struct {
	id      string
	reset   *time.Time
	at      reportTime
	percent reported[*float64]
	seconds reported[int64]
	label   reported[string]
	status  reported[string] // the Claude Code CLI's allowed, allowed_warning or rejected
}

type passiveCredits struct {
	flags         model.PlanCredits // HasCredits and Unlimited as reported
	at            reportTime
	lastDifferent reportTime // an earlier, incompatible credit state
	balance       reported[string]
}

type passiveReports struct {
	windows                  []passiveWindow
	credits                  *passiveCredits
	plan, overage, manageURL reported[string]
}

// A window ID is reused across resets. Only matching reported reset times
// establish that two partial windows describe the same period.
func samePeriod(a, b *time.Time) bool { return a != nil && b != nil && a.Equal(*b) }

func (n *passiveReports) record(u model.PlanUsage, t reportTime) bool {
	accepted := false
	for _, w := range u.Windows {
		i := slices.IndexFunc(n.windows, func(v passiveWindow) bool { return v.id == w.ID })
		if i < 0 {
			i = len(n.windows)
			n.windows = append(n.windows, passiveWindow{id: w.ID})
		}
		v := &n.windows[i]
		if !samePeriod(v.reset, w.ResetsAt) {
			if t.before(v.at) {
				continue
			}
			*v = passiveWindow{id: w.ID, reset: w.ResetsAt}
		}
		if !t.before(v.at) {
			v.at = t
			accepted = true
		}
		used := v.percent.take(w.UsedPercent, t)
		seconds := v.seconds.take(w.WindowSeconds, t)
		label := v.label.take(w.Label, t)
		status := v.status.take(w.Status, t)
		accepted = accepted || used || seconds || label || status
	}
	plan := n.plan.take(u.Plan, t)
	overage := n.overage.take(u.Overage, t)
	manage := n.manageURL.take(u.ManageURL, t)
	if c := u.Credits; c != nil && n.recordCredits(*c, t) {
		accepted = true
	}
	return accepted || plan || overage || manage
}

func (n *passiveReports) recordCredits(c model.PlanCredits, t reportTime) bool {
	flags := model.PlanCredits{HasCredits: c.HasCredits, Unlimited: c.Unlimited}
	v := n.credits
	switch {
	case v == nil:
		v = &passiveCredits{flags: flags}
		n.credits = v
	case v.flags != flags:
		if t.before(v.at) {
			if !v.lastDifferent.before(t) {
				return false
			}
			v.lastDifferent = t
			if !t.before(v.balance.at) {
				v.balance = reported[string]{}
			}
			return true
		}
		*v = passiveCredits{flags: flags, lastDifferent: v.at}
	}
	accepted := !t.before(v.at)
	if accepted {
		v.at = t
	}
	if !t.before(v.lastDifferent) && v.balance.take(c.Balance, t) {
		accepted = true
	}
	return accepted
}

// A complete active answer supersedes all observations through its own
// timestamp. Headers already received from later requests still count.
func (n *passiveReports) discardThrough(t time.Time, serial uint64) {
	for i := range n.windows {
		w := &n.windows[i]
		w.percent.discardThrough(t, serial)
		w.seconds.discardThrough(t, serial)
		w.label.discardThrough(t, serial)
		w.status.discardThrough(t, serial)
	}
	n.windows = slices.DeleteFunc(n.windows, func(w passiveWindow) bool {
		return w.at.superseded(t, serial) && w.percent.value == nil && w.seconds.value == 0 && w.label.value == "" && w.status.value == ""
	})
	if v := n.credits; v != nil {
		v.balance.discardThrough(t, serial)
		if v.at.superseded(t, serial) && v.balance.value == "" {
			n.credits = nil
		}
	}
	n.plan.discardThrough(t, serial)
	n.overage.discardThrough(t, serial)
	n.manageURL.discardThrough(t, serial)
}

// Inputs are private immutable copies. Build a fresh window slice before
// changing it; callers of Get and Refresh receive deep copies at the boundary.
func (n *passiveReports) apply(base model.PlanUsage) model.PlanUsage {
	out := base
	out.Windows = slices.Clone(base.Windows)
	for _, v := range n.windows {
		i := slices.IndexFunc(out.Windows, func(w model.PlanWindow) bool { return w.ID == v.id })
		w := model.PlanWindow{ID: v.id, ResetsAt: v.reset}
		if i >= 0 && samePeriod(out.Windows[i].ResetsAt, v.reset) {
			w = out.Windows[i]
		}
		if v.percent.value != nil {
			w.UsedPercent = v.percent.value
		}
		if v.seconds.value != 0 {
			w.WindowSeconds = v.seconds.value
		}
		if v.label.value != "" {
			w.Label = v.label.value
		}
		if v.status.value != "" {
			w.Status = v.status.value
		}
		if i >= 0 {
			out.Windows[i] = w
		} else {
			out.Windows = append(out.Windows, w)
		}
	}
	if v := n.credits; v != nil {
		c := v.flags
		c.Balance = v.balance.value
		b := base.Credits
		sameFlags := b != nil && b.HasCredits == c.HasCredits && b.Unlimited == c.Unlimited
		if c.Balance == "" && sameFlags && (v.lastDifferent.observed.IsZero() || base.FetchedAt.After(v.lastDifferent.observed)) {
			c.Balance = b.Balance
		}
		out.Credits = &c
	}
	if n.plan.value != "" {
		out.Plan = n.plan.value
	}
	if n.overage.value != "" {
		out.Overage = n.overage.value
	}
	if (out.ManageURL == "" || out.Passive) && n.manageURL.value != "" {
		out.ManageURL = n.manageURL.value
	}
	out.Available = out.Available || len(n.windows) != 0 || n.credits != nil
	return out
}

// clone is a deep copy of u.
func clone(u model.PlanUsage) model.PlanUsage {
	out := u
	if u.Windows != nil {
		out.Windows = make([]model.PlanWindow, len(u.Windows))
		for i, w := range u.Windows {
			if w.UsedPercent != nil {
				v := *w.UsedPercent
				w.UsedPercent = &v
			}
			if w.ResetsAt != nil {
				t := *w.ResetsAt
				w.ResetsAt = &t
			}
			out.Windows[i] = w
		}
	}
	if u.Credits != nil {
		c := *u.Credits
		out.Credits = &c
	}
	return out
}

// cloneInfo is a copy of an error info with its own params map.
func cloneInfo(i *model.ErrorInfo) *model.ErrorInfo {
	out := *i
	if i.Params != nil {
		out.Params = make(map[string]any, len(i.Params))
		for k, v := range i.Params {
			out.Params[k] = v
		}
	}
	return &out
}

// ---- the change callback ----

// notifyLocked marks the provider's OnChange as due (s.mu held).
func (s *Service) notifyLocked(id string) {
	if s.o.OnChange == nil {
		return
	}
	s.pending[id] = true
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// notifier calls OnChange for the due providers, one call at a time, until
// Close.
func (s *Service) notifier() {
	defer close(s.done)
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		}
		s.mu.Lock()
		ids := make([]string, 0, len(s.pending))
		for id := range s.pending {
			ids = append(ids, id)
		}
		clear(s.pending)
		s.mu.Unlock()
		for _, id := range ids {
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				return
			}
			s.callbackRunning = true
			s.mu.Unlock()
			s.call(id)
			s.mu.Lock()
			s.callbackRunning = false
			s.mu.Unlock()
		}
	}
}

// call runs OnChange; a panic is logged (the provider's id only).
func (s *Service) call(id string) {
	defer func() {
		if recover() != nil {
			s.o.Logger.Warn("planusage: the change callback panicked", "provider_id", id)
		}
	}()
	s.o.OnChange(id)
}
