// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
// WCAG relative luminance of the specified, solid CSS colours. No rendered
// pixels, anti-aliasing, screen reader, browser or forced-colours claim.
import { readFile } from 'node:fs/promises';
import assert from 'node:assert/strict';
const root = process.argv[2] || new URL('../', import.meta.url);
const css = await readFile(new URL('style.css', root), 'utf8');
function rule(src, selector) {
  const match = Array.from(src.matchAll(/(?:^|\n)([^\n{}]+)\s*\{([^{}]*)\}/g)).find(m => m[1].trim() === selector);
  assert.ok(match, `expected CSS rule ${selector}`); return match[2];
}
function variable(block, property) {
  const v = block.match(new RegExp(`(?:^|;)\\s*${property}\\s*:[^;]*?var\\((--[\\w-]+)\\)`));
  assert.ok(v, `expected a colour variable in ${property}`); return v[1];
}
function colours(v) {
  const pair = css.match(new RegExp(`(?:^|\\n)\\s*${v}:\\s*light-dark\\((#[a-f0-9]{6}),\\s*(#[a-f0-9]{6})\\)`));
  assert.ok(pair, `expected opaque theme pair for ${v}`); return pair.slice(1, 3);
}
function L(hex) {
  const rgb = hex.slice(1).match(/../g).map(s => parseInt(s, 16) / 255).map(v => v <= .04045 ? v / 12.92 : ((v + .055) / 1.055) ** 2.4);
  return .2126 * rgb[0] + .7152 * rgb[1] + .0722 * rgb[2];
}
const ratio = (a, b) => (Math.max(L(a), L(b)) + .05) / (Math.min(L(a), L(b)) + .05);
assert.equal(ratio('#ffffff', '#000000'), 21); assert.equal(ratio('#616773', '#616773'), 1);
const primary = rule(css, '.btn-primary'), dlg = rule(css, '.dlg'), warn = rule(css, '.chip-warn');
const pairs = [
  ['primary', variable(primary, 'color'), variable(primary, 'background'), 4.5],
  ['focus ring / dialog', variable(rule(css, ':focus-visible'), 'outline'), variable(dlg, 'background'), 3],
  ['warning badge', variable(warn, 'color'), variable(warn, 'background'), 4.5],
];
// The independent OpenAI checkout has no CLI notice stylesheet.
if (process.argv[3] !== 'openai') {
  const local = await readFile(new URL('provider_anthropic.css', root), 'utf8');
  pairs.push(['CLI notice small text', variable(rule(css, '.dlg-hint'), 'color'), variable(rule(local, '.ccli-notice'), 'background'), 4.5]);
}
for (const [name, fg, bg, min] of pairs) {
  const f = colours(fg), b = colours(bg);
  const r = f.map((c, i) => ratio(c, b[i]));
  console.log(`${name}: ${fg}/${bg}, ${f[0]}/${b[0]}=${r[0].toFixed(2)}; ${f[1]}/${b[1]}=${r[1].toFixed(2)}; min=${min}`);
  assert.ok(r.every(x => x >= min), `${name} below the target contrast`);
}
