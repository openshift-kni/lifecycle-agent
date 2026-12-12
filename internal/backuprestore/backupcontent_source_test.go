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
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	backupcontentv1 "github.com/openshift-kni/lifecycle-agent/api/backupcontent/v1"
	ibuv1 "github.com/openshift-kni/lifecycle-agent/api/imagebasedupgrade/v1"
	"github.com/openshift-kni/lifecycle-agent/internal/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestBackupContentToSelectionModel verifies the adapter maps a BackupContent CR
// into the source-independent SelectionModel: scope tagging, the excluded lists,
// and the labelSelector carried as-is.
func TestBackupContentToSelectionModel(t *testing.T) {
	sel := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}}
	bc := &backupcontentv1.BackupContent{
		ObjectMeta: metav1.ObjectMeta{Name: "bc1"},
		Spec: backupcontentv1.BackupContentSpec{
			Namespaces: []string{"ns-a", "ns-b"},
			NamespacedResources: []backupcontentv1.ResourceSelector{
				{Kind: "configmaps"},
				{Kind: "secrets", Names: []string{"s1"}},
			},
			ClusterScopedResources: []backupcontentv1.ResourceSelector{
				{Kind: "persistentvolumes"},
			},
			ExcludedNamespacedResources: []backupcontentv1.ResourceSelector{
				{Kind: "secrets", Names: []string{"s-excl"}},
			},
			ExcludedClusterScopedResources: []backupcontentv1.ResourceSelector{
				{Kind: "clusterroles"},
			},
			LabelSelector: sel,
		},
	}

	m := backupContentToSelectionModel(bc)
	assert.Equal(t, "bc1", m.SourceName)
	assert.Equal(t, []string{"ns-a", "ns-b"}, m.Namespaces)
	assert.Same(t, sel, m.LabelSelector)

	assert.Equal(t, []ResourceEntry{
		{Kind: "configmaps", Scope: ScopeNamespaced},
		{Kind: "secrets", Names: []string{"s1"}, Scope: ScopeNamespaced},
		{Kind: "persistentvolumes", Scope: ScopeClusterScoped},
	}, m.Included)

	assert.Equal(t, []ResourceEntry{
		{Kind: "secrets", Names: []string{"s-excl"}, Scope: ScopeNamespaced},
		{Kind: "clusterroles", Scope: ScopeClusterScoped},
	}, m.Excluded)
}

// newBackupContentValidationHandler builds a BRHandler with a typed client holding
// the BackupContent CRs, a fake dynamic client holding the live objects, and the
// given discovery.
func newBackupContentValidationHandler(t *testing.T, bcs []*backupcontentv1.BackupContent, dynObjs ...runtime.Object) *BRHandler {
	typedObjs := make([]client.Object, 0, len(bcs))
	for _, bc := range bcs {
		typedObjs = append(typedObjs, bc)
	}
	c := newBackupContentTypedClient(t, typedObjs...)
	dc := dynamicfake.NewSimpleDynamicClient(backupContentDynScheme(), dynObjs...)
	return &BRHandler{Client: c, DynamicClient: dc, DiscoveryClient: backupContentDiscovery(), Log: logr.Discard()}
}

func TestValidateBackupContentDanglingReferences(t *testing.T) {
	t.Setenv(common.OperatorNamespaceEnvVar, "lca-ns")
	h := newBackupContentValidationHandler(t, nil)

	err := h.ValidateBackupContent(context.Background(),
		[]ibuv1.BackupContentRef{{Name: "absent-a"}, {Name: "absent-b"}})
	assert.Error(t, err)
	// At Prep validation is non-terminal: a missing reference requeues (so it can still
	// be corrected before Upgrade), it does not fail Prep terminally.
	assert.False(t, IsBRFailedValidationError(err), "a missing reference requeues at Prep, not terminal")
	assert.False(t, IsBRFailedError(err))
	// One-pass: both missing references are reported.
	assert.Contains(t, err.Error(), "absent-a")
	assert.Contains(t, err.Error(), "absent-b")
}

