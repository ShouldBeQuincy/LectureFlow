// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

// Validation by capability (oai-step5): what a provider and a role may hold
// follows model.CapsFor(type), never the type's name, so a type added to
// the capability table (the Claude Code CLI's included) is validated
// without a change here. The two API-key types (openai, anthropic) are
// validated exactly as before: every rule below either matches their row
// of the table or concerns a field (allow_paid_overage, effort) that did
// not exist before.

import (
	"context"
	"errors"
	"strings"

	"lectureflow/internal/model"
)

// unsupportedProviderField returns the API's JSON name of the first field a
// provider whose Auth is not api_key must leave empty and has set, "" when
// there is none. Such a provider signs in: it has no address of its own to
// configure, no key, no balance query and no per-token price (its
// API-equivalent cost comes from the public price table).
func unsupportedProviderField(p model.Provider) string {
	switch {
	case p.BaseURL != "":
		return "base_url"
	case p.APIKey != "":
		return "api_key"
	case p.BalanceAPI != model.BalanceNone:
		return "balance_api"
	case p.PriceInput != nil:
		return "price_input"
	case p.PriceCacheHit != nil:
		return "price_cache_hit"
	case p.PriceOutput != nil:
		return "price_output"
	case p.Currency != nil:
		return "currency"
	case p.Tariff != nil:
		return "tariff"
	}
	return ""
}

// withoutUnsentEffort drops the effort from resolved params of a provider
// whose Effort capability is not per_model (R104 S1). SetRole refuses such
// an effort now, but a build between the RoleParams.Effort freeze and
// oai-step5 stored any value, and a database edited by hand or imported may
// hold one: carried into a snapshot it would differ from the job snapshots
// written before (a false "the settings changed"), and nothing would send
// it anyway.
func withoutUnsentEffort(p model.Provider, params model.RoleParams) model.RoleParams {
	if p.Caps().Effort != model.EffortPerModel {
		params.Effort = ""
	}
	if !p.Caps().FastResponse {
		params.FastResponse = false
	}
	return params
}

// typeChangeErr refuses a patch that moves a provider of type old to a
// valid type that signs in another way (another ProviderCaps.Auth): the
// stored credential, the probe cache's catalog and the role params belong
// to the old way, and an OAuth credential is bound to its track. The two
// API-key types still change into each other; an unknown type is left to
// validateProvider (CodeProviderTypeInvalid, as before).
func typeChangeErr(old string, next *string) error {
	if next == nil {
		return nil
	}
	t := strings.TrimSpace(*next)
	if t == old || !model.ValidProviderType(t) || model.CapsFor(t).Auth == model.CapsFor(old).Auth {
		return nil
	}
	return userErr(ErrInvalid, CodeProviderTypeLocked, nil, "已有的提供商不能改成接入方式不同的类型（API key、登录或命令行），请新建一个提供商")
}

// checkRoleCaps applies the capabilities of prov's type to a role's params
// (after checkParams, which has already refused a thinking level for a
// provider that does not SupportsThinking, as every type whose Effort is
// not tiers4): a param the type does not send is refused, not dropped
// (CodeRoleParamUnsupported); effort (trimmed in place) is allowed only
// for a per_model type and only as one of the levels the model declares
// (model.ValidEffort with the provider's cached catalog), anywhere else it
// must be empty (CodeEffortUnsupported). Nothing here reads the database
// unless an effort is set for a per_model type whose models come from the
// service (ModelCatalog server).
func (s *Service) checkRoleCaps(ctx context.Context, prov model.Provider, modelName string, params *model.RoleParams) error {
	caps := prov.Caps()
	if params.FastResponse {
		if !caps.FastResponse {
			return userErr(ErrInvalid, CodeFastResponseUnsupported, map[string]any{"model": modelName}, "模型「%s」不能使用快速回应", modelName)
		}
		catalog, err := s.catalogOf(ctx, prov.ID)
		if err != nil {
			return err
		}
		if !model.SupportsFastResponse(prov.Type, modelName, catalog) {
			return userErr(ErrInvalid, CodeFastResponseUnsupported, map[string]any{"model": modelName}, "模型「%s」未声明快速回应，请更新模型列表或关闭开关", modelName)
		}
	}
	for _, f := range []struct {
		set, sent bool
		name      string
	}{
		{params.Temperature != nil, caps.Temperature, "temperature"},
		{params.MaxTokens != nil, caps.MaxOutputTokens, "max_tokens"},
		{params.Batch != nil, caps.Batch, "batch"},
	} {
		if f.set && !f.sent {
			return userErr(ErrInvalid, CodeRoleParamUnsupported, map[string]any{"provider": prov.Name, "field": f.name},
				"提供商「%s」不使用 %s 设置，请留空", prov.Name, f.name)
		}
	}
	params.Effort = strings.TrimSpace(params.Effort)
	if params.Effort == "" {
		return nil
	}
	if caps.Effort != model.EffortPerModel {
		return userErr(ErrInvalid, CodeEffortUnsupported, map[string]any{"provider": prov.Name},
			"提供商「%s」不能单独选择推理努力程度，请使用模型默认", prov.Name)
	}
	var catalog []model.CatalogModel
	if caps.ModelCatalog == model.CatalogServer {
		var err error
		if catalog, err = s.catalogOf(ctx, prov.ID); err != nil {
			return err
		}
	}
	if !model.ValidEffort(prov.Type, modelName, catalog, params.Effort) {
		return userErr(ErrInvalid, CodeEffortInvalid, map[string]any{"value": params.Effort, "model": modelName},
			"推理努力程度「%s」不适用于模型「%s」，请从列表中选择", params.Effort, modelName)
	}
	return nil
}

// catalogOf returns the model catalog of the provider's cached probe (nil
// when it was never probed, has no catalog, or the cache is broken: then
// no effort is valid but the model's default).
func (s *Service) catalogOf(ctx context.Context, providerID string) ([]model.CatalogModel, error) {
	pm, ok, err := probedModels(ctx, s.st, providerID)
	if errors.Is(err, errProbeCache) {
		return nil, nil
	}
	if err != nil || !ok {
		return nil, err
	}
	return pm.Catalog, nil
}
