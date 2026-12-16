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
	"testing"

	backupcontentv1 "github.com/openshift-kni/lifecycle-agent/api/backupcontent/v1"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestBackupSpecToSelectionModel verifies the Velero BackupSpec -> SelectionModel field
// mapping: namespaces, the scoped included/excluded resource-type lists (each becoming an
// unnamed, scope-tagged entry), and the label selector carried as-is.
func TestBackupSpecToSelectionModel(t *testing.T) {
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}}
	spec := BackupSpec{
		Name:                             "b1",
		IncludedNamespaces:               []string{"ns1", "ns2"},
		IncludedNamespaceScopedResources: []string{"configmaps", "secrets"},
		IncludedClusterScopedResources:   []string{"clusterroles"},
		ExcludedNamespaceScopedResources: []string{"events"},
		ExcludedClusterScopedResources:   []string{"nodes"},
		LabelSelector:                    selector,
	}

	m := backupSpecToSelectionModel(spec)

	assert.Equal(t, "b1", m.SourceName)
	assert.Equal(t, []string{"ns1", "ns2"}, m.Namespaces)
	assert.Same(t, selector, m.LabelSelector, "the label selector is carried as-is")

	assert.ElementsMatch(t, []ResourceEntry{
		{Kind: "configmaps", Scope: ScopeNamespaced},
		{Kind: "secrets", Scope: ScopeNamespaced},
		{Kind: "clusterroles", Scope: ScopeClusterScoped},
	}, m.Included)
	assert.ElementsMatch(t, []ResourceEntry{
		{Kind: "events", Scope: ScopeNamespaced},
		{Kind: "nodes", Scope: ScopeClusterScoped},
	}, m.Excluded)
}

// TestBackupSpecsToSelectionModelsSkipsApplyLabel verifies that an apply-label backup is
// excluded from the selection models: it is scoped to the annotated objects (the type
// lists are ignored) and is validated only by the oadp-specific apply-label checks, so
// including it would produce a spurious "no resource selection configured" finding.
func TestBackupSpecsToSelectionModelsSkipsApplyLabel(t *testing.T) {
	specs := []BackupSpec{
		{
			Name:                             "typed",
			IncludedNamespaces:               []string{"app-ns"},
			IncludedNamespaceScopedResources: []string{"configmaps"},
		},
		{
			Name:       "labeled",
			ApplyLabel: "apps/v1/deployments/app-ns/d1",
		},
	}

	models := backupSpecsToSelectionModels(specs)
	assert.Len(t, models, 1, "the apply-label backup must be excluded from the selection models")
	assert.Equal(t, "typed", models[0].SourceName)
}

// TestConfigmapAndBackupContentFindingsParity verifies that an equivalent misconfiguration
// expressed through the oadpContent and the backupContent adapters produces an equivalent
// validation finding, proving both paths reuse the same shared validation rules. Here both
// declare a namespace that does not exist live, so the live drill reports the same
// missing-namespace finding (only the source name differs).
func TestConfigmapAndBackupContentFindingsParity(t *testing.T) {
	// Discovery knows the kinds, but the dynamic client has no "missing-ns" namespace, so
	// Part 1 (structural) passes and Part 2 (live drill) reports the missing namespace.
	h := newValidatorHandler(backupContentDiscovery())

	oadpModel := backupSpecToSelectionModel(BackupSpec{
		Name:                             "oadp-src",
		IncludedNamespaces:               []string{"missing-ns"},
		IncludedNamespaceScopedResources: []string{"configmaps"},
	})
	bcModel := backupContentToSelectionModel(&backupcontentv1.BackupContent{
		ObjectMeta: metav1.ObjectMeta{Name: "bc-src"},
		Spec: backupcontentv1.BackupContentSpec{
			Namespaces:          []string{"missing-ns"},
			NamespacedResources: []backupcontentv1.ResourceSelector{{Kind: "configmaps"}},
		},
	})

	oadpFindings, oadpErr := h.ValidateBackupSelection(context.Background(), []SelectionModel{oadpModel})
	bcFindings, bcErr := h.ValidateBackupSelection(context.Background(), []SelectionModel{bcModel})

	assert.NoError(t, oadpErr)
	assert.NoError(t, bcErr)
	assert.Len(t, oadpFindings, 1)
	assert.Len(t, bcFindings, 1)

	// The findings are equivalent save for the source name: same field and same cause.
	assert.Equal(t, bcFindings[0].Field, oadpFindings[0].Field)
	assert.Equal(t, bcFindings[0].Cause, oadpFindings[0].Cause)
	assert.Contains(t, oadpFindings[0].Cause, "missing-ns")
}