// TestValidateBackupContentRuleFindingRequeuesAtPrep verifies that a rule finding (an
// unknown kind) requeues Prep non-terminally rather than failing it: at Prep validation
// is non-terminal, and the same finding is terminal only at Upgrade pre-pivot.
func TestValidateBackupContentRuleFindingRequeuesAtPrep(t *testing.T) {
	t.Setenv(common.OperatorNamespaceEnvVar, "lca-ns")
	bc := &backupcontentv1.BackupContent{
		ObjectMeta: metav1.ObjectMeta{Name: "bc1", Namespace: "lca-ns"},
		Spec: backupcontentv1.BackupContentSpec{
			Namespaces:          []string{"app-ns"},
			NamespacedResources: []backupcontentv1.ResourceSelector{{Kind: "widgets"}}, // unknown kind
		},
	}
	h := newBackupContentValidationHandler(t, []*backupcontentv1.BackupContent{bc}, nsObj("app-ns"))

	// A rule finding requeues Prep via a non-terminal returned error.
	err := h.ValidateBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc1"}})
	assert.Error(t, err)
	assert.False(t, IsBRFailedValidationError(err), "a rule finding requeues at Prep, not terminal")
	assert.False(t, IsBRFailedError(err))
	assert.Contains(t, err.Error(), "widgets")
}

// TestValidateBackupContentMissingNamespaceRequeuesAtPrep verifies that a live finding
// (a missing selected namespace) requeues Prep non-terminally: at Prep validation is
// non-terminal, so a misconfiguration can still be corrected before the upgrade window.
// The same finding is terminal at Upgrade pre-pivot.
func TestValidateBackupContentMissingNamespaceRequeuesAtPrep(t *testing.T) {
	t.Setenv(common.OperatorNamespaceEnvVar, "lca-ns")
	bc := &backupcontentv1.BackupContent{
		ObjectMeta: metav1.ObjectMeta{Name: "bc1", Namespace: "lca-ns"},
		Spec: backupcontentv1.BackupContentSpec{
			Namespaces:          []string{"missing-ns"}, // missing namespace -> finding in both stages
			NamespacedResources: []backupcontentv1.ResourceSelector{{Kind: "configmaps"}},
		},
	}
	// missing-ns is absent from the dynamic client.
	h := newBackupContentValidationHandler(t, []*backupcontentv1.BackupContent{bc})

	err := h.ValidateBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc1"}})
	assert.Error(t, err, "a missing namespace produces an error at Prep")
	assert.False(t, IsBRFailedValidationError(err), "a missing namespace requeues at Prep, not terminal")
	assert.False(t, IsBRFailedError(err))
	assert.Contains(t, err.Error(), "missing-ns")
}

func TestValidateBackupContentTransientDiscovery(t *testing.T) {
	t.Setenv(common.OperatorNamespaceEnvVar, "lca-ns")
	withFastTransientBackoff(t)
	bc := &backupcontentv1.BackupContent{
		ObjectMeta: metav1.ObjectMeta{Name: "bc1", Namespace: "lca-ns"},
		Spec: backupcontentv1.BackupContentSpec{
			Namespaces:          []string{"app-ns"},
			NamespacedResources: []backupcontentv1.ResourceSelector{{Kind: "configmaps"}},
		},
	}
	c := newBackupContentTypedClient(t, bc)
	dc := dynamicfake.NewSimpleDynamicClient(backupContentDynScheme())
	h := &BRHandler{Client: c, DynamicClient: dc, DiscoveryClient: &fullFailDiscovery{}, Log: logr.Discard()}

	err := h.ValidateBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc1"}})
	assert.Error(t, err)
	assert.False(t, IsBRFailedValidationError(err), "a transient discovery failure must not be terminal")
}

