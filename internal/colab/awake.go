// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package colab

// Keeping the machine awake for the remote runtime (v3.3.x, the lead's
// gap 1 of 2026-11-18). A lecture on Colab already keeps the machine awake
// through the scheduler's run, but once it ends (a cancel, a failure) the
// runtime may still be held while its release is being retried: in
// production a cancel at 11:33 whose release failed let the machine sleep
// at 11:33:01, and the runtime was released 206 minutes later, after the
// machine woke up. NeedsAwake tells the scheduler (sched.RemoteAwaker) to
// keep its power request held while a runtime is held — in use, kept
// between lectures until its idle release is due (review R103), or being
// released — each for a bounded time (awakeUntilLocked). A release still
// retried releaseAwakeMax after it began is given up: then the session
// becomes a lost runtime (giveUpRelease), the card says a runtime could not
// be released (Status.Leftover, CodeReleaseFailed: "有一个 Colab 运行时没能
// 释放，程序会继续尝试"), Tick goes on trying it, and the machine may sleep.

import (
	"context"
	"slices"
	"time"
)

// releaseAwakeMax: how long a release that keeps failing keeps the machine
// awake. A release attempt takes up to releaseTimeout (60 s) and Tick tries
// again every 30 s, so this is about ten attempts; the production release
// that failed on 2026-11-18 went through about 11 minutes after the machine
// woke up. Beyond it the network or Colab is broken for longer than keeping
// a laptop awake (and the runtime billed while nothing can release it) is
// worth: the runtime is still tried, and the card says so.
const releaseAwakeMax = 15 * time.Minute

// NeedsAwake reports whether the machine should stay awake for the remote
// runtime now: a lecture runs on the backend, or a session exists — held
// between lectures, being borrowed, or being released — within its bound
// (awakeUntil), or the release of a runtime lost in this run (lost.go) has
// been retried for less than releaseAwakeMax. A machine asleep runs no Tick,
// so an idle runtime would stay assigned (and billed) until it wakes up:
// review R103. The local transcription does not count here (the scheduler
// holds its own request for it), nor does a runtime an earlier run lost. It
// never contacts Colab.
func (b *Backend) NeedsAwake() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if len(b.jobs) > 0 {
		return true
	}
	if s := b.sess; s != nil {
		for _, u := range s.uploads {
			if !isClosed(u.done) {
				return true
			}
		}
		if now.Before(b.awakeUntilLocked(s)) {
			return true
		}
	}
	for _, l := range b.lost {
		if !l.pendingSince.IsZero() && now.Sub(l.pendingSince) < releaseAwakeMax {
			return true
		}
	}
	return false
}

// awakeUntilLocked is how long session s keeps the machine awake while no
// lecture runs on it (b.mu held). Stopping: releaseAwakeMax after its
// release began (then giveUpRelease). Otherwise until Tick's own release is
// due — the idle release (IdleReleaseMin after the last lecture ended, or
// after the runtime became ready or was asked for), or the end of the
// fair-use window, whichever comes first — plus releaseAwakeMax for that
// release to be tried (Tick every 30 s, an attempt up to a minute; a release
// that fails is stopping from then on, with its own limit). With the
// defaults (5 minutes idle) an idle runtime keeps the machine awake for at
// most 20 minutes after its last lecture; with the longest idle setting (60
// minutes) 75; never beyond the window's end plus 15 minutes.
func (b *Backend) awakeUntilLocked(s *liveSession) time.Time {
	if s.rec.State == StateStopping {
		if s.stoppingAt.IsZero() {
			return time.Time{}
		}
		return s.stoppingAt.Add(releaseAwakeMax)
	}
	idleSince := s.lastJobEnd
	if idleSince.IsZero() {
		idleSince = s.rec.ReadyAt
	}
	if idleSince.IsZero() {
		idleSince = s.rec.RequestedAt
	}
	due := idleSince.Add(time.Duration(b.settings.IdleReleaseMin) * time.Minute)
	if end := s.rec.RequestedAt.Add(FairWindow - time.Duration(b.o.Defaults.OverheadSec)*time.Second); end.Before(due) {
		due = end // Tick's window release (windowUp)
	}
	return due.Add(releaseAwakeMax)
}

