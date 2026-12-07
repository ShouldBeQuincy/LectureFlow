// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package db

// OAuth credentials of the sign-in providers (oai-step1, .claude/oai-brief.md
// B; migrations/016_subscription_providers.sql). One row per provider in
// oauth_credential: the track it signed in on and the secret the auth
// package keeps (opaque bytes here: this package never parses them).
//
// The secret is sealed like provider.api_key (sealed.go): an enc:v2: value
// for SealPurposeOAuthCredential bound to the provider id and the track
// (OAuthCredentialBinding), so a ciphertext moved to another provider or put
// under the other track does not open; without a data key it is stored as
// it comes and SealSecrets seals it at the next start that has one. A value
// no key opens reads as secrets.ErrUndecryptable (sign in again); an
// unbound enc:v1: value was never written here and reads the same way. The
// secret never appears in an error or a log line of this package, nor in a
// formatted or JSON-encoded OAuthCredential (within the limits written at
// its String method).
//
// A replaced or deleted secret leaves no copy in the database file or its
// WAL (sec2-app L5, as UpdateProvider does for a changed key): outside a
// transaction the write runs on the secure path (secure_delete, VACUUM,
// TRUNCATE checkpoint); inside one the store marks cleanup for after commit. DeleteProvider deletes the provider's row
// (ON DELETE CASCADE) on the secure path too. Backups and copies without
// credentials (SnapshotWithoutSecrets, ScrubSecrets) delete every row.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"lectureflow/internal/secrets"
)

// The tracks a credential belongs to (oauth_credential.track).
const (
	OAuthTrackSIWC  = "siwc"  // the official sign-in
	OAuthTrackCodex = "codex" // the experimental one
)

// SealPurposeOAuthCredential is the purpose oauth_credential.sealed is
// sealed for (secrets.SealFor).
const SealPurposeOAuthCredential = "oauth_credential"

// OAuthCredentialBinding is the binding of a provider's sealed OAuth
// credential: its id and the track. A track never holds NUL, so the last
// NUL splits the two unambiguously.
func OAuthCredentialBinding(providerID, track string) string { return providerID + "\x00" + track }

// ValidOAuthTrack reports whether track is one oauth_credential accepts.
func ValidOAuthTrack(track string) bool { return track == OAuthTrackSIWC || track == OAuthTrackCodex }

// OAuthCredential is one row of oauth_credential.
type OAuthCredential struct {
	ProviderID string
	Track      string // OAuthTrackSIWC | OAuthTrackCodex
	// Secret is opaque; sealed at rest, bound to (provider id, track).
	// encoding/json leaves it out (and never fills it).
	Secret    []byte    `json:"-"`
	UpdatedAt time.Time // stored as UTC RFC3339 (whole seconds); zero on Put = now
}

// String, GoString, LogValue and Format leave the secret out when the
// credential itself is formatted or logged: as a value or a pointer, with
// any verb (%v, %+v, %#v, %s, %q, %x, ...), in a slice or a map, as an
// exported field of a struct that is printed, and as a slog attribute. Not
// covered, and callers must not do it: formatting Secret itself, or
// printing a struct that keeps an OAuthCredential in an unexported field
// (fmt cannot call methods on unexported fields, so %v / %+v of such a
// struct print the secret's bytes). json.Marshal omits Secret (its tag).
func (c OAuthCredential) String() string {
	return "[oauth credential provider=" + c.ProviderID + " track=" + c.Track + "]"
}
func (c OAuthCredential) GoString() string { return c.String() }
func (c OAuthCredential) LogValue() slog.Value {
	return slog.GroupValue(slog.String("provider", c.ProviderID), slog.String("track", c.Track))
}
func (c OAuthCredential) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, c.String()) }

// OAuthCredentialStore is the optional Store methods of oauth_credential
// (not part of the frozen Store interface: callers reach them with a type
// assertion, as SecretScrubber).
type OAuthCredentialStore interface {
	// PutOAuthCredential stores c as the provider's credential, replacing
	// the one it has (whatever its track) in one statement; nil only once
	// the write is done. ErrNotFound when there is no such provider.
	PutOAuthCredential(ctx context.Context, c OAuthCredential) error
	// GetOAuthCredential returns the provider's credential. ErrNotFound
	// when it has none or has one of another track; an error that is
	// secrets.ErrUndecryptable when no key opens it here.
	GetOAuthCredential(ctx context.Context, providerID, track string) (OAuthCredential, error)
	// DeleteOAuthCredential deletes the provider's credential (any track).
	// ErrNotFound when it has none.
	DeleteOAuthCredential(ctx context.Context, providerID string) error
	// HasOAuthCredential reports whether the provider has a stored
	// credential, of either track, readable or not (a missing provider has
	// none). Settings asks it before deleting a provider in a transaction:
	// the cascade then deletes the credential, and ScrubFreedSecrets has to
	// run afterwards (DeleteProvider itself checks it the same way).
	HasOAuthCredential(ctx context.Context, providerID string) (bool, error)
}

var _ OAuthCredentialStore = (*sqlStore)(nil)

var (
	errOAuthProvider = errors.New("db: an OAuth credential needs a provider id")
	errOAuthTrack    = errors.New("db: unknown OAuth credential track")
	errOAuthEmpty    = errors.New("db: an OAuth credential needs a secret")
	errOAuthSealed   = errors.New("db: an OAuth credential's secret must not be a sealed value")
)

// errOAuthUnreadable is what GetOAuthCredential returns for a credential no
// key opens: secrets.ErrUndecryptable, with no part of the value.
var errOAuthUnreadable = fmt.Errorf("db: the OAuth credential cannot be decrypted with this installation's key: %w", secrets.ErrUndecryptable)

