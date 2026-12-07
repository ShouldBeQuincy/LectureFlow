# Upstream reference

This package is written from scratch from OpenAI's public documentation of
"Sign in with ChatGPT" (the open-source / local app channel, "ChatGPT plan
usage"). No code was copied or translated: OpenAI's reference SDK
(`@siwc/local`, TypeScript) was neither read nor vendored, and there is no
Go SDK. The generic OAuth parts live in `internal/oauthkit` (RFC-based).

## Documentation it follows (read 2026-11-23)

The pages were read on 2026-11-23 by a read-only fetching agent and
summarised for this implementation; the protocol details below come from
that summary.

| Page | Used for |
|---|---|
| https://developers.openai.com/siwc/token-sharing-open-source (overview) | what the channel is; one record per issued client id + verified identity |
| …/token-sharing-open-source/sign-in | endpoints, authorization parameters (`client_id=dynamic_agent_client` at the first registration, `agent_name_hint`, `ext_agent_host_id` as `urn:uuid:<UUIDv4>`, `redirect_uri=http://127.0.0.1:<port>/auth/callback`, scope, `resource`, `state`, `nonce`, S256 PKCE), callback parameters, `error=access_denied`, code exchange, ID token checks, the `chatgpt.tokens.use.direct` check |
| …/token-sharing-open-source/token-reference | token answer fields, refresh request (no `scope`), 30-day rotating refresh tokens, serialised refreshes |
| …/token-sharing-open-source/errors-and-recovery | the six refresh codes that require a new sign-in, `invalid_client` as a configuration problem |
| …/token-sharing-open-source/profiles-and-sessions | sign-out: revocation at the discovery document's `revocation_endpoint` (`token`, `token_type_hint=refresh_token`, `client_id`; an empty 200 is success; retry network failures and 5xx; clear locally when unconfirmed), keep the client registration and the host id |
| …/token-sharing-open-source/preview-limitations | no device-code flow on this channel |
| https://openai.com/policies/sign-in-with-chatgpt-terms/ (effective 2026-11-04) | the app's own name (`agent_name_hint=LectureFlow`), tokens only through the supported flow, local storage under the user's control |

Standards: RFC 6749 (OAuth 2.0), RFC 7636 (PKCE), RFC 8252 (native apps,
loopback redirect), RFC 7009 (revocation), RFC 7515/7517/7518/7519 (JWS, JWK,
JWA, JWT), OpenID Connect Core 1.0 §3.1.3.7 (ID token validation), OpenID
Connect Discovery 1.0, RFC 9562 (UUIDv4).

## Not documented: assumptions to confirm against the real server

Each of these is an assumption made because the documentation does not say;
all need a real sign-in to confirm.

1. The code exchange of a first registration sends the client id issued in
   the callback, not `dynamic_agent_client`.
2. A sign-in with an already issued client id may or may not get `client_id`
   back in the callback; both are accepted (a different one replaces the
   stored registration). A first registration without `client_id` in the
   callback fails (`no_client_id`).
3. Issued client ids consist of RFC 3986 unreserved characters and `:`, at
   most 256 (examples look like `oaiapp_…`).
4. The issuer is exactly `https://auth.openai.com` (no trailing slash), and
   the discovery document's `issuer` equals it (the discovery document was
   not read).
5. `jwks_uri` and `revocation_endpoint` are on `auth.openai.com`; anything
   else is refused.
6. ID tokens are signed with RS256 by RSA keys (`kty` RSA) of the JWKS; any
   other `alg` is refused as unsupported. An `azp` claim, when present, must
   be the issued client id (also with a single audience).
7. Token endpoint errors use `{"error": "<code>"}` or
   `{"error": {"code": "<code>"}}`; both are read, on any non-200 status.
8. `earliest_refresh_at` (meaning and format undocumented) is read as "do
   not refresh before": an RFC 3339 string, or a number (≥ 1e12 Unix ms,
   ≥ 1e9 Unix s, else seconds from now); anything else is ignored. When an
   answer carries it, no proactive refresh happens before it, whatever the
   lifetime (real or assumed), even past the token's end; a 401 from the
   API (`Invalidate`) refreshes regardless.
