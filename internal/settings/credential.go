// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

// Whether a provider has what it needs to make requests (oai-step5,
// shared contract §2: "有凭据" goes through CredentialReady for every type
// whose Auth is not api_key).
//
// An API-key type keeps the rule the call points had before the
// subscription providers: a key, or a base_url on this machine where
// servers may run without one (IsLocal). The call points that refuse an
// unreadable key first (SnapshotUsableInfo, ManualSnapshot) still do so
// before asking CredentialReady, so their answers are unchanged.
//
// Every other Auth asks the checker registered for it. New registers one
// for the two OAuth tracks: the provider has a row in oauth_credential
// (db.OAuthCredentialStore.HasOAuthCredential; a Store without the method
// has none), read with a timeout of its own (oauthCheckTimeout). The
// cli_login checker is the Claude Code CLI session's to register; until it
// is, such a provider is not ready.
//
// A provider of an Experimental type whose current risk notice is not
// confirmed here is never ready, whatever its Auth (R104 S4,
// experimental.go): no checker is asked and nothing is read.
//
// Neither CredentialReady nor a checker may be called inside a Store.Tx of
// the Service's store: the store has one connection, which the transaction
// holds, so a checker reading the database waits for it. The default OAuth
// checker gives up after oauthCheckTimeout and reports "not ready" with a
// warning; a checker without a timeout would wait forever. Code in a
// transaction asks the transaction: state.RoleConfigured does, and it does
// not ask the registered checkers at all — it only looks for the stored
// credential row (and, for an Experimental type, the confirmation), and
// treats a sign-in LectureFlow keeps nothing for (cli_login) as ready.

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// oauthCheckTimeout bounds the database read of the default OAuth checker
// (R104 S2): long enough for a busy database, short enough that a caller
// that wrongly holds the store's one connection in a transaction gets
// "not ready" instead of hanging with it.
const oauthCheckTimeout = 3 * time.Second

// CredentialChecker reports whether provider p can make requests now. It is
// called with no lock of the Service held (it may read settings), and must
// not block for long: the scheduler and the API call CredentialReady on
// their paths. It is never called inside a Store.Tx (see above), and one
// that reads the database should bound the read as the default does.
type CredentialChecker func(ctx context.Context, p model.Provider) bool

// SetCredentialChecker registers fn as the checker of the providers whose
// ProviderCaps.Auth is auth (a model.Auth* value), replacing the one there
// was; nil removes it, and such providers are then not ready. Safe for
// concurrent use. model.AuthAPIKey has a fixed rule (see above) and cannot
// be replaced: the call is ignored with a warning. A checker is not asked
// for an Experimental type whose notice is not confirmed, and
// state.RoleConfigured never asks checkers (it reads the transaction it is
// given): a checker must not be the only place a provider becomes usable.
func (s *Service) SetCredentialChecker(auth string, fn CredentialChecker) {
	if auth == model.AuthAPIKey {
		slog.Warn("settings: the credential rule of API-key providers is fixed; checker ignored")
		return
	}
	s.cmu.Lock()
	defer s.cmu.Unlock()
	if fn == nil {
		delete(s.checkers, auth)
		return
	}
	s.checkers[auth] = fn
}

// CredentialReady reports whether provider p has the credential its type
// needs: for an API-key type a key or a local base_url (p.APIKey != "" ||
// IsLocal(p.BaseURL)); for any other type the answer of the checker
// registered for its Auth, false when there is none. A provider of an
// Experimental type whose current notice is not confirmed here: false.
//
// Not inside a Store.Tx of the Service's store (one connection; see the
// top of this file): the default OAuth checker reads the database and
// would answer false after oauthCheckTimeout. API-key types and
// unconfirmed Experimental types never touch the database.
func (s *Service) CredentialReady(ctx context.Context, p model.Provider) bool {
	caps := model.CapsFor(p.Type)
	if caps.Experimental && !s.experimentalOK(p.Type) {
		return false
	}
	auth := caps.Auth
	if auth == model.AuthAPIKey {
		return p.APIKey != "" || IsLocal(p.BaseURL)
	}
	s.cmu.RLock()
	fn := s.checkers[auth]
	s.cmu.RUnlock()
	if fn == nil {
		return false
	}
	return fn(ctx, p)
}

// defaultCheckers are the checkers New registers.
func (s *Service) defaultCheckers() map[string]CredentialChecker {
	return map[string]CredentialChecker{
		model.AuthOAuthSIWC:  s.oauthCredentialStored,
		model.AuthOAuthCodex: s.oauthCredentialStored,
	}
}

// oauthCredentialStored is the default OAuth checker: the provider's type
// keeps a credential on a track (model.TrackOf) and oauth_credential has
// the provider's row. The row is not opened: one that cannot be decrypted
// here still counts (the request then reports "sign in again"). Type
// changes between sign-in kinds are refused (CodeProviderTypeLocked), so a
// stored row is always of the track of the provider's type. The read gives
// up after oauthCheckTimeout (not ready, with a warning).
func (s *Service) oauthCredentialStored(ctx context.Context, p model.Provider) bool {
	if model.TrackOf(p.Type) == "" {
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, oauthCheckTimeout)
	defer cancel()
	has, err := hasOAuthCredential(rctx, s.st, p.ID)
	if err != nil {
		if (errors.Is(err, context.DeadlineExceeded) || rctx.Err() != nil) && ctx.Err() == nil {
			slog.Warn("settings: reading whether the provider is signed in timed out; CredentialReady must not be called inside a database transaction (the store's one connection is held)",
				"provider", p.Name, "timeout", oauthCheckTimeout)
		} else {
			slog.Warn("settings: could not read whether the provider is signed in", "provider", p.Name, "err", err)
		}
		return false
	}
	return has
}

// hasOAuthCredential asks st (the Service's store or a transaction)
// whether the provider has a stored OAuth credential; false without error
// for a Store that keeps none.
func hasOAuthCredential(ctx context.Context, st db.Store, providerID string) (bool, error) {
	oc, ok := st.(db.OAuthCredentialStore)
	if !ok {
		return false, nil
	}
	return oc.HasOAuthCredential(ctx, providerID)
}
