// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

// The risk confirmation of Experimental provider types (oai-step5, shared
// contract §6): such a type is off until the user has read its risk notice
// and confirmed it. The confirmation is kv experimental.<type>.ack, JSON
// {"at": RFC3339, "text_version": n} (n: the version of the notice text the
// user confirmed); it counts only while n >= ExperimentalTextVersion.
// Without one that counts (R104 S4, lead decision) a provider of the type
// cannot be created, changed, chosen for a role or named for a retry, and
// it is never ready (CredentialReady, state.RoleConfigured): one that came
// with an imported database waits for the notice to be confirmed here. It
// can still be deleted. Revoking deletes the confirmation and every
// provider of the type, with its credential.

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// KVExperimentalAckPrefix starts the kv key of a type's confirmation:
// KVExperimentalAckPrefix + type + ".ack" (an empty value = none: the Store
// has no kv delete). internal/relocate classifies kv keys by this prefix.
const KVExperimentalAckPrefix = "experimental."

const experimentalAckSuffix = ".ack"

// ExperimentalTextVersion is the version of the risk notice text of the
// Experimental types (R104 S3, lead decision). Add one whenever the notice
// changes in substance: from then on a confirmation of an older text no
// longer counts, so creating a provider of such a type, signing it in and
// using it all ask for the notice to be confirmed again.
// internal/state mirrors it (experimentalTextVersion; a test keeps the two
// the same).
const ExperimentalTextVersion = 2

// ExperimentalAck is a type's stored risk confirmation.
type ExperimentalAck struct {
	At          time.Time // when the user confirmed (UTC, whole seconds)
	TextVersion int       // the version of the notice text confirmed
}

// ackRecord is the JSON of kv experimental.<type>.ack.
type ackRecord struct {
	At          string `json:"at"`
	TextVersion int    `json:"text_version"`
}

func experimentalAckKey(ptype string) string {
	return KVExperimentalAckPrefix + ptype + experimentalAckSuffix
}

// loadAcks reads the confirmations of the Experimental types. A value that
// is not a valid record counts as none: the user is asked again rather than
// a notice being taken as read. invalid holds those values by type, for
// Load to warn about each one once.
func loadAcks(ctx context.Context, st db.Store) (acks map[string]ExperimentalAck, invalid map[string]string, err error) {
	acks, invalid = map[string]ExperimentalAck{}, map[string]string{}
	for _, t := range model.ProviderTypes {
		if !model.CapsFor(t).Experimental {
			continue
		}
		v, ok, err := st.GetKV(ctx, experimentalAckKey(t))
		if err != nil {
			return nil, nil, err
		}
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		a, valid := parseAck(v)
		if !valid {
			invalid[t] = v
			continue
		}
		acks[t] = a
	}
	return acks, invalid, nil
}

// warnInvalidAcks logs each invalid stored confirmation once per Service
// (Load runs after every write): a value already warned about is not
// warned about again until it changes.
func (s *Service) warnInvalidAcks(invalid map[string]string) {
	var warn []string
	s.mu.Lock()
	for t := range s.ackWarned {
		if _, still := invalid[t]; !still {
			delete(s.ackWarned, t)
		}
	}
	for t, v := range invalid {
		if w, ok := s.ackWarned[t]; !ok || w != v {
			if s.ackWarned == nil {
				s.ackWarned = map[string]string{}
			}
			s.ackWarned[t] = v
			warn = append(warn, t)
		}
	}
	s.mu.Unlock()
	for _, t := range warn {
		slog.Warn("settings: the stored risk confirmation is not valid; the notice will be shown again", "type", t)
	}
}

// parseAck decodes a stored confirmation; valid is false for anything but
// a record with an RFC3339 time and a text version of at least 1. Whether
// it covers the current notice is ackCovers.
func parseAck(v string) (a ExperimentalAck, valid bool) {
	var r ackRecord
	if err := json.Unmarshal([]byte(v), &r); err != nil || r.TextVersion < 1 {
		return ExperimentalAck{}, false
	}
	at, err := time.Parse(time.RFC3339, r.At)
	if err != nil {
		return ExperimentalAck{}, false
	}
	return ExperimentalAck{At: at.UTC(), TextVersion: r.TextVersion}, true
}

// ackCovers reports whether a stored confirmation covers the notice text of
// version current: it confirmed that version or a later one (a later one
// comes from a newer LectureFlow on the same data).
func ackCovers(a ExperimentalAck, current int) bool { return a.TextVersion >= current }

// experimentalType checks that ptype is a provider type that needs a risk
// confirmation.
func experimentalType(ptype string) error {
	if !model.ValidProviderType(ptype) {
		return userErr(ErrInvalid, CodeProviderTypeInvalid, nil, "提供商类型只能是 OpenAI 兼容（openai）或 Anthropic（anthropic）")
	}
	if !model.CapsFor(ptype).Experimental {
		return userErr(ErrInvalid, CodeExperimentalTypeInvalid, nil, "这种提供商类型不是实验性接入，不需要确认风险告知")
	}
	return nil
}

// ExperimentalAcked reports whether the user has confirmed the current risk
// notice (ExperimentalTextVersion) of provider type ptype here (cache
// only): a stored confirmation of an older text does not count. A type
// that is not Experimental needs no confirmation and reports true. An
// unknown type is an error (CodeProviderTypeInvalid).
func (s *Service) ExperimentalAcked(ptype string) (bool, error) {
	if !model.ValidProviderType(ptype) {
		return false, userErr(ErrInvalid, CodeProviderTypeInvalid, nil, "提供商类型只能是 OpenAI 兼容（openai）或 Anthropic（anthropic）")
	}
	return s.experimentalOK(ptype), nil
}

