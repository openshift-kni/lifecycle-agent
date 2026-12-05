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
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// These tests exercise ValidateBackupSelection against SelectionModels built
// directly (never through the BackupContent adapter), proving the follow-up
// ConfigMap/Velero source can reuse every shared rule by supplying its own adapter.
//
// The validator is identical and terminal in both stages, so these tests make no
// stage distinction: every finding is terminal, and Part 1 (structural) gates Part 2
// (the live backup drill).

// newValidatorHandler builds a BRHandler backed by a fake dynamic client (for the
// Part 2 live declared-namespace, named-object, and pooled-LIST checks) and the given
// discovery interface.
func newValidatorHandler(disc discovery.DiscoveryInterface, objs ...runtime.Object) *BRHandler {
	dc := dynamicfake.NewSimpleDynamicClient(backupContentDynScheme(), objs...)
	return &BRHandler{DynamicClient: dc, DiscoveryClient: disc, Log: logr.Discard()}
}

// ambiguousWidgetsDiscovery advertises "widgets" under two API groups so a bare
// "widgets" reference is ambiguous, plus the core v1 types used by the tests.
func ambiguousWidgetsDiscovery() *fakeDiscovery {
	return &fakeDiscovery{byGV: map[string]*metav1.APIResourceList{
		"v1": {GroupVersion: "v1", APIResources: []metav1.APIResource{
			{Name: "namespaces", SingularName: "namespace", Namespaced: false, Kind: "Namespace"},
			{Name: "configmaps", SingularName: "configmap", Namespaced: true, Kind: "ConfigMap"},
		}},
		"a.example.com/v1": {GroupVersion: "a.example.com/v1", APIResources: []metav1.APIResource{
			{Name: "widgets", SingularName: "widget", Namespaced: true, Kind: "Widget"},
		}},
		"b.example.com/v1": {GroupVersion: "b.example.com/v1", APIResources: []metav1.APIResource{
			{Name: "widgets", SingularName: "widget", Namespaced: true, Kind: "Widget"},
		}},
	}}
}

// partialFailDiscovery reports a partial (per-group) discovery failure: the listed
// lists resolve, and failedGroups come back as an ErrGroupDiscoveryFailed so a bare
// name that does not resolve cannot be confirmed absent.
type partialFailDiscovery struct {
	discovery.DiscoveryInterface
	lists        []*metav1.APIResourceList
	failedGroups []string
}

func (f *partialFailDiscovery) ServerPreferredResources() ([]*metav1.APIResourceList, error) {
	groups := map[schema.GroupVersion]error{}
	for _, g := range f.failedGroups {
		groups[schema.GroupVersion{Group: g, Version: "v1"}] = fmt.Errorf("discovery failed for %s", g)
	}
	return f.lists, &discovery.ErrGroupDiscoveryFailed{Groups: groups}
}

// fullFailDiscovery reports a full discovery failure (not a per-group one), which
// getServerPreferredResources surfaces as a transient error.
type fullFailDiscovery struct {
	discovery.DiscoveryInterface
}

func (f *fullFailDiscovery) ServerPreferredResources() ([]*metav1.APIResourceList, error) {
	return nil, fmt.Errorf("the server could not be reached")
}

func findingWith(findings []Finding, substr string) *Finding {
	for i := range findings {
		if strings.Contains(findings[i].String(), substr) {
			return &findings[i]
		}
	}
	return nil
}

func nsObj(name string) runtime.Object {
	return newUnstructuredWithLabels("Namespace", name, "", nil)
}

// ---- Part 1: structural spec validation (terminal, no live reads) ----

func TestValidateBackupSelectionUnknownKind(t *testing.T) {
	h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"))
	models := []SelectionModel{{
		SourceName: "bc",
		Namespaces: []string{"app-ns"},
		Included:   []ResourceEntry{{Kind: "widgets", Scope: ScopeNamespaced}},
	}}
	findings, err := h.ValidateBackupSelection(context.Background(), models)
	assert.NoError(t, err)
	f := findingWith(findings, "widgets")
	if assert.NotNil(t, f, "expected a finding for the unknown kind") {
		assert.Contains(t, f.Cause, "not found")
	}
}

