// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package model

import (
	"sort"
	"strings"
)

// ModelRisk identifies models needing an explicit user choice in the UI.
// It is advisory: settings and requests remain allowed.
func ModelRisk(id, specialty string) string {
	name := strings.ToLower(id)
	if strings.Contains(name, "daybreak") || strings.EqualFold(specialty, "cyber") {
		return "daybreak"
	}
	if strings.Contains(name, "mythos") {
		return "mythos"
	}
	return ""
}

func FirstOrdinaryModel(models []string) string {
	for _, id := range models {
		if ModelRisk(id, "") == "" {
			return id
		}
	}
	return ""
}

func RiskInCatalog(id string, catalog []CatalogModel) string {
	for _, entry := range catalog {
		if entry.ID == id {
			return ModelRisk(id, entry.ModelSpecialty)
		}
	}
	return ModelRisk(id, "")
}

func FirstOrdinaryCatalogModel(models []string, catalog []CatalogModel) string {
	for _, id := range models {
		if RiskInCatalog(id, catalog) == "" {
			return id
		}
	}
	return ""
}

func SortRiskModels(models []string, catalog []CatalogModel) {
	sort.SliceStable(models, func(i, j int) bool {
		return RiskInCatalog(models[i], catalog) == "" && RiskInCatalog(models[j], catalog) != ""
	})
}