// TestValidateBackupContentPrepRequeuesOnError verifies that at Prep a resolution/API
// failure requeues non-terminally even when a reference finding was already collected.
// Prep validation is non-terminal: the validation error is checked right after the
// validation call and returned (requeue) so the configuration can still be corrected
// before the upgrade window; it does not fail Prep terminally.
func TestValidateBackupContentPrepRequeuesOnError(t *testing.T) {
	t.Setenv(common.OperatorNamespaceEnvVar, "lca-ns")
	withFastTransientBackoff(t)
	bc := &backupcontentv1.BackupContent{
		ObjectMeta: metav1.ObjectMeta{Name: "present", Namespace: "lca-ns"},
		Spec: backupcontentv1.BackupContentSpec{
			Namespaces:          []string{"app-ns"},
			NamespacedResources: []backupcontentv1.ResourceSelector{{Kind: "configmaps"}},
		},
	}
	c := newBackupContentTypedClient(t, bc)
	dc := dynamicfake.NewSimpleDynamicClient(backupContentDynScheme())
	// Discovery fails, so the shared validator returns an error.
	h := &BRHandler{Client: c, DynamicClient: dc, DiscoveryClient: &fullFailDiscovery{}, Log: logr.Discard()}

	// "absent" is a missing reference (finding); "present" resolves but discovery fails.
	err := h.ValidateBackupContent(context.Background(),
		[]ibuv1.BackupContentRef{{Name: "present"}, {Name: "absent"}})
	assert.Error(t, err)
	assert.False(t, IsBRFailedValidationError(err), "Prep requeues, it does not fail terminally")
	assert.False(t, IsBRFailedError(err))
}

// TestBackupContentIntroducedAfterPrep covers invalid BackupContent configurations.
// A configuration that is invalid produces the same findings at both stages, but the
// stages treat them differently: at Prep validation is non-terminal (any finding
// requeues so it can still be corrected before the upgrade window), while at Upgrade
// pre-pivot every finding is terminal and aborts the upgrade (BRFailedValidationError,
// no plain-error requeue).
func TestBackupContentIntroducedAfterPrep(t *testing.T) {
	t.Setenv(common.OperatorNamespaceEnvVar, "lca-ns")

	t.Run("missing selected namespace: requeue at Prep, terminal at pre-pivot", func(t *testing.T) {
		bc := &backupcontentv1.BackupContent{
			ObjectMeta: metav1.ObjectMeta{Name: "bc1", Namespace: "lca-ns"},
			Spec: backupcontentv1.BackupContentSpec{
				Namespaces:          []string{"app-ns"},
				NamespacedResources: []backupcontentv1.ResourceSelector{{Kind: "configmaps"}},
			},
		}
		// app-ns is absent -> missing-namespace finding.
		h := newBackupContentValidationHandler(t, []*backupcontentv1.BackupContent{bc})

		// Prep: non-terminal requeue.
		err := h.ValidateBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc1"}})
		assert.Error(t, err)
		assert.False(t, IsBRFailedValidationError(err), "a missing namespace requeues at Prep, not terminal")
		assert.False(t, IsBRFailedError(err))
		assert.Contains(t, err.Error(), "app-ns")

		// Upgrade pre-pivot: terminal.
		_, err = h.startBackupFromBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc1"}}, &BackupTracker{})
		assert.Error(t, err)
		assert.True(t, IsBRFailedValidationError(err), "a missing namespace is terminal at pre-pivot")
		assert.Contains(t, err.Error(), "app-ns")
	})

	t.Run("missing named object: requeue at Prep, terminal at pre-pivot", func(t *testing.T) {
		bc := &backupcontentv1.BackupContent{
			ObjectMeta: metav1.ObjectMeta{Name: "bc2", Namespace: "lca-ns"},
			Spec: backupcontentv1.BackupContentSpec{
				Namespaces: []string{"app-ns"},
				NamespacedResources: []backupcontentv1.ResourceSelector{
					{Kind: "configmaps", Names: []string{"cm-missing"}},
				},
			},
		}
		// app-ns exists but cm-missing does not.
		h := newBackupContentValidationHandler(t, []*backupcontentv1.BackupContent{bc}, nsObj("app-ns"))

		err := h.ValidateBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc2"}})
		assert.Error(t, err)
		assert.False(t, IsBRFailedValidationError(err), "a missing named object requeues at Prep, not terminal")
		assert.False(t, IsBRFailedError(err))
		assert.Contains(t, err.Error(), "cm-missing")

		_, err = h.startBackupFromBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc2"}}, &BackupTracker{})
		assert.Error(t, err)
		assert.True(t, IsBRFailedValidationError(err))
		assert.Contains(t, err.Error(), "cm-missing")
	})

	t.Run("referenced BackupContent deleted after Prep", func(t *testing.T) {
		// No BackupContent CRs exist: the reference is dangling at pre-pivot.
		h := newBackupContentValidationHandler(t, nil)
		_, err := h.startBackupFromBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "gone"}}, &BackupTracker{})
		assert.Error(t, err)
		assert.True(t, IsBRFailedValidationError(err), "a deleted reference is terminal at pre-pivot")
	})

	t.Run("terminal rule (wrong-scope exclusion) introduced after Prep", func(t *testing.T) {
		// The other after-Prep cases above start from configs that are already a
		// warning at Prep (a missing namespace / named object) or a deleted
		// reference. This covers the remaining case: a config that is fully valid
		// at Prep is then edited to introduce a rule that is terminal at both
		// stages, and pre-pivot — which re-validates the freshly read CR — must
		// catch it terminally. An exclusion listed under the wrong scope (a
		// cluster-scoped kind in excludedNamespacedResources) is the example.
		bc := &backupcontentv1.BackupContent{
			ObjectMeta: metav1.ObjectMeta{Name: "bc3", Namespace: "lca-ns"},
			Spec: backupcontentv1.BackupContentSpec{
				Namespaces:          []string{"app-ns"},
				NamespacedResources: []backupcontentv1.ResourceSelector{{Kind: "configmaps"}},
			},
		}
		// app-ns exists and holds a configmap, so the unnamed selection is valid at Prep.
		cm := newUnstructuredWithLabels("ConfigMap", "cm", "app-ns", nil)
		h := newBackupContentValidationHandler(t, []*backupcontentv1.BackupContent{bc}, nsObj("app-ns"), cm)

		// Prep: the original selection is fully valid — no findings.
		err := h.ValidateBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc3"}})
		assert.NoError(t, err)

		// After Prep: an edit introduces a wrong-scope exclusion.
		edited := &backupcontentv1.BackupContent{}
		require.NoError(t, h.Get(context.Background(), types.NamespacedName{Name: "bc3", Namespace: "lca-ns"}, edited))
		edited.Spec.ExcludedNamespacedResources = []backupcontentv1.ResourceSelector{
			{Kind: "persistentvolumes"}, // cluster-scoped kind in the namespaced excluded list
		}
		require.NoError(t, h.Update(context.Background(), edited))

		// Upgrade pre-pivot re-validates the fresh CR and fails terminally.
		_, err = h.startBackupFromBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc3"}}, &BackupTracker{})
		assert.Error(t, err)
		assert.True(t, IsBRFailedValidationError(err), "a wrong-scope exclusion is terminal at pre-pivot")
		assert.Contains(t, err.Error(), "persistentvolumes")
	})
}

