// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

// The stores of the login clients over the database: the provider's
// credential (oauth_credential, its own track only; both tracks), and the
// installation's host id and client registration (kv, official track
// only: the experimental track keeps no kv row).

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"lectureflow/internal/chatgptauth"
	"lectureflow/internal/codexauth"
	"lectureflow/internal/db"
	"lectureflow/internal/secrets"
)

// kv rows of the official track (one for the whole installation, shared by
// every chatgpt_plan provider).
const (
	// KVHostID is the installation's host id of the official sign-in
	// (ext_agent_host_id, urn:uuid:<UUIDv4>). Plain text: it identifies
	// nothing about the user and is not a credential.
	KVHostID = "chatgpt.host_id"
	// KVSIWCClientID is the client id the official track's dynamic
	// registration issued to this installation. Sealed at rest
	// (db.SealedKVKeys) and removed from backups and copies without
	// credentials; once removed (or unreadable here) the next sign-in
	// registers again with the same host id.
	KVSIWCClientID = "chatgpt.siwc.client_id"
)

// kvStore is the part of db.Store the kv stores use.
type kvStore interface {
	GetKV(ctx context.Context, key string) (string, bool, error)
	SetKV(ctx context.Context, key, value string) error
}

// secretKV deletes a kv row leaving no copy (db.Store's SQLite
// implementation; colab.SecretKV): value "" deletes the row.
type secretKV interface {
	SetSecretKV(ctx context.Context, key, value string) error
}

// errOtherTrack: Save found a credential of the other track (CodeOtherTrack).
var errOtherTrack = errors.New("subauth: the provider holds a credential of the other sign-in track; it is not overwritten")

// credStore is the CredentialStore (chatgptauth's or codexauth's) of one
// provider on one track. Only that track's row is read, written or
// deleted: a row of the other track (the provider's type changed behind
// the app's back) reads as "none", is never deleted by it, and is not
// overwritten (Save refuses).
type credStore struct {
	st    db.OAuthCredentialStore
	id    string
	track string
}

var (
	_ chatgptauth.CredentialStore = (*credStore)(nil)
	_ codexauth.CredentialStore   = (*credStore)(nil)
)

// Load is (nil, nil) when the provider has no credential of this track
// (db.ErrNotFound); a credential no data key opens returns the store's
// error as it is (errors.Is secrets.ErrUndecryptable), never "none".
func (c *credStore) Load(ctx context.Context) ([]byte, error) {
	cred, err := c.st.GetOAuthCredential(ctx, c.id, c.track)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(cred.Secret) == 0 {
		return nil, nil
	}
	return cred.Secret, nil
}

// Save replaces the provider's credential of this track (db: nil only once
// written). db.PutOAuthCredential replaces whatever the provider holds, so
// a row of the other track is looked for first and refused (errOtherTrack).
func (c *credStore) Save(ctx context.Context, secret []byte) error {
	_, err := c.st.GetOAuthCredential(ctx, c.id, c.track)
	switch {
	case errors.Is(err, db.ErrNotFound):
		// none of this track: none at all, or one of the other track
		has, herr := c.st.HasOAuthCredential(ctx, c.id)
		if herr != nil {
			return herr
		}
		if has {
			return errOtherTrack
		}
	case errors.Is(err, secrets.ErrUndecryptable) && !secrets.HasKey():
		// sealed, and no data key in this run: it may open after a restart
		// (CodeDataKeyUnavailable); a credential written now would replace
		// it, in the clear
		return err
	case err != nil && !errors.Is(err, secrets.ErrUndecryptable):
		return err
	}
	return c.st.PutOAuthCredential(ctx, db.OAuthCredential{ProviderID: c.id, Track: c.track, Secret: secret})
}