// ExperimentalAckOf returns the stored confirmation of an Experimental
// type as it is (cache only), also one of an older notice text: when it
// was given and which text version, for the settings page to show it and
// to say that the notice changed. Whether it counts is ExperimentalAcked.
// ok is false when there is none (and for every other type).
func (s *Service) ExperimentalAckOf(ptype string) (ExperimentalAck, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.acks[ptype]
	return a, ok
}

// experimentalNotAcked is the error for a provider of an Experimental type
// created, changed, chosen for a role or named for a retry while its
// current notice is not confirmed here.
func experimentalNotAcked() error {
	return userErr(ErrInvalid, CodeExperimentalNotAcked, nil, "使用这种实验性接入之前，请先阅读并确认风险告知")
}

// experimentalNotAckedInfo is SnapshotUsableInfo's reason for the same.
func experimentalNotAckedInfo() *model.ErrorInfo {
	return &model.ErrorInfo{Code: CodeExperimentalNotAcked, Detail: "使用这种实验性接入之前，请先阅读并确认风险告知"}
}

// experimentalOK reports whether providers of type ptype may be used here:
// always for a type that is not Experimental; for an Experimental one
// only while the current notice is confirmed (R104 S4: a provider that
// came with an imported database stays unusable until then). Cache only;
// under wmu the cache is the committed state.
func (s *Service) experimentalOK(ptype string) bool {
	if !model.CapsFor(ptype).Experimental {
		return true
	}
	a, ok := s.ExperimentalAckOf(ptype)
	return ok && ackCovers(a, ExperimentalTextVersion)
}

// AckExperimental records that the user confirmed the risk notice of the
// Experimental type ptype, now. textVersion is the version of the text the
// page showed and must be ExperimentalTextVersion (a page still showing an
// older text is refused, so a confirmation always names the notice in
// force). A confirmation stored before is replaced. Errors:
// CodeProviderTypeInvalid, CodeExperimentalTypeInvalid,
// CodeAckVersionInvalid {version: the current one} (all ErrInvalid).
func (s *Service) AckExperimental(ctx context.Context, ptype string, textVersion int) error {
	if err := experimentalType(ptype); err != nil {
		return err
	}
	if textVersion != ExperimentalTextVersion {
		return userErr(ErrInvalid, CodeAckVersionInvalid, map[string]any{"version": ExperimentalTextVersion},
			"风险告知的文案已更新到第 %d 版，请刷新页面，重新阅读后再确认", ExperimentalTextVersion)
	}
	b, _ := json.Marshal(ackRecord{At: db.Now(), TextVersion: textVersion})
	s.wmu.Lock()
	err := s.st.SetKV(ctx, experimentalAckKey(ptype), string(b))
	if err == nil {
		err = s.Load(ctx)
	}
	s.wmu.Unlock()
	if err != nil {
		return err
	}
	slog.Info("risk notice confirmed", "type", ptype, "text_version", textVersion)
	s.changed()
	return nil
}

// RevokeExperimental withdraws the confirmation of the Experimental type
// ptype and deletes every provider of that type, with its probe cache and
// its stored credential (the cascade of the provider row; the freed pages
// are scrubbed as DeleteProvider does). Signing out at the service (token
// revocation) is the auth package's: the caller does it first. Nothing
// changes when a role uses one of the providers: ErrProviderInUse
// (CodeProviderInUse with all those roles), as DeleteProvider. Old lecture
// snapshots that name a deleted provider are left as they are.
func (s *Service) RevokeExperimental(ctx context.Context, ptype string) error {
	if err := experimentalType(ptype); err != nil {
		return err
	}
	s.wmu.Lock()
	deleted := 0
	err := s.st.Tx(ctx, func(tx db.Store) error {
		deleted = 0
		provs, err := tx.ListProviders(ctx)
		if err != nil {
			return err
		}
		rows, err := tx.ListRoleSettings(ctx)
		if err != nil {
			return err
		}
		var mine []model.Provider
		used := map[string]bool{}
		for _, p := range provs {
			if p.Type != ptype {
				continue
			}
			mine = append(mine, p)
			for _, r := range rolesUsing(rows, p.ID) {
				used[r] = true
			}
		}
		if len(used) > 0 {
			var roles []string
			for _, r := range model.Roles {
				if used[r] {
					roles = append(roles, r)
				}
			}
			return inUseErr(roles)
		}
		for _, p := range mine {
			if err := archiveSubscription(ctx, tx, p); err != nil {
				return err
			}
			if err := tx.DeleteProvider(ctx, p.ID); err != nil {
				return err
			}
			if err := tx.SetKV(ctx, model.KVProviderModelsPref+p.ID, ""); err != nil {
				return err
			}
			deleted++
		}
		return tx.SetKV(ctx, experimentalAckKey(ptype), "")
	})
	if err == nil {
		err = s.Load(ctx)
	}
	s.wmu.Unlock()
	if err != nil {
		return err
	}
	slog.Info("experimental provider type switched off", "type", ptype, "providers_deleted", deleted)
	s.changed()
	return nil
}
