// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// oai-step5: provider_rules.js's isDeepSeek on the cases
// web/provider_family_test.go sends on stdin (JSON [[base_url,
// balance_api], ...]); prints the answers as JSON [true, false, ...] for the
// test to hold against settings.IsDeepSeek. With the argument "family" it
// reads provider views instead and prints providerFamilyOf of each.
// Started with the web directory as a file: URL.

import { readFileSync } from 'node:fs';

const base = process.argv[2];
const R = await import(new URL('provider_rules.js', base).href);
const input = JSON.parse(readFileSync(0, 'utf8'));
if (process.argv[3] === 'family') process.stdout.write(JSON.stringify(input.map((p) => R.providerFamilyOf(p))));
else process.stdout.write(JSON.stringify(input.map(([u, b]) => R.isDeepSeek(u, b))));
