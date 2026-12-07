// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

func TestP2SIWCCancelledCallDoesNotCreateWaitWithoutSuccessor(t *testing.T) {
	e := newP2SEnvPool(t, 0, true)
	e.signIn(p2sA)
	h := e.wire.hold(1)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	done := e.goComplete(ctx)
	h.await(t, "A's request on the wire")
	e.signOut()
	cancel()
	r := e.wait(done)
	e.log(r)
	if w := e.waitOf(); w == model.WaitProviderAuth || w == model.WaitPlanLimit {
		t.Errorf("cancelled request registered provider wait %q", w)
	}
}

type slowLiveSIWCMarker struct{ liveMarkerSource }

func (s slowLiveSIWCMarker) SIWCLoginMarker(ctx context.Context, id string) (<-chan struct{}, error) {
	time.Sleep(20 * time.Millisecond)
	return s.liveMarkerSource.SIWCLoginMarker(ctx, id)
}

type slowLiveCodexMarker struct{ liveCodexMarkerSource }

func (s slowLiveCodexMarker) CodexLoginMarker(ctx context.Context, id string) (<-chan struct{}, error) {
	time.Sleep(20 * time.Millisecond)
	return s.liveCodexMarkerSource.CodexLoginMarker(ctx, id)
}

func TestP2SIWCCancelledMarkerReadFindsSuccessor(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	live := make(chan struct{})
	c := &HTTPClient{}
	tg := target{providerID: "p"}
	call := callInfo{provider: "p"}
	for name, err := range map[string]error{
		"official": c.changedSIWC(ctx, tg, call, 0, &siwcSession{source: slowLiveSIWCMarker{liveMarkerSource{live}}, id: "p"}, nil),
		"codex":    c.changedCodex(ctx, tg, call, 0, &codexSession{source: slowLiveCodexMarker{liveCodexMarkerSource{live}}, id: "p"}, nil),
	} {
		if !sched.IsLoginChangedRequeue(err) {
			t.Errorf("%s: cancelled call did not discover the successor: %v", name, err)
		}
	}
}
