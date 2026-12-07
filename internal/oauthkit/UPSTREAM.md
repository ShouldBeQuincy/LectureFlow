# Upstream reference

No upstream code: this package is written from the standards below (read
2026-11-23), with the repository's Colab sign-in (`internal/colab/login.go`)
as the model for the state machine. It holds no provider identity; the
provider packages (`internal/chatgptauth`) build on it.

| Standard | Used for |
|---|---|
| RFC 7636 (PKCE) §4.1, §4.2, Appendix B | 32-byte verifier from `crypto/rand`, S256 challenge, the test vector |
| RFC 6749 (OAuth 2.0) §3.1, §4.1.2, §4.1.2.1, §10.12 | callback parameters (no repeats), error responses, state checked (a request without the state is ignored, not taken as the answer: a local policy, at most 16 of them) |
| RFC 8252 (native apps) §7.3, §8.3 | loopback redirect on the IP literal `127.0.0.1` (not `localhost`), any port, listener only during the sign-in |
| OpenID Connect Core 1.0 §3.1.2.1 | the nonce |
