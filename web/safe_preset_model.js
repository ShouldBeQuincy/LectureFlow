// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import { riskOf, firstOrdinaryModel } from './provider_rules.js';

// Both the settings preset preview and the onboarding apply path use this
// choice. A preset may propose a risk model, but cannot select it for the user.
export function safePresetModel(provider, proposed) {
  return riskOf(provider, proposed) ? firstOrdinaryModel(provider?.models || [], provider) : proposed;
}
