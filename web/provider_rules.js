// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Provider rules shared by the settings page and onboarding: the limit
// ranges and the DeepSeek preset's limits (perf-llm), and whether a
// base_url edit moves a provider to another host (sec2-app L2: the back end
// then clears the stored key).

// Ranges of internal/settings (MaxConcurrencyLimit, MaxRPM); rpm 0 = no
// per-minute limit.
export const MAX_CONCURRENCY = 512;
export const MAX_RPM = 10000;

// DEEPSEEK_LIMITS are the DeepSeek preset's limits (packaging/components
// manifest, config.example.toml; web/perf_llm_test.go keeps them in step):
// DeepSeek limits concurrent requests per account and has no per-minute
// limit.
export const DEEPSEEK_LIMITS = Object.freeze({ max_concurrency: 64, rpm: 0 });

// OLD_LIMITS are the conservative presets of earlier versions (4 / 60, then
// 8 / 300). A DeepSeek provider at or below them is offered the new ones.
export const OLD_LIMITS = Object.freeze({ max_concurrency: 8, rpm: 300 });

// v3.2.x: the limits a new provider's dialog starts with, by type. An
// Anthropic account's limits depend on its usage tier, and a per-minute
// limit set here only slows the requests down (the API answers 429 when it
// is over, and the client lowers its concurrency): a few concurrent
// requests and no per-minute limit. Other types keep the earlier 4 / 60.
export const ANTHROPIC_LIMITS = Object.freeze({ max_concurrency: 4, rpm: 0 });
export const DEFAULT_LIMITS = Object.freeze({ max_concurrency: 4, rpm: 60 });

export function limitsPrefill(type, family = '') {
  // oai-step5: the DeepSeek choice of the provider dialog starts with the
  // DeepSeek preset's limits (the onboarding's), never the old ones it
  // would then be offered to replace (hasOldLimits)
  if (family === 'deepseek' && type === 'openai') return DEEPSEEK_LIMITS;
  return type === 'anthropic' ? ANTHROPIC_LIMITS : DEFAULT_LIMITS;
}

// oai-step5: the DeepSeek API's address, as the DeepSeek preset has it
// (internal/api/handlers_envkeys.go); the provider dialog's DeepSeek choice
// fills it in.
export const DEEPSEEK_BASE_URL = 'https://api.deepseek.com';

// The official page on Anthropic's rate limits (checked 2026-11-11; the
// older docs.anthropic.com address redirects here).
export const ANTHROPIC_RATE_LIMITS_URL = 'https://platform.claude.com/docs/en/api/rate-limits';

// Ranges of the v3.2.x role and general settings (internal/settings
// MaxTokensLimit, MaxBatch; model.DefaultLLMIdleTimeoutS; the idle timeout's
// bounds of the settings check, MinLLMIdleTimeoutS and MaxLLMIdleTimeoutS:
// 0 = off, else MIN..MAX). web/settings_v32x_test.go keeps them in step.
export const MAX_TOKENS_LIMIT = 1000000;
export const MAX_BATCH = 20;
export const DEFAULT_IDLE_TIMEOUT_S = 90;
export const MIN_IDLE_TIMEOUT_S = 30;
export const MAX_IDLE_TIMEOUT_S = 3600;

// v3.2.x P2 (user 2026-11-11; Claude models only after review R24): the
// translate batch an empty role setting means. The provider view's
// default_batch_claude (settings.ClaudeBatch: 10 on a provider of the
// Anthropic family that is not DeepSeek, 1 otherwise) applies to a Claude
// model: a name containing "claude" in any case (settings.IsClaudeModel),
// or any model of a provider type in CLAUDE_ONLY_TYPES (ccli-step3: the
// Claude Code CLI runs Claude's models only, and its aliases fable, opus,
// sonnet and haiku do not say "claude"; settings.IsClaudeModelOn). Every
// other model is 1. web/batch_default_test.go runs this and
// settings.DefaultBatch on the same cases, every provider type included.
export const CLAUDE_ONLY_TYPES = Object.freeze(['claude_cli']);
export function isClaudeModel(model) {
  return String(model || '').toLowerCase().includes('claude');
}
export function defaultBatch(prov, model) {
  const n = prov && Number.isInteger(prov.default_batch_claude) ? prov.default_batch_claude : 1;
  return n > 1 && (isClaudeModel(model) || CLAUDE_ONLY_TYPES.includes(prov.type)) ? n : 1;
}