// TestBackupContentValidEditAfterPrepIsHonored verifies that a valid edit made to a
// BackupContent after a successful Prep is honored at Upgrade pre-pivot: pre-pivot
// re-reads the CR and captures the freshly edited (still-valid) selection rather than
// rejecting it or falling back to the Prep-time selection.
func TestBackupContentValidEditAfterPrepIsHonored(t *testing.T) {
	nsA := newUnstructuredWithLabels("Namespace", "ns-a", "", nil)
	nsB := newUnstructuredWithLabels("Namespace", "ns-b", "", nil)
	cmA := newUnstructuredWithLabels("ConfigMap", "cm-a", "ns-a", nil)
	cmB := newUnstructuredWithLabels("ConfigMap", "cm-b", "ns-b", nil)

	bc := &backupcontentv1.BackupContent{
		ObjectMeta: metav1.ObjectMeta{Name: "bc1", Namespace: "lca-ns"},
		Spec: backupcontentv1.BackupContentSpec{
			Namespaces:          []string{"ns-a"},
			NamespacedResources: []backupcontentv1.ResourceSelector{{Kind: "configmaps"}},
		},
	}
	h, tmp := startBackupTestHandler(t, "lca-ns", []runtime.Object{nsA, nsB, cmA, cmB}, bc)

	// Prep: the original selection (ns-a) is valid.
	err := h.ValidateBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc1"}})
	assert.NoError(t, err)

	// A valid edit after Prep: retarget to a different existing namespace.
	edited := &backupcontentv1.BackupContent{}
	require.NoError(t, h.Get(context.Background(), types.NamespacedName{Name: "bc1", Namespace: "lca-ns"}, edited))
	edited.Spec.Namespaces = []string{"ns-b"}
	require.NoError(t, h.Update(context.Background(), edited))

	// Upgrade pre-pivot honors the fresh, still-valid selection and captures it.
	bt, err := h.startBackupFromBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc1"}}, &BackupTracker{})
	assert.NoError(t, err)
	assert.Contains(t, bt.SucceededBackups, "bc1")

	// The edit is honored: cm-b (the edited target) is captured and cm-a (the
	// Prep-time target) is not.
	captured := backupContentCapturedFileNames(t, filepath.Join(tmp, LocalBackupPath))
	assert.Contains(t, captured, "cm-b")
	assert.NotContains(t, captured, "cm-a")
}