// Clear deletes the provider's credential when it is of this track
// (readable, or sealed for another installation's key); none, or one of
// the other track, is success. A sealed one while this run has no data key
// is kept (the store's error is returned): it may open after a restart.
func (c *credStore) Clear(ctx context.Context) error {
	_, err := c.st.GetOAuthCredential(ctx, c.id, c.track)
	switch {
	case errors.Is(err, db.ErrNotFound):
		return nil
	case errors.Is(err, secrets.ErrUndecryptable) && !secrets.HasKey():
		return err
	case err != nil && !errors.Is(err, secrets.ErrUndecryptable):
		return err
	}
	if err := c.st.DeleteOAuthCredential(ctx, c.id); err != nil && !errors.Is(err, db.ErrNotFound) {
		return err
	}
	return nil
}

// hostIDStore is chatgptauth.HostIDStore over kv KVHostID.
type hostIDStore struct{ kv kvStore }

var _ chatgptauth.HostIDStore = hostIDStore{}

func (h hostIDStore) Load(ctx context.Context) (string, error) {
	v, ok, err := h.kv.GetKV(ctx, KVHostID)
	if err != nil || !ok {
		return "", err
	}
	return v, nil
}

func (h hostIDStore) Save(ctx context.Context, id string) error {
	return h.kv.SetKV(ctx, KVHostID, id)
}

// clientIDStore is chatgptauth.ClientIDStore over the sealed kv
// KVSIWCClientID. A value no key of this installation opens while this run
// has a data key (the data directory came from elsewhere) reads as absent
// (db.GetKV): the next sign-in registers again and replaces it. A sealed
// value while this run has no data key is treated like a credential in
// that state (credStore, CodeDataKeyUnavailable): it may open after a
// restart, so it is neither read as absent, nor overwritten (in the
// clear), nor deleted (registrationSealed).
type clientIDStore struct{ kv kvStore }

var _ chatgptauth.ClientIDStore = clientIDStore{}

// errRegistrationSealed: the stored registration is sealed and this run
// has no data key (errors.Is secrets.ErrUndecryptable, so toError makes it
// KindStorage / CodeDataKeyUnavailable).
var errRegistrationSealed = fmt.Errorf("subauth: the stored client registration cannot be read in this run (no data key): %w", secrets.ErrUndecryptable)

func (s clientIDStore) Load(ctx context.Context) (string, error) {
	v, ok, err := s.kv.GetKV(ctx, KVSIWCClientID)
	if err != nil {
		return "", err
	}
	if !ok {
		if sealed, _ := s.registrationSealed(ctx); sealed {
			return "", errRegistrationSealed
		}
		return "", nil
	}
	return v, nil
}

func (s clientIDStore) Save(ctx context.Context, clientID string) error {
	if sealed, err := s.registrationSealed(ctx); err != nil || sealed {
		if err == nil {
			err = errRegistrationSealed
		}
		return err
	}
	return s.kv.SetKV(ctx, KVSIWCClientID, clientID)
}

// Clear deletes the row (leaving no copy where the store can), so that
// nothing counts as a stored credential afterwards; refused while the row
// is sealed and this run has no data key.
func (s clientIDStore) Clear(ctx context.Context) error {
	if sealed, err := s.registrationSealed(ctx); err != nil || sealed {
		if err == nil {
			err = errRegistrationSealed
		}
		return err
	}
	if sk, ok := s.kv.(secretKV); ok {
		return sk.SetSecretKV(ctx, KVSIWCClientID, "")
	}
	return s.kv.SetKV(ctx, KVSIWCClientID, "")
}

// registrationSealed reports whether this run has no data key and the
// registration row holds a sealed value no key opens (db.SecretInspector
// lists it). False when the run has a key, and when the store cannot tell
// (it is not a db.SecretInspector: then the row reads as db.GetKV says).
func (s clientIDStore) registrationSealed(ctx context.Context) (bool, error) {
	if s.kv == nil || secrets.HasKey() {
		return false, nil
	}
	ins, ok := s.kv.(db.SecretInspector)
	if !ok {
		return false, nil
	}
	_, kv, err := ins.UnreadableSecrets(ctx)
	if err != nil {
		return false, err
	}
	return slices.Contains(kv, KVSIWCClientID), nil
}