// thinkingFloorsAtLow: the model cannot switch thinking off; "off" runs at
// the lowest level (effort low). Kept the same as anthropicAlwaysThinks in
// internal/llm/thinking.go, which decides what is sent: change one, change
// the other. There, after trimming and lower-casing: claude-opus-5-5 itself
// or followed by "-", "@" or "." (anthropicModelIs: dated, -latest, @…),
// and every id starting "claude-fable-" or "claude-mythos-" (R35 S3, per
// Anthropic's documentation). Not claude-opus-5, Sonnet 5 or Haiku 5.5
// (they can switch it off; Sonnet 5.5 thinks between tools), and nothing
// the back end would not run at effort low (a bare "claude-fable",
// "claude-mythos:beta", "claude-opus-5-5:…"): better no note than a wrong one.
export function thinkingFloorsAtLow(model) {
  return /^claude-(?:opus-5-5(?:$|[-@.])|fable-|mythos-)/.test(String(model || '').trim().toLowerCase());
}

function parse(u) {
  try {
    return new URL(String(u || '').trim());
  } catch {
    return null;
  }
}

const defaultPort = (scheme) => (scheme === 'https' ? '443' : scheme === 'http' ? '80' : '');

// ASCII letters A–Z only (db.BaseURLOrigin's asciiLower; no Unicode mapping).
const asciiLower = (s) => s.replace(/[A-Z]/g, (c) => String.fromCharCode(c.charCodeAt(0) + 32));

// Go's strings.TrimSpace (unicode.IsSpace), which BaseURLOrigin uses: also
// U+0085, not U+FEFF (String.prototype.trim is the other way round).
const goTrim = (s) =>
  s.replace(/^[\t\n\v\f\r \u0085\u00A0\u1680\u2000-\u200A\u2028\u2029\u202F\u205F\u3000]+/, '')
    .replace(/[\t\n\v\f\r \u0085\u00A0\u1680\u2000-\u200A\u2028\u2029\u202F\u205F\u3000]+$/, '');

// A byte outside ASCII, written as is or percent-encoded.
const NON_ASCII = /[^\x00-\x7f]|%[89a-fA-F][0-9a-fA-F]/;

const utf8 = new TextEncoder();