9. Token answers carry `expires_in`; when it is missing or not a number,
   the documented 3600 s are assumed (logged, and shown as
   `Account.Warning` `no_expires_in`) instead of refusing the answer; a
   token that ends earlier is caught by the API's 401. The access token is used
   only when present and `token_type` is absent or `Bearer`. A 200 answer is
   refused as a whole only when it is not JSON: its new `refresh_token` is
   kept (saved, or revoked at a failed sign-in by the rules below) before
   any other field is judged; an answer whose access token is unusable
   leaves the access token empty and the next call refreshes.
10. A refresh answer without `refresh_token` (or with the same one) means no
    rotation; an `id_token` or `scope` in a refresh answer is ignored (the
    identity and the granted scopes are those of the sign-in).
11. Granted scopes: the token answer's `scope`, else the callback's `scope`,
    else the requested scope (RFC 6749 §5.1).
12. `ext_agent_host_id` is sent on every authorization request, also when
    re-authorizing with an issued client id.
13. A revocation answered with any 200 counts as success; 4xx answers are not
    retried.
14. Callback errors other than `access_denied`: `invalid_client` and
    `unauthorized_client` are treated as a configuration problem, the rest as
    an unexpected answer.
15. A refresh that fails after the request may have reached the server
    (connection lost while waiting for the answer) is not repeated within
    the call; the next call sends the same refresh token again, which is
    the only way forward: if the server did rotate it, that ends in one of
    the "sign in again" codes. Within one call, 5xx, 429 and connections
    that were never made are retried (3 attempts in all). "The rotated-away
    refresh token is never sent again" holds only for a rotation whose
    answer arrived but could not be saved.
16. A rejected refresh token (one of the six codes) may mean that another
    client on the same store rotated it: the store is read again and a
    newer credential found there is used (and refreshed once) instead of
    clearing anything; only a store that still holds the rejected token is
    cleared. A store that cannot be read, or holds what this version
    cannot parse, is left as it is (`store_unreadable`,
    `credential_invalid`). Whether the server ends the whole token family
    on a reuse is not documented; if it does, the adopted credential is
    rejected too and then cleared.
17. What a revocation ends besides the revoked refresh token (other grants
    of the same client and account?) is not documented. Hence, for a
    refresh token a sign-in obtains but does not keep, and for the one a
    sign-in replaces:
    - not signed in, sign-in fails (ID token refused, plan scope missing,
      credential not saved, no ID token): the new refresh token is revoked;
    - signed in, same account (`sub` equal), sign-in works: the credential
      is replaced, the previous refresh token is not revoked;
    - signed in, same account or an account that cannot be told (no
      verified ID token, store unreadable), sign-in fails: nothing is
      revoked, the current credential stays in use;
    - signed in, another account (`sub` differs): when the new credential is
      saved, the previous account's refresh token is revoked (one attempt;
      a failure is only logged); when the sign-in fails, the new refresh
      token is revoked and the current credential stays.

Rules 9 and 15–17 are this package's choices where the documentation is
silent; like the rest of this list they need a real sign-in to confirm.

Local policies (not protocol):

- Revocations at a sign-in follow rule 17 above (one attempt, best effort).
- The callback page is shown when the browser arrives, before the code
  exchange: its text says the sign-in was received or failed; the outcome is
  shown in the app.
- A request on the callback path without the sign-in's state (a stale tab,
  a page probing local ports) is answered and ignored; only the request with
  the right state decides the sign-in; after more than 16 such requests the
  sign-in ends as a state mismatch.
- After a temporary refresh failure, or a 200 answer without a usable
  access token, no refresh is sent for 15 s: the failure is returned again,
  or the current access token while it is still valid (and not rejected by
  a 401 meanwhile). A failed refresh never hides a still valid access
  token.
- Fetching the discovery document and the JWKS is tried 3 times when it
  fails temporarily before a sign-in fails.
- A sign-out cancels a sign-in in progress first and waits for it (at most
  10 s, and no longer than its context); a cancelled sign-in never commits
  afterwards.
- A sign-out of a stored credential that cannot be read or used clears it
  without a revocation (its refresh token is unknown) and reports
  HadCredential with the reason (the user may disconnect the app in the
  ChatGPT settings).
- `Close` (review R107): once it begins, the client sends no request and
  does not touch its store; it waits (at most 45 s) for the operation in
  progress, which sends no further attempt. A refresh token obtained by a
  sign-in that `Close` interrupted before the commit is neither stored nor
  revoked: it stays unused at the server until it expires.