func TestValidateBackupSelectionAmbiguousKind(t *testing.T) {
	h := newValidatorHandler(ambiguousWidgetsDiscovery(), nsObj("app-ns"))
	models := []SelectionModel{{
		SourceName: "bc",
		Namespaces: []string{"app-ns"},
		Included:   []ResourceEntry{{Kind: "widgets", Scope: ScopeNamespaced}},
	}}
	findings, err := h.ValidateBackupSelection(context.Background(), models)
	assert.NoError(t, err)
	f := findingWith(findings, "ambiguous")
	if assert.NotNil(t, f, "expected an ambiguity finding") {
		assert.Contains(t, f.Cause, "a.example.com")
		assert.Contains(t, f.Cause, "b.example.com")
		assert.Contains(t, f.Cause, "<resource>.<group>")
	}
}

func TestValidateBackupSelectionDiscoveryIncomplete(t *testing.T) {
	disc := &partialFailDiscovery{
		lists: []*metav1.APIResourceList{
			{GroupVersion: "v1", APIResources: []metav1.APIResource{
				{Name: "namespaces", Namespaced: false, Kind: "Namespace"},
			}},
		},
		failedGroups: []string{"apps"},
	}
	h := newValidatorHandler(disc, nsObj("app-ns"))
	models := []SelectionModel{{
		SourceName: "bc",
		Namespaces: []string{"app-ns"},
		// A bare name that does not resolve while discovery is incomplete cannot be
		// confirmed absent -> terminal, discovery-specific Part 1 finding.
		Included: []ResourceEntry{{Kind: "deployments", Scope: ScopeNamespaced}},
	}}
	findings, err := h.ValidateBackupSelection(context.Background(), models)
	assert.NoError(t, err)
	f := findingWith(findings, "deployments")
	if assert.NotNil(t, f, "expected a terminal discovery-incomplete finding") {
		assert.Contains(t, f.Cause, "incomplete")
	}
}

func TestValidateBackupSelectionIncludedScopeMismatch(t *testing.T) {
	h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"))
	models := []SelectionModel{{
		SourceName: "bc",
		// configmaps are namespaced, but declared as cluster-scoped.
		Included: []ResourceEntry{{Kind: "configmaps", Scope: ScopeClusterScoped}},
	}}
	findings, err := h.ValidateBackupSelection(context.Background(), models)
	assert.NoError(t, err)
	assert.NotNil(t, findingWith(findings, "namespace-scoped per discovery"), "expected a scope-mismatch finding")
}

func TestValidateBackupSelectionEmptyNamespaceEntry(t *testing.T) {
	h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"))
	models := []SelectionModel{{
		SourceName: "bc",
		Namespaces: []string{"app-ns", ""},
		Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
	}}
	findings, err := h.ValidateBackupSelection(context.Background(), models)
	assert.NoError(t, err)
	assert.NotNil(t, findingWith(findings, "empty namespace entry"))
}

func TestValidateBackupSelectionEmptyObjectName(t *testing.T) {
	// An empty object name is a structural (Part 1) finding, never a transient error:
	// the dynamic client would reject it locally ("name is required"), which is not a
	// NotFound and would otherwise be misclassified as transient and retried forever.
	h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"))
	models := []SelectionModel{{
		SourceName: "bc",
		Namespaces: []string{"app-ns"},
		Included:   []ResourceEntry{{Kind: "configmaps", Names: []string{""}, Scope: ScopeNamespaced}},
	}}
	findings, err := h.ValidateBackupSelection(context.Background(), models)
	assert.NoError(t, err, "an empty name is a config finding, never a transient error")
	assert.NotNil(t, findingWith(findings, "empty object name"))
}

