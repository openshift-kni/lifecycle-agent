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

	"github.com/go-logr/logr"
	ibuv1 "github.com/openshift-kni/lifecycle-agent/api/imagebasedupgrade/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// roundTripDynScheme registers every kind the backup-then-restore round trip
// recreates, so the fake dynamic client can create and read them back.
func roundTripDynScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	register := func(gvk schema.GroupVersionKind) {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	for _, kind := range []string{"Namespace", "ConfigMap", "Secret", "Service", "ServiceAccount"} {
		register(schema.GroupVersionKind{Version: "v1", Kind: kind})
	}
	register(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	register(schema.GroupVersionKind{Group: "example.io", Version: "v1", Kind: "Widget"})
	return s
}

// roundTripDiscovery advertises the kinds the round trip restores with their
// correct scope and plural, so the restore GVR resolution resolves each one
// (including the custom resource and the CRD endpoint).
func roundTripDiscovery() *fakeDiscovery {
	return &fakeDiscovery{byGV: map[string]*metav1.APIResourceList{
		"v1": {GroupVersion: "v1", APIResources: []metav1.APIResource{
			{Name: "namespaces", SingularName: "namespace", Namespaced: false, Kind: "Namespace"},
			{Name: "configmaps", SingularName: "configmap", Namespaced: true, Kind: "ConfigMap"},
			{Name: "secrets", SingularName: "secret", Namespaced: true, Kind: "Secret"},
			{Name: "services", SingularName: "service", Namespaced: true, Kind: "Service"},
			{Name: "serviceaccounts", SingularName: "serviceaccount", Namespaced: true, Kind: "ServiceAccount"},
		}},
		"apiextensions.k8s.io/v1": {GroupVersion: "apiextensions.k8s.io/v1", APIResources: []metav1.APIResource{
			{Name: "customresourcedefinitions", SingularName: "customresourcedefinition", Namespaced: false, Kind: "CustomResourceDefinition"},
		}},
		"example.io/v1": {GroupVersion: "example.io/v1", APIResources: []metav1.APIResource{
			{Name: "widgets", SingularName: "widget", Namespaced: true, Kind: "Widget"},
		}},
	}}
}

// establishedCRD returns a CustomResourceDefinition unstructured reporting an
// Established=True status condition, so waitForCRDEstablished succeeds against the
// fake dynamic client.
func establishedCRD(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]interface{}{"name": name},
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{"type": "Established", "status": "True"},
			},
		},
	}}
}

// indexOf returns the position of want in items, or -1 when absent.
func indexOf(items []string, want string) int {
	for i, it := range items {
		if it == want {
			return i
		}
	}
	return -1
}

