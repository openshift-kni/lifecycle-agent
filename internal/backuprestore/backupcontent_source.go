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
	"fmt"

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
// (read-only). It resolves the referenced CRs and runs the shared two-layer validator
// (ValidateBackupSelection) against their selection models. At Prep validation is
// non-terminal: any error — a resolution/API failure or a validation finding —
// requeues Prep rather than failing it, since BackupContent is re-validated terminally
// at Upgrade pre-pivot and a misconfiguration can still be corrected before the upgrade
// window. The resolution and validation errors are each checked right after their call
// and returned (requeue); findings are always logged in full first so the controller
// log keeps the complete detail even when the returned (condition) message is summarised.
func (h *BRHandler) ValidateBackupContent(ctx context.Context, backupContent []ibuv1.BackupContentRef) error {
	backupContents, refFindings, resolveErr := h.resolveBackupContentRefs(ctx, backupContent)
	if resolveErr != nil {
		if len(refFindings) > 0 {
			h.Log.Info("BackupContent validation findings", "findings", findingStrings(refFindings))
		}
		return fmt.Errorf("failed to resolve backup content references: %w", resolveErr)
	}

	models := make([]SelectionModel, 0, len(backupContents))
	for i := range backupContents {
		models = append(models, backupContentToSelectionModel(&backupContents[i]))
	}

	valFindings, valErr := h.ValidateBackupSelection(ctx, models)
	if valErr != nil {
		if len(valFindings) > 0 {
			h.Log.Info("BackupContent validation findings", "findings", findingStrings(valFindings))
		}
		return fmt.Errorf("failed to validate backup content: %w", valErr)
	}

	// Findings are non-terminal at Prep: return them so Prep requeues with a meaningful
	// message, after logging the full set.
	findings := make([]Finding, 0, len(refFindings)+len(valFindings))
	findings = append(findings, refFindings...)
	findings = append(findings, valFindings...)
	if len(findings) > 0 {
		h.Log.Info("BackupContent validation failed", "findings", findingStrings(findings))
		return fmt.Errorf("backup content validation failed: %s", findingsMessage(findings))
	}

	h.Log.Info("BackupContent validated", "backupContent", backupContent)
	return nil
}
