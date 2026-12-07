// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// The subscription providers in the diagnostics (oai-step5,
// .claude/oai-brief-3.md W5a). A provider whose capabilities.auth is not
// api_key has no key row: it gets an "auth:<name>" row with its sign-in
// state instead (never the account's e-mail or name). A type whose
// capabilities.startup_ping is false gets no "api:<name>" row: the
// diagnostics do not spend the user's plan on a connectivity request ("测试
// 连接" on the settings page still sends one when the user asks).

import (
	"context"
	"strings"

	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/subauth"
)

// checkAuthPrefix starts the name of a sign-in provider's row.
const checkAuthPrefix = "auth:"

// The auth row's codes.
const (
	codeAuthSignedIn     = "check.auth_signed_in"
	codeAuthNotSignedIn  = "check.auth_not_signed_in"
	codeAuthExpired      = "check.auth_expired"
	codeAuthUnreadable   = "check.auth_unreadable"
	codeAuthUnavailable  = "check.auth_unavailable"
	codeAuthUnknown      = "check.auth_unknown"
	codeAuthNotAcked     = "check.auth_not_acked"
	codeAuthNotInstalled = "check.auth_not_installed"
	codeAuthWrongBilling = "check.auth_wrong_billing"
	codeHintAuthSettings = "check.hint_auth_settings"
	codeHintAuthWarning  = "check.hint_auth_warning"
	codeHintAuthRestart  = "check.hint_auth_restart"
	// R110: signed in without the plan usage scope; a stored sign-in this
	// computer cannot decrypt (told apart from one that ended)
	codeAuthNoPlan        = "check.auth_no_plan"
	codeAuthUndecryptable = "check.auth_undecryptable"
	codeHintAuthNoPlan    = "check.hint_auth_no_plan"
	// the api row of a provider that signs in and is not signed in
	codeAPISkippedNotSignedIn = "check.api_skipped_not_signed_in"
)

var subscriptionCheckCodes = map[string]errDef{
	codeAuthSignedIn:          {"已登录", nil},
	codeAuthNotSignedIn:       {"尚未登录", nil},
	codeAuthExpired:           {"登录已失效，需要重新登录", nil},
	codeAuthUnreadable:        {"保存的登录现在读不出（没有退出登录）", nil},
	codeAuthUnavailable:       {"这个版本还不能使用这种登录", nil},
	codeAuthUnknown:           {"暂时无法确定登录状态", nil},
	codeAuthNotAcked:          {"尚未确认这种实验性接入的风险告知，暂不使用", nil},
	codeAuthNotInstalled:      {"没有找到所需的命令行工具", nil},
	codeAuthWrongBilling:      {"命令行工具当前不是按订阅计费，暂不使用", nil},
	codeHintAuthSettings:      {"在设置页的“提供商”中为「{provider}」登录", []string{"provider"}},
	codeHintAuthWarning:       {"登录有一条提醒，请在设置页的“提供商”中查看「{provider}」", []string{"provider"}},
	codeHintAuthRestart:       {"重启 LectureFlow 后再看；仍读不出时，在设置页的“提供商”中为「{provider}」重新登录", []string{"provider"}},
	codeAuthNoPlan:            {"已登录，但这个账户没有允许 LectureFlow 使用 ChatGPT 套餐", nil},
	codeAuthUndecryptable:     {"保存的登录在这台电脑或这个系统用户下无法解密（数据目录可能来自别处），需要重新登录", nil},
	codeHintAuthNoPlan:        {"在设置页的“提供商”中为「{provider}」重新登录，并允许 LectureFlow 使用 ChatGPT 套餐", []string{"provider"}},
	codeAPISkippedNotSignedIn: {"未检查：尚未登录", nil},
}

func init() {
	for code, def := range subscriptionCheckCodes {
		if _, dup := errorCatalog[code]; dup {
			panic("check code defined twice: " + code)
		}
		errorCatalog[code] = def
	}
}

// signsIn reports whether the diagnostics show provider id with an auth row
// instead of a key row (its capabilities.auth is not api_key).
func (s *Server) signsIn(id string) bool {
	if s.set == nil {
		return false
	}
	p, ok := s.set.Provider(id)
	return ok && p.Caps().Auth != model.AuthAPIKey
}