// TestBackupRestoreRoundTripSucceeds is the highest-value restore test: it stages a
// real on-disk backup (via the production write pass) holding a Namespace,
// ConfigMap, Secret, Service, ServiceAccount, and a CustomResourceDefinition with a
// custom resource across two restore waves, then restores it into a fresh fake
// dynamic client. It asserts that every object is recreated with the expected
// fields stripped, that CRDs are applied before everything else, that wave order
// and within-wave kind order are respected, that SucceededRestores is complete,
// and that after MarkRestoreCompleted a second StartRestore applies nothing.
func TestBackupRestoreRoundTripSucceeds(t *testing.T) {
	ctx := context.Background()

	// Point hostPath at a temp dir so StartRestore and MarkRestoreCompleted read and
	// write the staged backup there.
	tmp := t.TempDir()
	origHostPath := hostPath
	hostPath = tmp
	t.Cleanup(func() { hostPath = origHostPath })

	nsObj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]interface{}{"name": "app-ns", "uid": "ns-uid"},
	}}
	crd := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]interface{}{"name": "widgets.example.io"},
		"spec":     map[string]interface{}{"group": "example.io"},
	}}
	cm := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "cm", "namespace": "app-ns", "uid": "cm-uid"},
		"data":     map[string]interface{}{"k": "v"},
	}}
	// cm2 lives in wave 2. Its kind order (ConfigMap, 5) is lower than wave 1's
	// Service (7), so a flattened global kind sort would place it before the
	// Service; only wave-group ordering keeps wave 1's Service ahead of it. This
	// is what makes the cross-wave assertion below fail if wave grouping breaks.
	cm2 := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "cm2", "namespace": "app-ns"},
		"data":     map[string]interface{}{"k2": "v2"},
	}}
	sa := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ServiceAccount",
		"metadata": map[string]interface{}{"name": "sa", "namespace": "app-ns"},
		"secrets": []interface{}{
			map[string]interface{}{"name": "sa-token-abcde"},
			map[string]interface{}{"name": "my-secret"},
		},
		"imagePullSecrets": []interface{}{
			map[string]interface{}{"name": "sa-dockercfg-xyz"},
		},
	}}
	secret := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]interface{}{"name": "my-secret", "namespace": "app-ns"},
		"type":     "Opaque",
		"data":     map[string]interface{}{"password": "cw=="},
	}}
	svc := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "svc", "namespace": "app-ns"},
		"spec": map[string]interface{}{
			"clusterIP": "10.0.0.1",
			"type":      "NodePort",
			"ports":     []interface{}{map[string]interface{}{"port": int64(80), "nodePort": int64(30080)}},
		},
	}}
	widget := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "example.io/v1", "kind": "Widget",
		"metadata": map[string]interface{}{"name": "w1", "namespace": "app-ns"},
		"spec":     map[string]interface{}{"size": int64(3)},
	}}

	// Stage a real backup on disk via the production write pass. Wave 1 holds the
	// core namespaced objects; wave 2 holds the CRD and the custom resource that
	// depends on it, plus a second ConfigMap.
	//
	// The wave 1 resources are listed in *reverse* kind order (Service first,
	// Namespace last) so the "Namespace before ConfigMap before Service" ordering
	// below can only hold if sortResourcesByWave actually reorders them — the
	// fixture no longer arrives pre-sorted. The CRD is placed in wave 2 so that it
	// ending up first in SucceededRestores proves the CRD-first apply pass, not the
	// wave ordering (wave 2 is applied after wave 1).
	writer := &BRHandler{Log: logr.Discard()}
	backupDir, err := prepareLocalBackupDir()
	require.NoError(t, err)
	collected := []collectedBackup{
		{
			spec:      BackupSpec{Name: "wave1"},
			restore:   &RestoreSpec{ApplyWave: "1"},
			resources: []*unstructured.Unstructured{svc, secret, sa, cm, nsObj},
		},
		{
			spec:      BackupSpec{Name: "wave2"},
			restore:   &RestoreSpec{ApplyWave: "2"},
			resources: []*unstructured.Unstructured{widget, cm2, crd},
		},
	}
	require.NoError(t, writer.writeCollectedBackups(backupDir, collected, &BackupTracker{}))

	// Restore into a fresh fake dynamic client. A reactor reports the CRD as
	// Established once created so waitForCRDEstablished succeeds without the fake
	// setting the condition itself.
	dc := dynamicfake.NewSimpleDynamicClient(roundTripDynScheme())
	crdCreated := false
	dc.PrependReactor("get", "customresourcedefinitions", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if !crdCreated {
			return true, nil, k8serrors.NewNotFound(
				schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"}, "widgets.example.io")
		}
		return true, establishedCRD("widgets.example.io"), nil
	})
	dc.PrependReactor("create", "customresourcedefinitions", func(action clienttesting.Action) (bool, runtime.Object, error) {
		crdCreated = true
		return false, nil, nil
	})

	h := &BRHandler{DynamicClient: dc, DiscoveryClient: roundTripDiscovery(), Log: logr.Discard()}

	rt, err := h.StartRestore(ctx, nil, []ibuv1.BackupContentRef{{Name: "bc"}})
	require.NoError(t, err)
	require.Empty(t, rt.FailedRestores)
	require.Len(t, rt.SucceededRestores, 8, "every backed-up resource must be restored")

	// CRDs are applied before everything else, regardless of their configured wave.
	// The CRD is staged in wave 2, so its appearing first can only come from the
	// CRD-first apply pass, not from wave ordering.
	assert.Equal(t, "CustomResourceDefinition//widgets.example.io", rt.SucceededRestores[0],
		"the CRD must be applied before any other resource")

	order := rt.SucceededRestores
	// Within-wave kind order (Namespace wave-order 0 < ConfigMap 5 < Service 7).
	// Wave 1 is staged in reverse kind order, so these only hold if
	// sortResourcesByWave reorders it.
	assert.Less(t, indexOf(order, "Namespace//app-ns"), indexOf(order, "ConfigMap/app-ns/cm"),
		"Namespace must be restored before ConfigMap (within-wave kind order)")
	assert.Less(t, indexOf(order, "ConfigMap/app-ns/cm"), indexOf(order, "Service/app-ns/svc"),
		"ConfigMap must be restored before Service (within-wave kind order)")
	// Cross-wave order: wave 1's Service (kind order 7) must be restored before
	// wave 2's ConfigMap (kind order 5). A global kind sort would invert this, so
	// it holds only because waves are applied as ordered groups.
	assert.Less(t, indexOf(order, "Service/app-ns/svc"), indexOf(order, "ConfigMap/app-ns/cm2"),
		"wave 1 resources must be restored before wave 2 resources (wave-group order)")
	// The wave 2 custom resource is restored after its wave 1 dependencies too.
	assert.Less(t, indexOf(order, "Service/app-ns/svc"), indexOf(order, "Widget/app-ns/w1"),
		"wave 1 resources must be restored before the wave 2 custom resource")

	nsGVR := schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	svcGVR := schema.GroupVersionResource{Version: "v1", Resource: "services"}
	saGVR := schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}
	widgetGVR := schema.GroupVersionResource{Group: "example.io", Version: "v1", Resource: "widgets"}

	// Every object is recreated in the target cluster.
	_, err = dc.Resource(nsGVR).Get(ctx, "app-ns", metav1.GetOptions{})
	assert.NoError(t, err, "Namespace must be recreated")
	_, err = dc.Resource(secretGVR).Namespace("app-ns").Get(ctx, "my-secret", metav1.GetOptions{})
	assert.NoError(t, err, "Secret must be recreated")
	gotWidget, err := dc.Resource(widgetGVR).Namespace("app-ns").Get(ctx, "w1", metav1.GetOptions{})
	assert.NoError(t, err, "custom resource must be recreated after its CRD")
	assert.Equal(t, "w1", gotWidget.GetName())

	// stripRestoreMetadata removed the cluster-assigned uid from the ConfigMap.
	gotCM, err := dc.Resource(cmGVR).Namespace("app-ns").Get(ctx, "cm", metav1.GetOptions{})
	require.NoError(t, err)
	_, uidPresent, _ := unstructured.NestedString(gotCM.Object, "metadata", "uid")
	assert.False(t, uidPresent, "the non-portable metadata.uid must be stripped on restore")

	// prepareServiceForRestore cleared the non-headless clusterIP.
	gotSvc, err := dc.Resource(svcGVR).Namespace("app-ns").Get(ctx, "svc", metav1.GetOptions{})
	require.NoError(t, err)
	_, clusterIPPresent, _ := unstructured.NestedString(gotSvc.Object, "spec", "clusterIP")
	assert.False(t, clusterIPPresent, "the Service clusterIP must be stripped on restore")

	// prepareServiceAccountForRestore dropped the auto-generated token/dockercfg refs
	// while keeping the user-managed secret reference.
	gotSA, err := dc.Resource(saGVR).Namespace("app-ns").Get(ctx, "sa", metav1.GetOptions{})
	require.NoError(t, err)
	saSecrets, _, _ := unstructured.NestedSlice(gotSA.Object, "secrets")
	var saSecretNames []string
	for _, s := range saSecrets {
		if m, ok := s.(map[string]interface{}); ok {
			name, _ := m["name"].(string)
			saSecretNames = append(saSecretNames, name)
		}
	}
	assert.Equal(t, []string{"my-secret"}, saSecretNames,
		"auto-generated service-account token refs must be filtered, the user secret kept")
	saImagePullSecrets, found, _ := unstructured.NestedSlice(gotSA.Object, "imagePullSecrets")
	assert.True(t, found)
	assert.Empty(t, saImagePullSecrets, "auto-generated dockercfg imagePullSecrets must be filtered")

	// Mark the restore completed and re-run: the marker makes a re-entrant restore a
	// no-op that applies nothing.
	require.NoError(t, h.MarkRestoreCompleted(ctx))

	var createsAfterCompletion int
	dc.PrependReactor("create", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		createsAfterCompletion++
		return false, nil, nil
	})
	rt2, err := h.StartRestore(ctx, nil, []ibuv1.BackupContentRef{{Name: "bc"}})
	require.NoError(t, err)
	assert.Empty(t, rt2.SucceededRestores, "a completed restore must apply nothing on re-entry")
	assert.Zero(t, createsAfterCompletion, "no resource may be created once the restore-completed marker exists")
}
