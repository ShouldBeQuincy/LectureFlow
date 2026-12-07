// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// Independent review (2026-12-01): the front end's modelRisk / riskOf on the
// cases of web/review_tier_risk_test.go (stdin, JSON [[id, specialty]]),
// answered as JSON on stdout for the Go side to compare with model.ModelRisk.

import { modelRisk, riskOf, sortRiskModels, firstOrdinaryModel } from '../provider_rules.js';

let input = '';
for await (const chunk of process.stdin) input += chunk;
const cases = JSON.parse(input);
const out = cases.map(([id, specialty]) => ({
  risk: modelRisk(id, { model_specialty: specialty }),
  inCatalog: riskOf({ catalog: [{ id, model_specialty: specialty }] }, id),
}));
const ids = cases.map(([id]) => id);
const p = { catalog: cases.map(([id, specialty]) => ({ id, model_specialty: specialty })) };
process.stdout.write(JSON.stringify({ out, sorted: sortRiskModels(ids, p), first: firstOrdinaryModel(ids, p) }));