// startupPing reports whether the diagnostics send provider id a
// connectivity request (capabilities.startup_ping; a provider that is gone
// keeps its row, which says so).
func (s *Server) startupPing(id string) bool {
	if s.set == nil {
		return true
	}
	p, ok := s.set.Provider(id)
	return !ok || p.Caps().StartupPing
}

// checkAuth is the auth row of a provider that signs in (no network: the
// sign-in manager's account as last known; never its account usage).
func (s *Server) checkAuth(ctx context.Context, dp diagProvider) SystemCheck {
	p, ok := s.set.Provider(dp.id)
	if !ok {
		c := SystemCheck{Name: checkAuthPrefix + dp.name, Status: statusWarn}
		c.setDetail("check.provider_deleted", nil)
		return c
	}
	if !s.experimentalAcked(p) {
		return AuthCheck(dp.name, p, false, ProviderAuthView{})
	}
	return AuthCheck(dp.name, p, true, s.authView(ctx, p))
}

// AuthCheck is the diagnostics row "auth:<name>" of provider p that signs
// in, from its account view a (acked: the risk notice of an experimental
// type is confirmed here; a is not looked at otherwise). Exported for the
// mock (oai-step7), so that both show the same rows.
func AuthCheck(name string, p model.Provider, acked bool, a ProviderAuthView) SystemCheck {
	c := SystemCheck{Name: checkAuthPrefix + name, Status: statusOK}
	if p.Caps().Experimental && !acked {
		c.Status = statusWarn
		c.setDetail(codeAuthNotAcked, nil)
		return c
	}
	hint := map[string]any{"provider": p.Name}
	switch a.State {
	case AuthStateSignedIn:
		if a.PlanUsage != nil && !*a.PlanUsage {
			// R110: signed in, but the plan usage was not allowed
			c.Status = statusWarn
			c.setDetail(codeAuthNoPlan, nil)
			c.setHint(codeHintAuthNoPlan, hint)
			break
		}
		c.setDetail(codeAuthSignedIn, nil)
		if a.Warning != nil {
			c.Status = statusWarn
			c.setHint(codeHintAuthWarning, hint)
		}
	case AuthStateNone:
		c.Status = statusError
		c.setDetail(codeAuthNotSignedIn, nil)
		c.setHint(codeHintAuthSettings, hint)
	case AuthStateExpired:
		c.Status = statusError
		if a.Error != nil && a.Error.Code == subauth.CodeErrUndecryptable { // R110: not the same as an ended sign-in
			c.setDetail(codeAuthUndecryptable, nil)
		} else {
			c.setDetail(codeAuthExpired, nil)
		}
		c.setHint(codeHintAuthSettings, hint)
	case AuthStateNotInstalled:
		c.Status = statusError
		c.setDetail(codeAuthNotInstalled, nil)
	case AuthStateWrongBilling:
		c.Status = statusError
		c.setDetail(codeAuthWrongBilling, nil)
	default:
		c.Status = statusWarn
		code := ""
		if a.Error != nil {
			code = a.Error.Code
		}
		switch code {
		case subauth.CodeErrDataKeyUnavailable, subauth.CodeErrStorage:
			c.setDetail(codeAuthUnreadable, nil)
			c.setHint(codeHintAuthRestart, hint)
		case subauth.CodeErrUnavailable, llm.CodeWireUnavailable:
			c.setDetail(codeAuthUnavailable, nil)
		default:
			c.setDetail(codeAuthUnknown, nil)
		}
	}
	return c
}

// credentialKVExempt are the sealed kv rows the credentials row does not
// count as unreadable: the official sign-in's client registration
// (subauth.KVSIWCClientID), which the next sign-in makes again by itself.
var credentialKVExempt = map[string]bool{subauth.KVSIWCClientID: true}

// countedUnreadableKV is the number of kv keys the credentials row counts.
func countedUnreadableKV(keys []string) int {
	n := 0
	for _, k := range keys {
		if !credentialKVExempt[strings.TrimSpace(k)] {
			n++
		}
	}
	return n
}
