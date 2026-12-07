// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package relocate

// Independent review of the security line, round 3 (2026-12-07): the row an
// import left without an address, when the user enters a key for it before
// the address. Test values only.

import (
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/secrets"
	"lectureflow/internal/settings"
)

// A key entered for the row whose address the import emptied is not saved
// and goes nowhere: no request leaves until the row has an address again,
// and then the key goes to that address only.
func TestReviewSecR3KeyForRowWithoutAddress(t *testing.T) {
	ctx := t.Context()
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	if err := secrets.SetKey(r3Local); err != nil {
		t.Fatal(err)
	}
	e := newImportEnv(t)
	editSource(t, e, `INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES
		('noaddr','No address','openai','remote.example.invalid/v1?sig=fixture','`+relocKeyA+`','2026-01-01T00:00:00Z')`)
	if shown := secImport(t, e, "No address"); shown.URL != "" || shown.Credential != "discarded" {
		t.Fatalf("preview: %+v", shown)
	}
	if got := providerKey(t, filepath.Join(e.cur, DBName), "noaddr"); got != reenterCredential {
		t.Fatalf("stored api_key %q", got)
	}
	st, svc := secSettings(t, &importEnv{src: e.cur}, nil)
	defer st.Close()
	var sent []string
	client := llm.NewWithSettings(svc, nil, nil, t.TempDir(), &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		sent = append(sent, r.URL.String()+" "+r.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"model":"fixture","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))}, nil
	})})
	snap := model.LLMSnapshot{ProviderID: "noaddr", Model: "fixture"}
	const entered = "sk-test-review-entered-0001"
	key := entered
	// the settings service takes no key while the address is empty
	if _, err := svc.UpdateProvider(ctx, "noaddr", settings.ProviderInput{APIKey: &key}); err == nil {
		t.Error("a key was saved for a provider without an address")
	}
	_, cerr := client.Complete(llm.WithTarget(ctx, snap), model.RoleSummary, "s", "u", false)
	if len(sent) != 0 {
		t.Errorf("a request left for a provider without an address: %v", sent)
	}
	if cerr == nil {
		t.Errorf("the request of a provider without an address succeeded")
	}
	base := "https://remote.example.invalid/v1"
	if _, err := svc.UpdateProvider(ctx, "noaddr", settings.ProviderInput{BaseURL: &base, APIKey: &key}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Complete(llm.WithTarget(ctx, snap), model.RoleSummary, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || sent[0] != base+"/chat/completions Bearer "+entered {
		t.Errorf("after the address is entered: %v", sent)
	}
	for _, s := range sent {
		if strings.Contains(s, "reenter") || strings.Contains(s, relocKeyA) {
			t.Errorf("the marker or the discarded key was sent: %s", s)
		}
	}
	if svc.KeyUnreadable("noaddr") {
		t.Error("the row is still listed for re-entry after a key was entered")
	}
}