// backupContentCapturedFileNames returns the concatenated names of every file written
// under the local backup root, for asserting which objects a capture wrote to disk.
func backupContentCapturedFileNames(t *testing.T, root string) string {
	var joined string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			joined += info.Name() + "\n"
		}
		return nil
	})
	assert.NoError(t, err)
	return joined
}

// TestBackupContentPrePivotTransientFailureIsTerminal verifies that a transient
// discovery/API failure that persists past the bounded in-process retry is terminal
// at Upgrade pre-pivot — so PrePivot aborts the upgrade (BRFailedError) rather than
// requeuing forever and leaving the node stuck in the pre-pivot window — while the
// same transient failure stays retryable (a plain transient error, not terminal) at
// Prep.
func TestBackupContentPrePivotTransientFailureIsTerminal(t *testing.T) {
	t.Setenv(common.OperatorNamespaceEnvVar, "lca-ns")
	withFastTransientBackoff(t)

	bc := &backupcontentv1.BackupContent{
		ObjectMeta: metav1.ObjectMeta{Name: "bc1", Namespace: "lca-ns"},
		Spec: backupcontentv1.BackupContentSpec{
			Namespaces:          []string{"app-ns"},
			NamespacedResources: []backupcontentv1.ResourceSelector{{Kind: "configmaps"}},
		},
	}
	// The reference resolves from the typed client, but discovery fails transiently on
	// every attempt, so ValidateBackupSelection returns a persistent transient error.
	newHandler := func() *BRHandler {
		return &BRHandler{
			Client:        newBackupContentTypedClient(t, bc),
			DynamicClient: dynamicfake.NewSimpleDynamicClient(backupContentDynScheme(), nsObj("app-ns")),
			DiscoveryClient: &flakyDiscovery{
				fakeDiscovery: backupContentDiscovery(),
				alwaysErr:     k8serrors.NewServiceUnavailable("discovery unavailable"),
			},
			Log: logr.Discard(),
		}
	}

	t.Run("upgrade pre-pivot: persistent transient failure is terminal", func(t *testing.T) {
		h := newHandler()
		_, err := h.startBackupFromBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc1"}}, &BackupTracker{})
		assert.Error(t, err)
		assert.True(t, IsBRFailedError(err),
			"a persistent transient failure at pre-pivot must be terminal, not a plain-error requeue")
		assert.False(t, IsBRFailedValidationError(err), "a transient failure is not a validation finding")
	})

	t.Run("prep: persistent transient failure stays retryable", func(t *testing.T) {
		h := newHandler()
		err := h.ValidateBackupContent(context.Background(), []ibuv1.BackupContentRef{{Name: "bc1"}})
		assert.Error(t, err)
		assert.False(t, IsBRFailedError(err), "Prep must requeue on a transient failure, not fail terminally")
		assert.False(t, IsBRFailedValidationError(err))
		assert.True(t, IsTransientError(err), "the transient error must be propagated so Prep requeues")
	})
}
