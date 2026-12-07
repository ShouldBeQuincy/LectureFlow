// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"slices"
	"sort"
	"strings"
	"time"

	"lectureflow/internal/model"
)

// "测试连接" and "探测模型" of the Responses wire. Neither sends an inference
// request: a test the user did not ask to spend the plan on would spend it.
// The connection counts as working when the sign-in gives a token and the
// service lists the account's models with it — and the model asked for, if
// any, among them (else llm.probe.failed). Both read the model catalog
// (GET /v1/models of the dialect, responsesDialect.fetchModels) through
// probeHTTP's transport (no cookie jar, no redirect), within ProbeTimeout;
// the token comes from the SubscriptionAuth that HTTPClient
// SetSubscriptionAuth registered (registeredProbeAuth). A refused token is
// renewed once (SubscriptionAuth.Rejected), as for a request. Errors are
// probe errors (probeErr): llm.sub.* for the sign-in, the plan and the
// account, llm.probe.* for the rest; none quotes the answer or the
// sign-in's error.

func testConnectionResponses(ctx context.Context, p model.Provider, modelName string) TestResult {
	auth, err := responsesProbeAuth(p)
	if err != nil {
		return failedTest(err)
	}
	start := time.Now()
	cat, err := fetchCatalog(ctx, p, auth)
	latency := max(time.Since(start), time.Microsecond)
	if err == nil {
		if m := strings.TrimSpace(modelName); m != "" && !slices.ContainsFunc(cat, func(c model.CatalogModel) bool { return c.ID == m }) {
			// Signed in and listed, but not this model: the requests would be
			// refused, so the test does not pass.
			err = probeErr(CodeProbeFailed, nil, fmt.Sprintf("这个账户的模型列表里没有模型「%s」：请在设置中改选列表里的模型", m))
		}
	}
	if err != nil {
		res := failedTest(err)
		res.Latency = latency
		return res
	}
	return TestResult{OK: true, Latency: latency}
}

func probeModelsResponses(ctx context.Context, p model.Provider) ([]string, error) {
	cat, err := ProbeCatalog(ctx, p)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(cat))
	for _, m := range cat {
		ids = append(ids, m.ID)
	}
	sort.Strings(ids) // ProbeModels' order; ProbeCatalog keeps the service's
	model.SortRiskModels(ids, cat)
	return ids, nil
}

// ProbeCatalog returns the model catalog of a provider whose type lists its
// own models (model.ProviderCaps.ModelCatalog == model.CatalogServer): the
// models the service lists for the signed-in account, in its order, with
// what it says of each (display name; reasoning efforts, the default one and
// the context window where the catalog declares them). ProbeModels returns
// the same ids, sorted. Its errors are those of ProbeModels. For a type
// without such a catalog it returns nil, nil.
//
// The settings keep the result with the probe (model.ProbedModels.Catalog),
// where model.EffortLevels and model.ValidEffort read it.
func ProbeCatalog(ctx context.Context, p model.Provider) ([]model.CatalogModel, error) {
	if p.Caps().ModelCatalog != model.CatalogServer || p.Caps().Wire != model.WireResponses {
		return nil, nil
	}
	auth, err := responsesProbeAuth(p)
	if err != nil {
		return nil, err
	}
	return fetchCatalog(ctx, p, auth)
}

// responsesProbeAuth returns the registered token source for p; a provider
// of a track this build cannot use, or no source — for the Codex track, one
// without a generation-bound grouped reader — is CodeWireUnavailable.
func responsesProbeAuth(p model.Provider) (SubscriptionAuth, error) {
	track := model.TrackOf(p.Type)
	if track != model.TrackSIWC && track != model.TrackCodex {
		return nil, wireUnavailableProbe(p.Name)
	}
	auth := registeredProbeAuth()
	if auth == nil {
		return nil, wireUnavailableProbe(p.Name)
	}
	if _, ok := auth.(codexRequestAuth); track == model.TrackCodex && !ok {
		return nil, wireUnavailableProbe(p.Name)
	}
	return auth, nil
}

