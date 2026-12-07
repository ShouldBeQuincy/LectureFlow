// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package db

import (
	"context"
	"testing"

	"lectureflow/internal/model"
)

// provider.allow_overage (migration 016) is read and written with
// model.Provider.AllowOverage: off by default, kept by every update that
// carries it, and left alone by the writes that do not touch the row.
func TestProviderAllowOverage(t *testing.T) {
	ctx := context.Background()
	st := openTest(t).(*sqlStore)
	raw := func(id string) int {
		t.Helper()
		var v int
		if err := st.db.QueryRow(`SELECT allow_overage FROM provider WHERE id = ?`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	get := func(id string) model.Provider {
		t.Helper()
		p, err := st.GetProvider(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	// default: off
	if err := st.InsertProvider(ctx, oauthProvider("p1")); err != nil {
		t.Fatal(err)
	}
	if get("p1").AllowOverage || raw("p1") != 0 {
		t.Fatalf("default: %v %d", get("p1").AllowOverage, raw("p1"))
	}
	// a row written without the column (an older writer) reads off too
	if _, err := st.db.Exec(`INSERT INTO provider (id, name, type, base_url, api_key, created_at) VALUES ('p0', 'Old', 'openai', '', '', ?)`, Now()); err != nil {
		t.Fatal(err)
	}
	if get("p0").AllowOverage {
		t.Fatal("a row without the column reads on")
	}

	// round trip
	p := oauthProvider("p2")
	p.Type = model.ProviderCodexCompat
	p.AllowOverage = true
	if err := st.InsertProvider(ctx, p); err != nil {
		t.Fatal(err)
	}
	if !get("p2").AllowOverage || raw("p2") != 1 {
		t.Fatalf("inserted on: %v %d", get("p2").AllowOverage, raw("p2"))
	}
	ps, err := st.ListProviders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	on := map[string]bool{}
	for _, p := range ps {
		on[p.ID] = p.AllowOverage
	}
	if len(on) != 3 || on["p0"] || on["p1"] || !on["p2"] {
		t.Fatalf("ListProviders %v", on)
	}

	// every update writes it
	p1 := get("p1")
	p1.AllowOverage = true
	if err := st.UpdateProvider(ctx, p1); err != nil {
		t.Fatal(err)
	}
	if !get("p1").AllowOverage {
		t.Fatal("UpdateProvider did not turn it on")
	}
	p1.AllowOverage = false
	if err := st.UpdateProviderKeepKey(ctx, p1); err != nil {
		t.Fatal(err)
	}
	if get("p1").AllowOverage {
		t.Fatal("UpdateProviderKeepKey did not turn it off")
	}
	p1.AllowOverage = true
	if err := st.UpdateProviderClearKey(ctx, p1); err != nil {
		t.Fatal(err)
	}
	if !get("p1").AllowOverage || raw("p1") != 1 {
		t.Fatal("UpdateProviderClearKey did not turn it on")
	}
	// an update carrying the other fields only keeps what the caller read
	p2 := get("p2")
	p2.RPM = 99
	if err := st.UpdateProvider(ctx, p2); err != nil {
		t.Fatal(err)
	}
	if got := get("p2"); !got.AllowOverage || got.RPM != 99 {
		t.Fatalf("after another field changed: %+v", got)
	}
	// with an API key on the secure path (a changed key) as well
	k := provider("k1", fakeKeyA)
	if err := st.InsertProvider(ctx, k); err != nil {
		t.Fatal(err)
	}
	k.APIKey, k.AllowOverage = fakeKeyB, true
	if err := st.UpdateProvider(ctx, k); err != nil {
		t.Fatal(err)
	}
	if got := get("k1"); !got.AllowOverage || got.APIKey != fakeKeyB {
		t.Fatalf("secure update: %v %q", got.AllowOverage, got.APIKey)
	}
}