// stopLocked sets s stopping (b.mu held) for a release of reason and notes
// when that release began (NeedsAwake, giveUpRelease) and why (the window
// cooldown of a release given up); a session already stopping keeps both.
func (b *Backend) stopLocked(s *liveSession, reason string) {
	s.rec.State = StateStopping
	if s.stoppingAt.IsZero() {
		s.stoppingAt = b.now()
	}
	if s.stopReason == "" {
		s.stopReason = reason
	}
}

// giveUpRelease turns session s, whose release has kept failing since it
// began releaseAwakeMax ago (Tick: err is its last attempt's), into a lost
// runtime: Tick still tries it every 30 s, Close and the next start do too,
// and the card says a runtime could not be released (Status.Leftover) —
// the same as any other runtime whose release failed after its session was
// gone. NeedsAwake no longer counts it: the machine may sleep.
//
// Review R103: kv colab.lost is written with it first, and only when that
// worked does the session (and its record) go; otherwise everything stays
// as it was and the next Tick tries again. Until it is released no new
// runtime is borrowed (lostRuntime.blocking), as while it was stopping;
// after a restart the lost rules apply as before. A release that began for
// the fair-use window (stopReason) sets the window's cooldown, as its
// success would have.
func (b *Backend) giveUpRelease(ctx context.Context, s *liveSession, err error) {
	if b.abandonSession(ctx, s, err) {
		b.changed() // outside the locks
	}
}

// abandonSession is giveUpRelease's work under relMu and recMu; true when
// the session became a lost runtime.
func (b *Backend) abandonSession(ctx context.Context, s *liveSession, err error) bool {
	b.relMu.Lock()
	defer b.relMu.Unlock()
	b.recMu.Lock()
	defer b.recMu.Unlock()
	b.mu.Lock()
	if b.sess != s || s.rec.State != StateStopping || s.stoppingAt.IsZero() || b.now().Sub(s.stoppingAt) < releaseAwakeMax {
		b.mu.Unlock()
		return false
	}
	rec, since, why := s.rec, s.stoppingAt, s.stopReason
	l := lostOf(rec)
	l.pendingSince = since // releaseAwakeMax ago already: it keeps nobody awake
	l.blocking = true
	list := mergeLost(slices.Clone(b.lost), l)
	b.mu.Unlock()
	ctx = context.WithoutCancel(ctx)
	if werr := b.writeLostRecLocked(ctx, list); werr != nil {
		b.log.Warn("colab: the runtime whose release keeps failing could not be kept among the runtimes to release; the session stays and is tried again")
		return false
	}
	var cooldown time.Time
	b.mu.Lock()
	b.addLostLocked(l, err)
	b.dropAllUploadsLocked(s)
	if b.sess == s {
		b.sess = nil
	}
	b.reach = reachState{}
	b.drained, b.afterCurrent = false, false
	if why == ReleaseWindow && b.settings.WindowCooldownMin > 0 {
		b.cooldownUntil = b.now().Add(time.Duration(b.settings.WindowCooldownMin) * time.Minute)
		cooldown = b.cooldownUntil
	}
	b.mu.Unlock()
	if !cooldown.IsZero() {
		if e := b.o.KV.SetKV(ctx, KVCooldown, cooldown.UTC().Format(time.RFC3339)); e != nil {
			b.log.Warn("colab: saving the window cooldown", "err", e)
		}
	}
	// recMu is held: the record is still s's (or none)
	if cur, e := b.loadRecord(ctx); e == nil && cur != nil && cur.NotebookHash == rec.NotebookHash {
		if e := deleteKV(ctx, b.o.KV, KVSession); e != nil {
			b.log.Warn("colab: deleting the session record", "err", e)
		}
	}
	b.log.Warn("colab: releasing the runtime keeps failing; it stays among the runtimes to release and is tried again, the machine may sleep meanwhile",
		append([]any{"accelerator", rec.Accelerator, "minutes", int(b.now().Sub(since).Minutes()), "code", Code(err), "step", "release",
			"cooldown", !cooldown.IsZero()}, failFields(err)...)...)
	return true
}