func TestValidateBackupSelectionLabelSelector(t *testing.T) {
	t.Run("invalid selector is a structural finding", func(t *testing.T) {
		h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"))
		models := []SelectionModel{{
			SourceName: "bc",
			Namespaces: []string{"app-ns"},
			Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
			LabelSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "x", Operator: "BadOperator"},
				},
			},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.NotNil(t, findingWith(findings, "invalid label selector"))
	})
}

func TestValidateBackupSelectionUnresolvableExclusion(t *testing.T) {
	t.Run("misspelled exclusion kind", func(t *testing.T) {
		h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"))
		models := []SelectionModel{{
			SourceName: "bc",
			Namespaces: []string{"app-ns"},
			Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
			Excluded:   []ResourceEntry{{Kind: "configmapz", Scope: ScopeNamespaced}},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.NotNil(t, findingWith(findings, "cannot apply exclusion"),
			"an unresolvable exclusion must not be silently skipped")
	})

	t.Run("ambiguous exclusion kind", func(t *testing.T) {
		h := newValidatorHandler(ambiguousWidgetsDiscovery(), nsObj("app-ns"))
		models := []SelectionModel{{
			SourceName: "bc",
			Namespaces: []string{"app-ns"},
			Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
			Excluded:   []ResourceEntry{{Kind: "widgets", Scope: ScopeNamespaced}},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.NotNil(t, findingWith(findings, "ambiguous"))
	})
}

func TestValidateBackupSelectionExclusionScope(t *testing.T) {
	t.Run("cluster-scoped kind in excludedNamespacedResources", func(t *testing.T) {
		h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"))
		models := []SelectionModel{{
			SourceName: "bc",
			Namespaces: []string{"app-ns"},
			Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
			Excluded:   []ResourceEntry{{Kind: "persistentvolumes", Scope: ScopeNamespaced}},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.NotNil(t, findingWith(findings, "cluster-scoped per discovery"))
	})

	t.Run("namespaced kind in excludedClusterScopedResources", func(t *testing.T) {
		h := newValidatorHandler(backupContentDiscovery())
		models := []SelectionModel{{
			SourceName: "bc",
			Included:   []ResourceEntry{{Kind: "persistentvolumes", Scope: ScopeClusterScoped}},
			Excluded:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeClusterScoped}},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.NotNil(t, findingWith(findings, "namespace-scoped per discovery"))
	})
}

func TestValidateBackupSelectionStructuralScopeRules(t *testing.T) {
	cases := []struct {
		name   string
		model  SelectionModel
		expect string
	}{
		{
			name: "namespacedResources set but namespaces empty",
			model: SelectionModel{
				SourceName: "bc",
				Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
			},
			expect: "namespacedResources declares an include but namespaces is empty",
		},
		{
			name: "namespaces set but namespacedResources empty",
			model: SelectionModel{
				SourceName: "bc",
				Namespaces: []string{"app-ns"},
				Included:   []ResourceEntry{{Kind: "persistentvolumes", Scope: ScopeClusterScoped}},
			},
			expect: "namespaces is set but namespacedResources declares no include",
		},
		{
			name: "excludedNamespacedResources set but namespacedResources empty",
			model: SelectionModel{
				SourceName: "bc",
				Included:   []ResourceEntry{{Kind: "persistentvolumes", Scope: ScopeClusterScoped}},
				Excluded:   []ResourceEntry{{Kind: "secrets", Scope: ScopeNamespaced}},
			},
			expect: "excludedNamespacedResources is set but namespacedResources declares no include",
		},
		{
			name: "excludedClusterScopedResources set but clusterScopedResources empty",
			model: SelectionModel{
				SourceName: "bc",
				Namespaces: []string{"app-ns"},
				Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
				Excluded:   []ResourceEntry{{Kind: "persistentvolumes", Scope: ScopeClusterScoped}},
			},
			expect: "excludedClusterScopedResources is set but clusterScopedResources declares no include",
		},
		{
			name:   "no scope configured at all",
			model:  SelectionModel{SourceName: "bc"},
			expect: "no resource selection configured",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"))
			findings, err := h.ValidateBackupSelection(context.Background(), []SelectionModel{tc.model})
			assert.NoError(t, err)
			assert.NotNil(t, findingWith(findings, tc.expect), "expected structural finding %q", tc.expect)
		})
	}
}

func TestValidateBackupSelectionSurvivingInclude(t *testing.T) {
	t.Run("every namespaced include removed by a kind exclusion", func(t *testing.T) {
		h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"))
		models := []SelectionModel{{
			SourceName: "bc",
			Namespaces: []string{"app-ns"},
			Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
			Excluded:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}}, // kind-only exclusion
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.NotNil(t, findingWith(findings, "no surviving include"))
	})

	t.Run("named include survives when one of its names is not excluded", func(t *testing.T) {
		cm := newUnstructuredWithLabels("ConfigMap", "cm-keep", "app-ns", nil)
		h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"), cm)
		models := []SelectionModel{{
			SourceName: "bc",
			Namespaces: []string{"app-ns"},
			Included:   []ResourceEntry{{Kind: "configmaps", Names: []string{"cm-keep", "cm-drop"}, Scope: ScopeNamespaced}},
			Excluded:   []ResourceEntry{{Kind: "configmaps", Names: []string{"cm-drop"}, Scope: ScopeNamespaced}},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.Nil(t, findingWith(findings, "no surviving include"),
			"a named include survives when at least one of its names is not excluded")
	})

	t.Run("cluster scope: every include removed by exclusions", func(t *testing.T) {
		h := newValidatorHandler(backupContentDiscovery())
		models := []SelectionModel{{
			SourceName: "bc",
			Included:   []ResourceEntry{{Kind: "persistentvolumes", Scope: ScopeClusterScoped}},
			Excluded:   []ResourceEntry{{Kind: "persistentvolumes", Scope: ScopeClusterScoped}},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.NotNil(t, findingWith(findings, "no surviving include"))
	})
}

// TestValidateBackupSelectionPart1GatesPart2 verifies that a Part 1 (structural)
// finding stops Part 2 (the live drill) from running: a model that is structurally
// invalid must not also surface a live finding, and a live API that would fail is
// never touched.
func TestValidateBackupSelectionPart1GatesPart2(t *testing.T) {
	// No namespace object exists in the dynamic client, so the live namespace-existence
	// check (Part 2) would report "missing-ns" if it ran. The model is structurally
	// invalid (namespaces set, but namespacedResources declares no include), so Part 2
	// is gated and only the structural finding is returned.
	h := newValidatorHandler(backupContentDiscovery())
	models := []SelectionModel{{
		SourceName: "bc",
		Namespaces: []string{"missing-ns"},
		Included:   []ResourceEntry{{Kind: "persistentvolumes", Scope: ScopeClusterScoped}},
	}}
	findings, err := h.ValidateBackupSelection(context.Background(), models)
	assert.NoError(t, err)
	assert.NotNil(t, findingWith(findings, "namespaces is set but namespacedResources declares no include"))
	assert.Nil(t, findingWith(findings, "does not exist"),
		"Part 2 live checks must not run when Part 1 produced a finding")
}

func TestValidateBackupSelectionValidScopes(t *testing.T) {
	t.Run("namespaced-only selection is valid (cluster scope unused)", func(t *testing.T) {
		cm := newUnstructuredWithLabels("ConfigMap", "cm", "app-ns", nil)
		h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"), cm)
		models := []SelectionModel{{
			SourceName: "bc",
			Namespaces: []string{"app-ns"},
			Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.Empty(t, findings)
	})

	t.Run("cluster-only selection is valid (namespaced scope unused)", func(t *testing.T) {
		pv := newUnstructuredWithLabels("PersistentVolume", "pv", "", nil)
		h := newValidatorHandler(backupContentDiscovery(), pv)
		models := []SelectionModel{{
			SourceName: "bc",
			Included:   []ResourceEntry{{Kind: "persistentvolumes", Scope: ScopeClusterScoped}},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.Empty(t, findings)
	})
}

// ---- Part 2: live backup drill (terminal) ----

func TestValidateBackupSelectionMissingNamespace(t *testing.T) {
	// app-ns exists; missing-ns does not.
	h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"),
		newUnstructuredWithLabels("ConfigMap", "cm", "app-ns", nil))
	models := []SelectionModel{{
		SourceName: "bc",
		Namespaces: []string{"app-ns", "missing-ns"},
		Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
	}}
	findings, err := h.ValidateBackupSelection(context.Background(), models)
	assert.NoError(t, err)
	assert.NotNil(t, findingWith(findings, `declared namespace "missing-ns" does not exist`))
}

func TestValidateBackupSelectionMissingNamedObject(t *testing.T) {
	h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"))
	models := []SelectionModel{{
		SourceName: "bc",
		Namespaces: []string{"app-ns"},
		Included:   []ResourceEntry{{Kind: "configmaps", Names: []string{"cm-missing"}, Scope: ScopeNamespaced}},
	}}
	findings, err := h.ValidateBackupSelection(context.Background(), models)
	assert.NoError(t, err)
	assert.NotNil(t, findingWith(findings, `named configmaps "cm-missing" does not exist`))
}

func TestValidateBackupSelectionUnnamedPool(t *testing.T) {
	t.Run("labelSelector matching zero live objects is terminal", func(t *testing.T) {
		// A real configmap exists, but the labelSelector matches nothing: for the
		// BackupContent path a zero-match unnamed pool is terminal.
		cm := newUnstructuredWithLabels("ConfigMap", "cm", "app-ns", nil)
		h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"), cm)
		models := []SelectionModel{{
			SourceName:    "bc",
			Namespaces:    []string{"app-ns"},
			Included:      []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"nomatch": "true"}},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.NotNil(t, findingWith(findings, "matches no live objects"))
	})

	t.Run("an unnamed include with at least one live object is valid", func(t *testing.T) {
		cm := newUnstructuredWithLabels("ConfigMap", "cm", "app-ns", nil)
		h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"), cm)
		models := []SelectionModel{{
			SourceName: "bc",
			Namespaces: []string{"app-ns"},
			Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.Empty(t, findings)
	})

	t.Run("OR across kinds: one unnamed kind with objects satisfies the pool", func(t *testing.T) {
		// secrets has an object, configmaps has none: the pooled sum is >= 1.
		s := newUnstructuredWithLabels("Secret", "s", "app-ns", nil)
		h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"), s)
		models := []SelectionModel{{
			SourceName: "bc",
			Namespaces: []string{"app-ns"},
			Included: []ResourceEntry{
				{Kind: "configmaps", Scope: ScopeNamespaced},
				{Kind: "secrets", Scope: ScopeNamespaced},
			},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.Empty(t, findings, "any one unnamed kind with >= 1 object satisfies the pool")
	})

	t.Run("a scope with only named includes skips the unnamed-pool rule", func(t *testing.T) {
		// The named object exists, and there is no unnamed include, so the pool rule
		// does not apply even though no "pool" was listed.
		cm := newUnstructuredWithLabels("ConfigMap", "cm", "app-ns", nil)
		h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"), cm)
		models := []SelectionModel{{
			SourceName: "bc",
			Namespaces: []string{"app-ns"},
			Included:   []ResourceEntry{{Kind: "configmaps", Names: []string{"cm"}, Scope: ScopeNamespaced}},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.Empty(t, findings)
	})

	t.Run("a named include does not count toward the unnamed pool", func(t *testing.T) {
		// A named secret exists (so the named check passes), but the unnamed configmaps
		// pool is empty: the named object must not satisfy the unnamed pool.
		s := newUnstructuredWithLabels("Secret", "s", "app-ns", nil)
		h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"), s)
		models := []SelectionModel{{
			SourceName: "bc",
			Namespaces: []string{"app-ns"},
			Included: []ResourceEntry{
				{Kind: "secrets", Names: []string{"s"}, Scope: ScopeNamespaced},
				{Kind: "configmaps", Scope: ScopeNamespaced},
			},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.NotNil(t, findingWith(findings, "matches no live objects"))
	})

	t.Run("name-excluded objects are dropped from the pool", func(t *testing.T) {
		// The only live configmap is excluded by name, so the pool is empty -> terminal.
		cm := newUnstructuredWithLabels("ConfigMap", "cm", "app-ns", nil)
		h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"), cm)
		models := []SelectionModel{{
			SourceName: "bc",
			Namespaces: []string{"app-ns"},
			Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
			Excluded:   []ResourceEntry{{Kind: "configmaps", Names: []string{"cm"}, Scope: ScopeNamespaced}},
		}}
		findings, err := h.ValidateBackupSelection(context.Background(), models)
		assert.NoError(t, err)
		assert.NotNil(t, findingWith(findings, "matches no live objects"))
	})
}

// TestValidateBackupSelectionOnePass verifies that two models, each with a distinct
// Part 1 violation, produce both findings in a single call (one-pass aggregation)
// rather than returning on the first.
func TestValidateBackupSelectionOnePass(t *testing.T) {
	h := newValidatorHandler(backupContentDiscovery(), nsObj("app-ns"))
	models := []SelectionModel{
		{
			SourceName: "bc-a",
			Namespaces: []string{"app-ns"},
			Included:   []ResourceEntry{{Kind: "widgets", Scope: ScopeNamespaced}}, // unknown kind
		},
		{
			SourceName: "bc-b",
			Namespaces: []string{"app-ns"},
			Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
			Excluded:   []ResourceEntry{{Kind: "persistentvolumes", Scope: ScopeNamespaced}}, // wrong scope
		},
	}
	findings, err := h.ValidateBackupSelection(context.Background(), models)
	assert.NoError(t, err)
	assert.NotNil(t, findingWith(findings, "widgets"), "expected the first model's finding")
	assert.NotNil(t, findingWith(findings, "cluster-scoped per discovery"), "expected the second model's finding")
}

// TestValidateBackupSelectionTransientDiscovery verifies that a full discovery failure
// is returned as a (retryable) error, not as a config finding.
func TestValidateBackupSelectionTransientDiscovery(t *testing.T) {
	withFastTransientBackoff(t)
	h := newValidatorHandler(&fullFailDiscovery{})
	models := []SelectionModel{{
		SourceName: "bc",
		Namespaces: []string{"app-ns"},
		Included:   []ResourceEntry{{Kind: "configmaps", Scope: ScopeNamespaced}},
	}}
	findings, err := h.ValidateBackupSelection(context.Background(), models)
	assert.Error(t, err)
	assert.Nil(t, findings)
}

// TestValidateBackupSelectionTransientLiveAccess verifies that a non-NotFound error
// from a Part 2 live existence check is returned as a retryable error, not a terminal
// finding.
func TestValidateBackupSelectionTransientLiveAccess(t *testing.T) {
	withFastTransientBackoff(t)
	cm := newUnstructuredWithLabels("ConfigMap", "cm", "app-ns", nil)
	dc := dynamicfake.NewSimpleDynamicClient(backupContentDynScheme(), nsObj("app-ns"), cm)
	dc.PrependReactor("get", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewServiceUnavailable("api down")
	})
	h := &BRHandler{DynamicClient: dc, DiscoveryClient: backupContentDiscovery(), Log: logr.Discard()}
	models := []SelectionModel{{
		SourceName: "bc",
		Namespaces: []string{"app-ns"},
		Included:   []ResourceEntry{{Kind: "configmaps", Names: []string{"cm"}, Scope: ScopeNamespaced}},
	}}
	_, err := h.ValidateBackupSelection(context.Background(), models)
	assert.Error(t, err)
	assert.False(t, IsBRFailedValidationError(err), "a transient error must not be a terminal validation error")
}