// sealOAuth returns what is stored for a credential's secret: sealed for
// its provider and track, or as it comes without a data key.
func sealOAuth(providerID, track string, secret []byte) (string, error) {
	if !secrets.HasKey() {
		return string(secret), nil
	}
	return secrets.SealFor(SealPurposeOAuthCredential, OAuthCredentialBinding(providerID, track), secret)
}

// openOAuth returns the secret a stored value holds (see openStoredCurrent;
// current: sealed bound with the current key). A value in the unbound
// format (enc:v1:) is unreadable: nothing ever sealed one here, and it
// would open under any provider and track.
func openOAuth(providerID, track, stored string) (plain []byte, unreadable, current bool) {
	if secrets.IsSealed(stored) && !secrets.IsBound(stored) {
		return nil, true, false
	}
	p, bad, cur := openStoredCurrent(stored, SealPurposeOAuthCredential, OAuthCredentialBinding(providerID, track))
	if bad {
		return nil, true, false
	}
	return []byte(p), false, cur
}

func (s *sqlStore) PutOAuthCredential(ctx context.Context, c OAuthCredential) error {
	switch {
	case c.ProviderID == "":
		return errOAuthProvider
	case !ValidOAuthTrack(c.Track):
		return errOAuthTrack
	case len(c.Secret) == 0:
		return errOAuthEmpty
	case secrets.IsSealed(string(c.Secret)):
		// stored as it is it would read as sealed by this package
		return errOAuthSealed
	}
	// the provider first: a failed write on the secure path leaves its
	// clean-up mark behind (kvScrubPending)
	var one int
	if err := s.q.QueryRowContext(ctx, `SELECT 1 FROM provider WHERE id = ?`, c.ProviderID).Scan(&one); err != nil {
		return notFound(err)
	}
	stored, err := sealOAuth(c.ProviderID, c.Track, c.Secret)
	if err != nil {
		return err
	}
	at := c.UpdatedAt
	if at.IsZero() {
		at = time.Now()
	}
	const q = `INSERT INTO oauth_credential (provider_id, track, sealed, updated_at) VALUES (?,?,?,?)
		ON CONFLICT(provider_id) DO UPDATE SET track = excluded.track, sealed = excluded.sealed, updated_at = excluded.updated_at`
	args := []any{c.ProviderID, c.Track, stored, FormatTime(at)}
	if s.tx != nil {
		has, err := s.HasOAuthCredential(ctx, c.ProviderID)
		if err != nil {
			return err
		}
		if has {
			if err := s.markSecretCleanup(ctx); err != nil {
				return err
			}
		}
		_, err = s.q.ExecContext(ctx, q, args...)
		return oauthWriteErr(err)
	}
	compactErr, err := secureWrite(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, q, args...)
		return err
	})
	if err != nil {
		return oauthWriteErr(err)
	}
	if compactErr != nil {
		// The new credential is stored; the old one may stay in the WAL
		// until the next checkpoint (another connection was reading).
		slog.Warn("db: the replaced OAuth credential may remain in the database's WAL until the next checkpoint", "provider", c.ProviderID, "err", compactErr)
	}
	return nil
}

// oauthWriteErr maps the provider's foreign key (deleted meanwhile) to
// ErrNotFound. SQLite's constraint errors carry no value.
func oauthWriteErr(err error) error {
	if err != nil && strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
		return ErrNotFound
	}
	return err
}

func (s *sqlStore) GetOAuthCredential(ctx context.Context, providerID, track string) (OAuthCredential, error) {
	var c OAuthCredential
	var stored, at string
	err := s.q.QueryRowContext(ctx, `SELECT provider_id, track, sealed, updated_at FROM oauth_credential WHERE provider_id = ?`, providerID).
		Scan(&c.ProviderID, &c.Track, &stored, &at)
	if err != nil {
		return OAuthCredential{}, notFound(err)
	}
	if c.Track != track || stored == "" {
		return OAuthCredential{}, ErrNotFound
	}
	plain, unreadable, _ := openOAuth(c.ProviderID, c.Track, stored)
	if unreadable {
		warnUnreadable("oauth_credential", c.ProviderID)
		return OAuthCredential{}, errOAuthUnreadable
	}
	c.Secret = plain
	// a time that does not parse (written into the database by hand) is
	// zero: it must not cost the sign-in
	if t, err := time.Parse(time.RFC3339, at); err == nil {
		c.UpdatedAt = t
	}
	return c, nil
}

func (s *sqlStore) DeleteOAuthCredential(ctx context.Context, providerID string) error {
	const q = `DELETE FROM oauth_credential WHERE provider_id = ?`
	if s.tx != nil {
		if err := affectedOrNotFound(s.q.ExecContext(ctx, q, providerID)); err != nil {
			return err
		}
		return s.markSecretCleanup(ctx)
	}
	if has, err := s.HasOAuthCredential(ctx, providerID); err != nil {
		return err
	} else if !has {
		return ErrNotFound
	}
	var res sql.Result
	compactErr, err := secureWrite(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		var err error
		res, err = conn.ExecContext(ctx, q, providerID)
		return err
	})
	if err != nil {
		return err
	}
	if compactErr != nil {
		slog.Warn("db: the deleted OAuth credential may remain in the database's WAL until the next checkpoint", "provider", providerID, "err", compactErr)
	}
	return affectedOrNotFound(res, nil)
}

func (s *sqlStore) HasOAuthCredential(ctx context.Context, providerID string) (bool, error) {
	var n int
	err := s.q.QueryRowContext(ctx, `SELECT count(*) FROM oauth_credential WHERE provider_id = ?`, providerID).Scan(&n)
	return n > 0, err
}