// fetchCatalog reads p's catalog with the dialect of its track (official or
// Codex), within ProbeTimeout; a refused token is renewed once.
func fetchCatalog(ctx context.Context, p model.Provider, auth SubscriptionAuth) ([]model.CatalogModel, error) {
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	tk := &subToken{auth: auth, providerID: p.ID, timeout: subAuthTimeout}
	var d *responsesDialect
	codex := false
	switch model.TrackOf(p.Type) {
	case model.TrackSIWC:
		d = newOfficialResponsesDialect(tk.header, responsesFields{})
		if source, ok := auth.(siwcRequestAuth); ok {
			s, err := admitSIWC(ctx, source, p.ID)
			if err != nil {
				return nil, probeAuthError(p, err)
			}
			tk.siwc, d.siwc = s, s
		}
	case model.TrackCodex:
		source, ok := auth.(codexRequestAuth)
		if !ok {
			return nil, wireUnavailableProbe(p.Name)
		}
		s, err := admitCodex(ctx, source, p.ID)
		if err != nil {
			return nil, probeAuthError(p, err)
		}
		tk.codex = s
		d, codex = newCodexResponsesDialect(tk.codexHeader, responsesFields{}), true
		d.session = s
	default:
		// Never another track's address.
		return nil, wireUnavailableProbe(p.Name)
	}
	hc := subscriptionClient(probeHTTP) // its transport; no jar, no redirect
	models, skipped, err := d.fetchModels(ctx, hc)
	if d.siwc != nil && d.siwc.check() != nil {
		return nil, probeErr(CodeProbeFailed, nil, errSIWCLoginChanged.Error())
	}
	var re *responsesError
	if err != nil && tk.err == nil && errors.As(err, &re) && re.f.class == respClassReauth {
		if rerr := tk.rejected(ctx); rerr != nil {
			return nil, probeAuthError(p, rerr)
		}
		models, skipped, err = d.fetchModels(ctx, hc)
		if d.siwc != nil && d.siwc.check() != nil {
			return nil, probeErr(CodeProbeFailed, nil, errSIWCLoginChanged.Error())
		}
	}
	if err != nil {
		if tk.err != nil {
			return nil, probeAuthError(p, tk.err)
		}
		if codex && authNeedsUser(err) {
			return nil, probeAuthError(p, err)
		}
		return nil, probeCatalogError(ctx, p, err)
	}
	if skipped > 0 {
		slog.Info("llm: the model catalog had entries that cannot be used; they were left out", "provider", p.Name, "skipped", skipped)
	}
	if codex {
		return codexCatalog(models), nil
	}
	if d.siwc != nil && d.siwc.check() != nil {
		return nil, probeErr(CodeProbeFailed, nil, errSIWCLoginChanged.Error())
	}
	out := make([]model.CatalogModel, 0, len(models))
	for _, m := range models {
		out = append(out, catalogModel(m))
	}
	sort.SliceStable(out, func(i, j int) bool {
		return (model.ModelRisk(out[i].ID, out[i].ModelSpecialty) == "") && (model.ModelRisk(out[j].ID, out[j].ModelSpecialty) != "")
	})
	return out, nil
}

// catalogModel is a catalog entry as the settings keep it.
func catalogModel(m responsesModel) model.CatalogModel {
	cm := model.CatalogModel{ID: m.slug, DisplayName: m.displayName, DefaultEffort: m.defaultReasoning, ServiceTiers: m.serviceTiers, ModelSpecialty: m.modelSpecialty}
	if len(m.reasoningLevels) > 0 {
		cm.EffortLevels = append([]string(nil), m.reasoningLevels...)
	}
	if m.contextWindow > 0 {
		cm.ContextWindow = int(min(m.contextWindow, math.MaxInt32))
	}
	return cm
}

// probeAuthError is the probe error of a sign-in that gave no token: its
// kind, never its text (authCause).
func probeAuthError(p model.Provider, err error) error {
	params := map[string]any{"provider": p.Name}
	if authNeedsUser(err) {
		return asProbeErr(signInNeeded(params, p.Name, err, ""), params)
	}
	return asProbeErr(tokenUnavailable(params, p.Name, err), params)
}

// asProbeErr is the coded error e as a probe error (its detail as the text).
func asProbeErr(e error, params map[string]any) error {
	msg := e.Error()
	var ce *model.CodedError
	if errors.As(e, &ce) && ce.Err != nil {
		msg = ce.Err.Error()
	}
	return probeErr(codeOf(e), params, msg)
}

// probeCatalogError is the probe error of a catalog that could not be read.
func probeCatalogError(ctx context.Context, p model.Provider, err error) error {
	params := map[string]any{"provider": p.Name}
	codex := model.TrackOf(p.Type) == model.TrackCodex
	var re *responsesError
	switch {
	case errors.As(err, &re):
		switch re.f.class {
		case respClassReauth:
			return asProbeErr(signInNeeded(params, p.Name, nil, fmt.Sprintf("HTTP %d：%s", re.f.status, re.f.describe())), params)
		case respClassPlanLimit:
			if codex {
				return asProbeErr(codexPlanLimit(params, p.Name, re.f), params)
			}
			return asProbeErr(planLimit(params, p.Name, re.f), params)
		case respClassNotEligible:
			if codex {
				return asProbeErr(codexNotEligible(params, p.Name, re.f), params)
			}
			return asProbeErr(notEligible(params, p.Name, re.f), params)
		case respClassBlocked:
			return asProbeErr(codexBlockedErr(params, p.Name, re.f.status), params)
		}
		// A 3xx (not followed) included: the status says what came back.
		return probeErr(CodeProbeHTTP, map[string]any{"status": re.f.status}, fmt.Sprintf("HTTP %d（%s）", re.f.status, re.f.describe()))
	case errors.Is(err, context.DeadlineExceeded) || isTimeout(err) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return probeErr(CodeProbeTimeout, map[string]any{"seconds": ProbeTimeout.Seconds()}, fmt.Sprintf("请求超时（超过 %s）：%v", ProbeTimeout, err))
	case errors.Is(err, context.Canceled) || isNetworkError(err):
		return probeErr(CodeProbeNetwork, nil, err.Error())
	}
	return probeErr(CodeProbeBadModelList, nil, "模型列表无法解析："+err.Error())
}

// isNetworkError reports a failure of the exchange itself (the transport,
// the connection, a body cut short), as opposed to a catalog that could not
// be read. Its text names the endpoint, never a header or the answer.
func isNetworkError(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

// codeOf returns the code of a coded error ("" = none).
func codeOf(err error) string {
	var ce *model.CodedError
	if errors.As(err, &ce) {
		return ce.Info.Code
	}
	return ""
}