// Go's net/url host characters (shouldEscape(c, encodeHost) false): the
// letters, digits, unreserved marks, sub-delims, ":" (the port) and the
// brackets and <, >, " that url.Parse lets through.
const GO_HOST_CHAR = /^[A-Za-z0-9\-._~!$&'()*+,;=:[\]<>"]$/;

// validUserinfo of net/url.
const GO_USERINFO = /^[A-Za-z0-9\-._:~!$&'()*+,;=%@]*$/;

// goUnescape is net/url's unescape: the bytes s stands for, or null where Go
// refuses it (a "%" without two hex digits; in a host, an escaped ASCII byte
// other than %25, or an ASCII character a host cannot have).
function goUnescape(s, host) {
  const out = [];
  for (let i = 0; i < s.length; ) {
    if (s[i] === '%') {
      const hex = s.slice(i + 1, i + 3);
      if (!/^[0-9a-fA-F]{2}$/.test(hex)) return null;
      const v = parseInt(hex, 16);
      if (host && v < 0x80 && hex !== '25') return null;
      out.push(v);
      i += 3;
      continue;
    }
    const ch = String.fromCodePoint(s.codePointAt(i));
    if (host && ch < '\x80' && !GO_HOST_CHAR.test(ch)) return null;
    out.push(...utf8.encode(ch));
    i += ch.length;
  }
  return out;
}

// goParse is url.Parse(text) of Go 1.27 (text trimmed already) as far as
// the host depends on it: {scheme (lower case), host: the host's bytes
// without the port as Hostname() splits it off, or null when the URL has
// no authority, port, bracket: the host is an IP literal in brackets (its
// bytes are not read)}; null where Go refuses the URL. One reading for
// sameOrigin (db.BaseURLOrigin) and isDeepSeek (settings.IsDeepSeek).
function goParse(text) {
  const hash = text.indexOf('#');
  const u = hash < 0 ? text : text.slice(0, hash);
  if (hash >= 0 && !goUnescape(text.slice(hash + 1), false)) return null;
  if (/[\x00-\x1f\x7f]/.test(u)) return null;
  // getScheme: letters, then letters, digits, "+", "-", "." up to ":"
  let scheme = '';
  let rest = u;
  for (let i = 0; i < u.length; i++) {
    const c = u[i];
    if (/[A-Za-z]/.test(c)) continue;
    if (/[0-9+.-]/.test(c)) {
      if (i === 0) break;
      continue;
    }
    if (c === ':') {
      if (i === 0) return null;
      scheme = asciiLower(u.slice(0, i));
      rest = u.slice(i + 1);
    }
    break;
  }
  if (rest.endsWith('?') && rest.indexOf('?') === rest.length - 1) rest = rest.slice(0, -1);
  else if (rest.includes('?')) rest = rest.slice(0, rest.indexOf('?'));
  const out = { scheme, host: null, port: '', bracket: false };
  if (!rest.startsWith('/')) {
    if (scheme) return out; // opaque
    if (rest.split('/')[0].includes(':')) return null;
  }
  if ((scheme || !rest.startsWith('///')) && rest.startsWith('//')) {
    let auth = rest.slice(2);
    rest = '';
    const slash = auth.indexOf('/');
    if (slash >= 0) [auth, rest] = [auth.slice(0, slash), auth.slice(slash)];
    const at = auth.lastIndexOf('@');
    const hp = auth.slice(at + 1);
    // parseHost
    const open = hp.lastIndexOf('[');
    if (open > 0) return null;
    if (open === 0) {
      out.host = [];
      out.bracket = true;
    } else {
      let host = hp;
      const first = hp.indexOf(':');
      if (first >= 0) {
        const last = hp.lastIndexOf(':');
        // http(s): one colon at most (Go's strict colons); else the last one
        const i = last !== first && scheme !== 'http' && scheme !== 'https' ? last : first;
        if (!/^:[0-9]*$/.test(hp.slice(i))) return null;
        out.port = hp.slice(last + 1);
        host = hp.slice(0, last);
      }
      const bytes = goUnescape(host, true);
      if (!bytes) return null;
      out.host = bytes;
    }
    if (at >= 0) {
      const user = auth.slice(0, at);
      if (!GO_USERINFO.test(user) || !goUnescape(user, false)) return null;
    }
  }
  if (!goUnescape(rest, false)) return null;
  return out;
}

// goHost is what db.BaseURLOrigin reads from text (trimmed) with Go's
// url.Parse: {scheme, host (bytes), port}, or null where it is "raw:" (Go
// refuses the URL, or it has no scheme or no host). Only for text with a
// byte outside ASCII; an IP literal with one is left "raw:" (never a weaker
// check: a "raw:" origin equals only the same text, and then so does Go's),
// and so is text with a control character anywhere.
function goHost(text) {
  if (/[\x00-\x1f\x7f]/.test(text)) return null;
  const g = goParse(text);
  if (!g || !g.scheme || g.bracket || !g.host || !g.host.length) return null;
  return { scheme: g.scheme, host: g.host, port: g.port };
}

function originOf(u) {
  const text = goTrim(String(u || ''));
  // db.BaseURLOrigin (SEC8 low-1): a host with a byte outside ASCII (as
  // written or percent-encoded) is "idn:" + scheme, its bytes and the port,
  // equal only to the same bytes. new URL() would map it by IDNA first
  // ("Bücher.example", "bücher.example" and "xn--bcher-kva.example" all
  // become the last; "api" with a full-width "a", U+FF41, becomes "api"), so the dialog saw
  // one origin where the back end sees two and clears the key (SEC9
  // new-low-1). Text with no such byte is judged as before.
  if (NON_ASCII.test(text)) {
    const g = goHost(text);
    if (!g) return 'raw:' + text;
    if (g.host.some((b) => b >= 0x80)) {
      // the bytes, ASCII as is but "%", the rest as %XX: one text per host
      const hex = (b) => '%' + b.toString(16).toUpperCase().padStart(2, '0');
      const h = g.host.map((b) => (b >= 0x80 || b === 0x25 ? hex(b) : String.fromCharCode(b))).join('');
      return `idn:${g.scheme}://${h}:${g.port || defaultPort(g.scheme)}`;
    }
  }
  const x = parse(text);
  if (!x || !x.host) return 'raw:' + text;
  const scheme = x.protocol.replace(/:$/, '').toLowerCase();
  const port = x.port || defaultPort(scheme);
  return `${scheme}://${x.hostname.toLowerCase()}:${port}`;
}

// sameOrigin mirrors settings.SameOrigin (db.BaseURLOrigin): scheme, host
// and port; a host with a byte outside ASCII equals only the same bytes
// (originOf), so such an edit after which the back end clears the key is
// one the dialog warns about (web/provider_origin_test.go).
export function sameOrigin(a, b) {
  return originOf(a) === originOf(b);
}

// ---- oai-step5: the host as settings.IsDeepSeek reads it ----

// goHostname is url.Parse(strings.TrimSpace(raw)).Hostname() of Go 1.27
// (goParse): the host as text (escapes decoded, a byte sequence that is
// not UTF-8 read as U+FFFD, as strings.ToLower then has it), '' when the
// URL has none, "[" for an IP literal (never a domain name), or null when
// Go refuses the URL.
function goHostname(raw) {
  const g = goParse(goTrim(String(raw == null ? '' : raw)));
  if (!g) return null;
  if (g.bracket) return '[';
  return g.host ? new TextDecoder().decode(new Uint8Array(g.host)) : '';
}

// strings.ToLower of Go, as far as a comparison with an ASCII name needs it:
// A–Z, and the two letters Go lowers to ASCII (U+0130 to "i", U+212A KELVIN
// SIGN to "k"); everything else stays (it never equals ASCII text).
function goLowerASCII(s) {
  let out = '';
  for (const ch of s) {
    if (ch >= 'A' && ch <= 'Z') out += String.fromCharCode(ch.charCodeAt(0) + 32);
    else if (ch === '\u0130') out += 'i';
    else if (ch === '\u212A') out += 'k';
    else out += ch;
  }
  return out;
}

// hostIs: the host of base_url (as Go reads it, lower-cased) is domain or
// one of its subdomains.
function hostIs(baseURL, domain) {
  const h = goHostname(baseURL);
  if (!h) return false;
  const l = goLowerASCII(h);
  return l === domain || l.endsWith('.' + domain);
}

// isDeepSeek mirrors settings.IsDeepSeek: balance_api "deepseek", or the
// host of base_url (url.Parse after strings.TrimSpace, Hostname(),
// strings.ToLower) is deepseek.com or a subdomain of it.
// web/provider_family_test.go runs both on the same cases.
export function isDeepSeek(baseURL, balanceAPI) {
  return balanceAPI === 'deepseek' || hostIs(baseURL, 'deepseek.com');
}

// isOpenAIHost: base_url is on openai.com (the OpenAI Platform API; a relay
// or Azure's endpoints are other compatible services). The same reading as
// isDeepSeek; the back end has no such rule, it only names the family.
export function isOpenAIHost(baseURL) {
  return hostIs(baseURL, 'openai.com');
}

// providerFamilyOf: the family a provider view belongs to ('openai' |
// 'anthropic' | 'deepseek' | '' for another OpenAI-compatible service). A
// sign-in type's view names it (family); an API-key type's view does not,
// so it is read from the type and the address: DeepSeek first (as
// settings.IsDeepSeek, the address or the balance query), then Anthropic's
// type, then OpenAI's own host.
export function providerFamilyOf(p) {
  if (!p) return '';
  const caps = p.capabilities;
  if (caps && caps.auth && caps.auth !== 'api_key') return typeof p.family === 'string' ? p.family : '';
  if (isDeepSeek(p.base_url, p.balance_api)) return 'deepseek';
  if (p.type === 'anthropic') return 'anthropic';
  if (p.type === 'openai' && isOpenAIHost(p.base_url)) return 'openai';
  return '';
}

// markFamilyOf: the vendor whose mark a provider shows. As providerFamilyOf,
// but DeepSeek only by its host (deepseek.com or a subdomain): a provider
// that queries DeepSeek's balance at another address (a relay) is not
// shown with DeepSeek's mark. The dialog's family is providerFamilyOf.
export function markFamilyOf(p) {
  if (!p) return '';
  const caps = p.capabilities;
  if (caps && caps.auth && caps.auth !== 'api_key') return typeof p.family === 'string' ? p.family : '';
  if (hostIs(p.base_url, 'deepseek.com')) return 'deepseek';
  if (p.type === 'anthropic') return 'anthropic';
  if (p.type === 'openai' && isOpenAIHost(p.base_url)) return 'openai';
  return '';
}

// ---- oai-step5: capabilities (model.ProviderCaps, as the views send them) ----

// The capabilities of the two API-key types before the back end listed them
// (GET /api/provider-types): what the page did before the subscription
// providers, so an older back end or a missing list changes nothing.
const LEGACY_CAPS = Object.freeze({
  auth: 'api_key',
  wire: 'chat_completions',
  model_catalog: 'probe',
  effort: 'tiers4',
  max_output_tokens: true,
  temperature: true,
  batch: true,
  account_usage: 'none',
  reset_credits: false,
  equiv_cost: false,
  daily_budget: true,
  startup_ping: true,
  limit_reset_known: false,
  experimental: false,
});

// capsOf: the capabilities of a provider view: its own (a sign-in type's
// view carries them), else its type's from GET /api/provider-types (types:
// {type: {family, capabilities}}), else those of an API-key provider as the
// page has always treated one.
export function capsOf(p, types) {
  if (p && p.capabilities && typeof p.capabilities === 'object') return p.capabilities;
  const tv = p && types && types[p.type];
  if (tv && tv.capabilities) return tv.capabilities;
  return LEGACY_CAPS;
}

// signsIn: capabilities of a type that signs in instead of taking an API
// key (chatgpt_plan, codex_compat, claude_cli).
export function signsIn(caps) {
  return !!caps && !!caps.auth && caps.auth !== 'api_key';
}

// The server's model catalog of a provider (model_catalog "server"): its
// entries {id, display_name?, effort_levels?, default_effort?}, [] when it
// has none (not probed yet, or another kind of type).
export function catalogOf(p) {
  return p && Array.isArray(p.catalog) ? p.catalog.filter((c) => c && typeof c.id === 'string' && c.id) : [];
}

export function catalogEntry(p, id) {
  const v = String(id == null ? '' : id).trim();
  return (v && catalogOf(p).find((c) => c.id === v)) || null;
}

// Keep the classification in one place for settings, retry and onboarding.
export function modelRisk(id, entry = null) {
  const name = String(id || '').toLowerCase();
  if (name.includes('daybreak') || String(entry?.model_specialty || '').toLowerCase() === 'cyber') return 'daybreak';
  if (name.includes('mythos')) return 'mythos';
  return '';
}

export function riskOf(p, id) { return modelRisk(id, catalogEntry(p, id)); }
export function sortRiskModels(models, p) {
  return [...models].sort((a, b) => Number(!!riskOf(p, a)) - Number(!!riskOf(p, b)));
}
export function firstOrdinaryModel(models, p) {
  return sortRiskModels(models, p).find((m) => !riskOf(p, m)) || '';
}

export function formatCreditsBalance(value) {
  if (value == null || value === '') return '';
  const raw = String(value);
  if (!/^[+-]?(?:\d+(?:\.\d*)?|\.\d+)$/.test(raw.trim())) return raw;
  return raw.trim().replace(/(\.\d*?)0+$/, '$1').replace(/\.$/, '');
}

// A missing service_tiers field is an old, unknown cache; [] is known unsupported.
// An API-key provider whose view allows it (v3.4.1: OpenAI's own API,
// model.Provider.FastResponseFor) offers it for every model: api is true and
// the hint names the priority prices instead of plan usage.
export function fastResponseInfo(p, model) {
  const c = catalogEntry(p, model);
  if (!p || capsOf(p).fast_response !== true) return { available: false, reason: 'provider', speed: '' };
  if (capsOf(p).auth === 'api_key') return { available: true, reason: '', speed: '', api: true };
  if (!c || !Array.isArray(c.service_tiers)) return { available: false, reason: 'unknown', speed: '' };
  const tier = c.service_tiers.find((x) => x && x.id === 'priority');
  if (!tier) return { available: false, reason: 'model', speed: '' };
  const match = typeof tier.description === 'string' && tier.description.match(/(?:^|\s)(\d+(?:\.\d+)?)x speed\b/i);
  return { available: true, reason: '', speed: match ? match[1] : '' };
}

// The label of a catalog entry in a list: its display name and its id
// ("GPT-6.2 Sol · gpt-6.2-sol"), the id alone without a display name.
export function catalogLabel(c) {
  if (!c) return '';
  const name = typeof c.display_name === 'string' ? c.display_name.trim() : '';
  return name && name !== c.id ? `${name} · ${c.id}` : c.id;
}

// effortChoices: the reasoning effort a role can pick on provider p with
// model (caps.effort "per_model"): the model's levels from the catalog
// (lowest first), else `known` (RoleView.effort_levels: the back end's
// levels of the saved model) when the model is the saved one. [] when
// nothing is known: only "the model's default" is offered then. The
// default level the catalog names comes along (or '').
export function effortChoices(p, model, known = null, knownModel = '') {
  const c = catalogEntry(p, model);
  if (c && Array.isArray(c.effort_levels)) return { levels: c.effort_levels.filter((x) => typeof x === 'string' && x), def: typeof c.default_effort === 'string' ? c.default_effort : '' };
  if (Array.isArray(known) && String(model || '').trim() === String(knownModel || '').trim()) return { levels: known.filter((x) => typeof x === 'string' && x), def: '' };
  return { levels: [], def: '' };
}

// effortToSend: the effort a role or a retry sends: '' (left out: the
// model's default) unless the provider takes one per model and the level
// is one the model offers.
export function effortToSend(caps, effort, levels) {
  const v = String(effort == null ? '' : effort).trim();
  if (!v || !caps || caps.effort !== 'per_model') return '';
  return Array.isArray(levels) && levels.length && !levels.includes(v) ? '' : v;
}

// isDeepSeekAPI: the provider talks to DeepSeek's own API (a relay may have
// limits of its own, so only the official host counts).
export function isDeepSeekAPI(p) {
  const x = p && parse(p.base_url);
  return !!x && x.hostname.toLowerCase() === 'api.deepseek.com';
}

// hasOldLimits: a DeepSeek provider still at (or below) the old
// conservative limits; the settings page suggests the preset's limits (it
// never changes them by itself).
export function hasOldLimits(p) {
  if (!isDeepSeekAPI(p)) return false;
  const rpm = Number(p.rpm) || 0;
  return Number(p.max_concurrency) <= OLD_LIMITS.max_concurrency || (rpm > 0 && rpm <= OLD_LIMITS.rpm);
}

// The provider's requests go to base_url — trailing slashes removed, as
// internal/llm does — followed by the type's path (/chat/completions,
// /v1/messages). The dialog's hint names that address as typed (3.2.0 L18:
// a literal "{base_url}" read as a placeholder left unfilled).
// endpointParts(text, mark, base): text is the hint with mark where
// {base_url} goes; returns [before, address, after], the address being base
// (or "https://…" while the field is empty) with the path the text writes
// right after it (a full stop that ends the sentence is not part of it);
// [text] when the text has no mark.
export function endpointParts(text, mark, base) {
  const at = text.indexOf(mark);
  if (at < 0) return [text];
  const after = text.slice(at + mark.length);
  const path = /^[\w/-]*(?:\.[\w-]+)*/.exec(after)[0];
  const b = String(base || '').trim().replace(/\/+$/, '') || 'https://…';
  return [text.slice(0, at), b + path, after.slice(path.length)];
}
