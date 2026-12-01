/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package backuprestore

import (
	"context"

	backupcontentv1 "github.com/openshift-kni/lifecycle-agent/api/backupcontent/v1"
	ibuv1 "github.com/openshift-kni/lifecycle-agent/api/imagebasedupgrade/v1"
)

// This file is the BackupContent adapter onto the source-independent selection
// model and validator (selection.go). It is the only part of the validation layer
// that references BackupContentSpec, so the follow-up ConfigMap/Velero source can
// reuse every rule by supplying its own adapter.

// backupContentToSelectionModel maps a BackupContent CR into the source-independent
// SelectionModel: the namespaced/cluster-scoped included and excluded lists
// collapse into tagged ResourceEntry slices, and the top-level labelSelector is
// carried as-is (the validator applies it only to unnamed includes).
func backupContentToSelectionModel(bc *backupcontentv1.BackupContent) SelectionModel {
	spec := bc.Spec
	m := SelectionModel{
		SourceName:    bc.Name,
		Namespaces:    spec.Namespaces,
		LabelSelector: spec.LabelSelector,
	}
	for _, e := range spec.NamespacedResources {
		m.Included = append(m.Included, ResourceEntry{Kind: e.Kind, Names: e.Names, Scope: ScopeNamespaced})
	}
	for _, e := range spec.ClusterScopedResources {
		m.Included = append(m.Included, ResourceEntry{Kind: e.Kind, Names: e.Names, Scope: ScopeClusterScoped})
	}
	for _, e := range spec.ExcludedNamespacedResources {
		m.Excluded = append(m.Excluded, ResourceEntry{Kind: e.Kind, Names: e.Names, Scope: ScopeNamespaced})
	}
	for _, e := range spec.ExcludedClusterScopedResources {
		m.Excluded = append(m.Excluded, ResourceEntry{Kind: e.Kind, Names: e.Names, Scope: ScopeClusterScoped})
	}
	return m
}

// ValidateBackupContent validates the configured spec.backupContent during Prep
// (read-only). It resolves the referenced CRs, runs every shared rule against
// their selection models in one pass, and splits the result: terminal findings
// become a single aggregated BRFailedValidationError (so Prep fails terminally,
// no requeue), warning findings are logged to the controller log and returned as
// strings for the caller, and a transient discovery/API failure is returned as a
// plain error so Prep requeues instead of failing.
func (h *BRHandler) ValidateBackupContent(ctx context.Context, backupContent []ibuv1.BackupContentRef) ([]string, error) {
	// Collect findings from both passes before acting on any transient error: a
	// terminal configuration finding (e.g. a missing reference) must fail Prep
	// terminally even if a later lookup failed transiently, since requeuing would
	// never make a known-bad configuration valid.
	backupContents, refFindings, resolveErr := h.resolveBackupContentRefs(ctx, backupContent)

	models := make([]SelectionModel, 0, len(backupContents))
	for i := range backupContents {
		models = append(models, backupContentToSelectionModel(&backupContents[i]))
	}

	ruleFindings, ruleErr := h.ValidateSelectionModels(ctx, models, StagePrep)

	all := make([]Finding, 0, len(refFindings)+len(ruleFindings))
	all = append(all, refFindings...)
	all = append(all, ruleFindings...)
	terminal, warnings := splitFindings(all)

	if len(terminal) > 0 {
		h.Log.Info("BackupContent validation failed", "terminalFindings", findingStrings(terminal))
		return findingStrings(warnings), NewBRFailedValidationError("Backup", findingsMessage(terminal))
	}

	// No terminal finding is known. If a lookup failed transiently, propagate it so
	// Prep requeues rather than reporting an incomplete validation as successful.
	if resolveErr != nil {
		return nil, resolveErr
	}
	if ruleErr != nil {
		return nil, ruleErr
	}

	for _, w := range warnings {
		h.Log.Info("WARNING: BackupContent validation", "finding", w.String())
	}
	h.Log.Info("BackupContent validated", "backupContent", backupContent, "warnings", len(warnings))
	return findingStrings(warnings), nil
}
