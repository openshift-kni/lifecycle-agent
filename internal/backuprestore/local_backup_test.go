/*
Copyright 2023.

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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	backupcontentv1 "github.com/openshift-kni/lifecycle-agent/api/backupcontent/v1"
	ibuv1 "github.com/openshift-kni/lifecycle-agent/api/imagebasedupgrade/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// flakyDiscovery wraps a fakeDiscovery so ServerPreferredResources fails with a
// transient error for a bounded number of leading calls (or always, when
// alwaysErr is set), letting tests exercise the discovery retry path.
type flakyDiscovery struct {
	*fakeDiscovery
	transientLeadingFailures int
	alwaysErr                error
	calls                    int
}

func (f *flakyDiscovery) ServerPreferredResources() ([]*metav1.APIResourceList, error) {
	f.calls++
	if f.alwaysErr != nil {
		return nil, f.alwaysErr
	}
	if f.calls <= f.transientLeadingFailures {
		return nil, k8serrors.NewServiceUnavailable("discovery temporarily unavailable")
	}
	return f.fakeDiscovery.ServerPreferredResources()
}

// TestFetchResourcesRetriesTransientListErrors verifies that the oadpContent fetch
// path retries a transient List error with a bounded in-process backoff before
// giving up: a single transient failure is retried and then succeeds, while a
// persistent transient failure fails the backup after the retries are exhausted.
func TestFetchResourcesRetriesTransientListErrors(t *testing.T) {
	disc := coreV1Discovery()
	spec := BackupSpec{
		Name:                             "backup-retry",
		IncludedNamespaces:               []string{"app-ns"},
		IncludedNamespaceScopedResources: []string{"configmaps"},
	}

	t.Run("a transient list error is retried then succeeds", func(t *testing.T) {
		withFastTransientBackoff(t)
		dc := dynamicfake.NewSimpleDynamicClient(newNamespaceScheme(),
			newNamespace("app-ns"), newConfigMap("cm1", "app-ns", "v"))

		var listAttempts int
		dc.PrependReactor("list", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
			listAttempts++
			if listAttempts == 1 {
				return true, nil, k8serrors.NewServiceUnavailable("kube-apiserver is temporarily unavailable")
			}
			return false, nil, nil
		})

		h := &BRHandler{DynamicClient: dc, DiscoveryClient: disc, Log: logr.Discard()}
		resources, err := h.fetchResources(context.Background(), spec)
		assert.NoError(t, err)
		assert.Equal(t, 2, listAttempts, "a transient list error must be retried once then succeed")
		names := resourceNames(resources)
		assert.Contains(t, names, "app-ns")
		assert.Contains(t, names, "cm1")
	})

	t.Run("a persistent transient list error fails the backup after retries", func(t *testing.T) {
		withFastTransientBackoff(t)
		dc := dynamicfake.NewSimpleDynamicClient(newNamespaceScheme(),
			newNamespace("app-ns"), newConfigMap("cm1", "app-ns", "v"))

		var listAttempts int
		dc.PrependReactor("list", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
			listAttempts++
			return true, nil, k8serrors.NewServiceUnavailable("kube-apiserver is unavailable")
		})

		h := &BRHandler{DynamicClient: dc, DiscoveryClient: disc, Log: logr.Discard()}
		_, err := h.fetchResources(context.Background(), spec)
		assert.Error(t, err)
		assert.Greater(t, listAttempts, 1, "a persistent transient list error must be retried before failing")
	})
}

// TestGetServerPreferredResourcesRetries verifies that a transient full discovery
// failure is retried with a bounded in-process backoff and then succeeds, while a
// persistent transient failure fails after the retries are exhausted. A partial
// discovery failure is covered separately and is never retried.
func TestGetServerPreferredResourcesRetries(t *testing.T) {
	t.Run("transient discovery failure is retried then succeeds", func(t *testing.T) {
		withFastTransientBackoff(t)
		fd := &flakyDiscovery{fakeDiscovery: coreV1Discovery(), transientLeadingFailures: 1}
		h := &BRHandler{DiscoveryClient: fd, Log: logr.Discard()}

		lists, failedGroups, err := h.getServerPreferredResources(context.Background())
		assert.NoError(t, err)
		assert.Empty(t, failedGroups)
		assert.NotEmpty(t, lists, "the discovered resources must be returned after the retry succeeds")
		assert.Equal(t, 2, fd.calls, "discovery must be retried once then succeed")
	})

	t.Run("persistent transient discovery failure fails after retries", func(t *testing.T) {
		withFastTransientBackoff(t)
		fd := &flakyDiscovery{fakeDiscovery: coreV1Discovery(),
			alwaysErr: k8serrors.NewServiceUnavailable("discovery unavailable")}
		h := &BRHandler{DiscoveryClient: fd, Log: logr.Discard()}

		_, _, err := h.getServerPreferredResources(context.Background())
		assert.Error(t, err)
		assert.Greater(t, fd.calls, 1, "a persistent transient discovery failure must be retried before failing")
	})
}

func newNamespaceScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(
		schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(
		schema.GroupVersionKind{Version: "v1", Kind: "NamespaceList"}, &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(
		schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(
		schema.GroupVersionKind{Version: "v1", Kind: "ConfigMapList"}, &unstructured.UnstructuredList{})
	return scheme
}

// coreV1Discovery exposes the core v1 namespaced types used by the backup fetch
// tests (namespaces, configmaps) so the strict GVR-resolution path resolves them.
func coreV1Discovery() *fakeDiscovery {
	return &fakeDiscovery{byGV: map[string]*metav1.APIResourceList{
		"v1": {
			GroupVersion: "v1",
			APIResources: []metav1.APIResource{
				{Name: "namespaces", SingularName: "namespace", Namespaced: false, Kind: "Namespace"},
				{Name: "configmaps", SingularName: "configmap", Namespaced: true, Kind: "ConfigMap"},
			},
		},
	}}
}

func newNamespace(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]interface{}{
			"name":            name,
			"resourceVersion": "1",
		},
	}}
}

// TestFetchResourcesIncludedNamespaceExistence verifies that fetchResources fails
// the backup when an explicitly included namespace does not exist, while an
// existing included namespace is backed up normally. This mirrors Velero's
// behavior of not silently reporting a successful backup for configured
// resources that are missing.
func TestFetchResourcesIncludedNamespaceExistence(t *testing.T) {
	disc := coreV1Discovery()

	t.Run("existing included namespace is backed up", func(t *testing.T) {
		dc := dynamicfake.NewSimpleDynamicClient(newNamespaceScheme(), newNamespace("exists-ns"))
		h := &BRHandler{DynamicClient: dc, DiscoveryClient: disc, Log: logr.Discard()}

		resources, err := h.fetchResources(context.Background(), BackupSpec{
			Name:                             "backup-ok",
			IncludedNamespaces:               []string{"exists-ns"},
			IncludedNamespaceScopedResources: []string{"configmaps"},
		})
		assert.NoError(t, err)
		assert.Len(t, resources, 1, "the included namespace object must be backed up")
		assert.Equal(t, "exists-ns", resources[0].GetName())
		assert.Equal(t, "Namespace", resources[0].GetKind())
	})

	t.Run("missing included namespace fails the backup", func(t *testing.T) {
		dc := dynamicfake.NewSimpleDynamicClient(newNamespaceScheme())
		h := &BRHandler{DynamicClient: dc, DiscoveryClient: disc, Log: logr.Discard()}

		resources, err := h.fetchResources(context.Background(), BackupSpec{
			Name:               "backup-missing-ns",
			IncludedNamespaces: []string{"missing-ns"},
		})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "missing-ns")
		assert.Contains(t, err.Error(), "does not exist")
		assert.Nil(t, resources, "no resources must be returned when an included namespace is missing")
	})
}

// TestFetchResourcesUnresolvedTypeFails verifies that a configured namespace-scoped
// resource type that cannot be resolved via discovery fails the backup rather than
// being silently skipped.
func TestFetchResourcesUnresolvedTypeFails(t *testing.T) {
	disc := coreV1Discovery()
	dc := dynamicfake.NewSimpleDynamicClient(newNamespaceScheme(), newNamespace("app-ns"))
	h := &BRHandler{DynamicClient: dc, DiscoveryClient: disc, Log: logr.Discard()}

	_, err := h.fetchResources(context.Background(), BackupSpec{
		Name:                             "backup-unresolved",
		IncludedNamespaces:               []string{"app-ns"},
		IncludedNamespaceScopedResources: []string{"widgets.example.io"},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "widgets.example.io")
	assert.Contains(t, err.Error(), "not found")
}

// TestFetchClusterScopedResourceScopeMismatch verifies that a resource configured
// as cluster-scoped but reported namespace-scoped by discovery fails the backup.
func TestFetchClusterScopedResourceScopeMismatch(t *testing.T) {
	disc := coreV1Discovery() // configmaps are namespace-scoped
	dc := dynamicfake.NewSimpleDynamicClient(newNamespaceScheme())
	h := &BRHandler{DynamicClient: dc, DiscoveryClient: disc, Log: logr.Discard()}

	_, err := h.fetchResources(context.Background(), BackupSpec{
		Name:                           "backup-scope",
		IncludedClusterScopedResources: []string{"configmaps"},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "namespace-scoped per discovery")
}

// TestIsJobCompletedOrFailed verifies that only Jobs with a Complete or Failed
// condition set to True are reported as terminated.
func TestIsJobCompletedOrFailed(t *testing.T) {
	newJob := func(conditions []interface{}) *unstructured.Unstructured {
		obj := map[string]interface{}{
			"apiVersion": "batch/v1",
			"kind":       "Job",
			"metadata":   map[string]interface{}{"name": "j", "namespace": "ns"},
		}
		if conditions != nil {
			obj["status"] = map[string]interface{}{"conditions": conditions}
		}
		return &unstructured.Unstructured{Object: obj}
	}
	cond := func(t, s string) interface{} {
		return map[string]interface{}{"type": t, "status": s}
	}

	t.Run("Complete condition True is terminated", func(t *testing.T) {
		assert.True(t, isJobCompletedOrFailed(newJob([]interface{}{cond("Complete", "True")})))
	})
	t.Run("Failed condition True is terminated", func(t *testing.T) {
		assert.True(t, isJobCompletedOrFailed(newJob([]interface{}{cond("Failed", "True")})))
	})
	t.Run("Complete condition False is not terminated", func(t *testing.T) {
		assert.False(t, isJobCompletedOrFailed(newJob([]interface{}{cond("Complete", "False")})))
	})
	t.Run("running Job with no conditions is not terminated", func(t *testing.T) {
		assert.False(t, isJobCompletedOrFailed(newJob(nil)))
	})
	t.Run("non-Job resource is never terminated", func(t *testing.T) {
		pod := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"status":     map[string]interface{}{"conditions": []interface{}{cond("Complete", "True")}},
		}}
		assert.False(t, isJobCompletedOrFailed(pod))
	})
}

// TestWriteAndLoadGroupRestoreConfig verifies that a restore group's per-backup
// configuration round-trips through disk, maps each resource file to its own
// configuration (so backups sharing a group keep distinct settings), and that its
// checksum entry matches the written file.
func TestWriteAndLoadGroupRestoreConfig(t *testing.T) {
	backupDir := t.TempDir()
	dirName := "restore-1"
	groupDir := filepath.Join(backupDir, dirName)
	assert.NoError(t, os.MkdirAll(groupDir, 0o700))

	entries := []groupRestoreConfigEntry{
		{
			RestoreStatusResources: []string{"LogicalVolumes", "deployments"},
			RestorePVs:             true,
			Files:                  []string{"1_persistentvolume__pv1.yaml", "2_deployment_app-ns_d1.yaml"},
		},
		{
			RestorePVs: false,
			Files:      []string{"3_configmap_app-ns_cm1.yaml"},
		},
	}

	checksum, err := writeGroupRestoreConfig(groupDir, dirName, entries)
	assert.NoError(t, err)
	assert.Contains(t, checksum, filepath.Join(dirName, restoreConfigFileName))

	relPath := filepath.Join(dirName, restoreConfigFileName)
	fileConfig, err := loadGroupRestoreConfig(groupDir, dirName, map[string]bool{relPath: true})
	assert.NoError(t, err)

	// The first backup's files carry its status/PV configuration.
	cfg := fileConfig["1_persistentvolume__pv1.yaml"]
	assert.NotNil(t, cfg)
	assert.True(t, cfg.RestorePVs)
	assert.Equal(t, []string{"LogicalVolumes", "deployments"}, cfg.RestoreStatusResources)
	assert.True(t, cfg.statusResourceSet()["logicalvolumes"])
	assert.True(t, cfg.statusResourceSet()["deployments"])
	assert.Same(t, cfg, fileConfig["2_deployment_app-ns_d1.yaml"])

	// The second backup in the same group keeps its own (different) configuration.
	cfg2 := fileConfig["3_configmap_app-ns_cm1.yaml"]
	assert.NotNil(t, cfg2)
	assert.False(t, cfg2.RestorePVs)
	assert.Empty(t, cfg2.RestoreStatusResources)

	t.Run("empty entries write a valid empty config", func(t *testing.T) {
		d := t.TempDir()
		gd := filepath.Join(d, "restore-2")
		assert.NoError(t, os.MkdirAll(gd, 0o700))
		_, err := writeGroupRestoreConfig(gd, "restore-2", nil)
		assert.NoError(t, err)
		data, err := os.ReadFile(filepath.Join(gd, restoreConfigFileName))
		assert.NoError(t, err)
		parsed := &groupRestoreConfig{}
		assert.NoError(t, json.Unmarshal(data, parsed))
		assert.Empty(t, parsed.Entries)
	})

	t.Run("config file not in checksum manifest is rejected", func(t *testing.T) {
		_, err := loadGroupRestoreConfig(groupDir, dirName, map[string]bool{})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not listed in checksum manifest")
	})

	t.Run("missing config file fails the restore", func(t *testing.T) {
		// Layout 1.0.0 always writes restore-config.json for every group, so an
		// absent file signals an incomplete/corrupted backup and must fail rather
		// than silently restoring with no status restoration and no PV rebinding.
		emptyDir := t.TempDir()
		_, err := loadGroupRestoreConfig(emptyDir, "restore-3", map[string]bool{})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), restoreConfigFileName)
	})
}

// TestAssignRestoreOrdinals verifies that backups are mapped to 1-based restore
// ordinal groups ordered by the paired Restore CR's apply-wave (missing last),
// that duplicate waves share an ordinal, and that the Backup CR's apply-wave never
// affects the grouping.
func TestAssignRestoreOrdinals(t *testing.T) {
	// Backup apply-waves are set opposite to the restore apply-waves to prove they
	// do not influence the restore grouping.
	collected := []collectedBackup{
		{spec: BackupSpec{Name: "e", ApplyWave: "1"}, restore: nil},                               // missing restore wave -> final group
		{spec: BackupSpec{Name: "c", ApplyWave: "99"}, restore: &RestoreSpec{ApplyWave: "0"}},     // wave 0
		{spec: BackupSpec{Name: "a", ApplyWave: "-999"}, restore: &RestoreSpec{ApplyWave: "-10"}}, // wave -10
		{spec: BackupSpec{Name: "d", ApplyWave: "0"}, restore: &RestoreSpec{ApplyWave: "50"}},     // wave 50
		{spec: BackupSpec{Name: "b", ApplyWave: ""}, restore: &RestoreSpec{ApplyWave: "-1"}},      // wave -1
		{spec: BackupSpec{Name: "c2"}, restore: &RestoreSpec{ApplyWave: "0"}},                     // duplicate wave 0
	}

	buckets, numGroups := assignRestoreOrdinals(collected)
	assert.Equal(t, 5, numGroups, "five distinct restore waves (-10, -1, 0, 50, missing)")

	// restore-1: wave -10, restore-2: wave -1, restore-3: wave 0 (shared),
	// restore-4: wave 50, restore-5: missing.
	assert.Equal(t, []string{"a"}, specNames(buckets[1]))
	assert.Equal(t, []string{"b"}, specNames(buckets[2]))
	assert.Equal(t, []string{"c", "c2"}, specNames(buckets[3]))
	assert.Equal(t, []string{"d"}, specNames(buckets[4]))
	assert.Equal(t, []string{"e"}, specNames(buckets[5]))
}

func specNames(bucket []collectedBackup) []string {
	names := make([]string, 0, len(bucket))
	for _, c := range bucket {
		names = append(names, c.spec.Name)
	}
	return names
}

// TestLoadBackupResourcesByWaveNumericOrder verifies that restore ordinal group
// directories are loaded in numeric ordinal order regardless of zero-padding, that
// the resource files within a group are ordered by their numeric index prefix
// (not lexically), that the per-group config is associated with the right files,
// and that an unprefixed resource file is rejected.
func TestLoadBackupResourcesByWaveNumericOrder(t *testing.T) {
	backupPath := t.TempDir()
	validatedFiles := map[string]bool{}

	writeCM := func(dir, fileName, name string) {
		content := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n  namespace: ns\n"
		assert.NoError(t, os.WriteFile(filepath.Join(backupPath, dir, fileName), []byte(content), 0o600))
		validatedFiles[filepath.Join(dir, fileName)] = true
	}

	// Two groups written with two-digit zero-padding to exercise numeric parsing.
	assert.NoError(t, os.MkdirAll(filepath.Join(backupPath, "restore-01"), 0o700))
	assert.NoError(t, os.MkdirAll(filepath.Join(backupPath, "restore-02"), 0o700))

	// Group 1 holds ten files; "10_" must sort after "2_" (numeric), not before it
	// (lexical).
	var g1Files []string
	for i := 1; i <= 10; i++ {
		fileName := fmt.Sprintf("%d_configmap_ns_cm-%02d.yaml", i, i)
		writeCM("restore-01", fileName, fmt.Sprintf("cm-%02d", i))
		g1Files = append(g1Files, fileName)
	}
	g1Cfg, err := writeGroupRestoreConfig(
		filepath.Join(backupPath, "restore-01"), "restore-01",
		[]groupRestoreConfigEntry{{RestorePVs: true, Files: g1Files}})
	assert.NoError(t, err)
	validatedFiles[filepath.Join("restore-01", restoreConfigFileName)] = true
	assert.Contains(t, g1Cfg, filepath.Join("restore-01", restoreConfigFileName))

	// Group 2 holds a single file.
	writeCM("restore-02", "1_configmap_ns_late.yaml", "late")
	_, err = writeGroupRestoreConfig(
		filepath.Join(backupPath, "restore-02"), "restore-02",
		[]groupRestoreConfigEntry{{Files: []string{"1_configmap_ns_late.yaml"}}})
	assert.NoError(t, err)
	validatedFiles[filepath.Join("restore-02", restoreConfigFileName)] = true

	groups, err := loadBackupResourcesByWave(backupPath, validatedFiles, logr.Discard())
	assert.NoError(t, err)
	assert.Len(t, groups, 2)

	// Group 1 comes before group 2 (ordinal order) and holds its ten files in
	// numeric-index order.
	assert.Equal(t, 1, groups[0].wave)
	assert.Len(t, groups[0].resources, 10)
	var loadedOrder []string
	for _, r := range groups[0].resources {
		loadedOrder = append(loadedOrder, r.fileName)
		assert.NotNil(t, r.restoreConfig, "every group-1 file must carry its config")
		assert.True(t, r.restoreConfig.RestorePVs)
	}
	assert.Equal(t, g1Files, loadedOrder, "resources must load in numeric-index order")

	assert.Equal(t, 2, groups[1].wave)
	assert.Len(t, groups[1].resources, 1)

	t.Run("resource file without a numeric prefix is rejected", func(t *testing.T) {
		bad := t.TempDir()
		assert.NoError(t, os.MkdirAll(filepath.Join(bad, "restore-1"), 0o700))
		assert.NoError(t, os.WriteFile(
			filepath.Join(bad, "restore-1", "noindex.yaml"),
			[]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n"), 0o600))
		// Layout 1.0.0 always writes a restore-config.json per group; provide one so
		// the load reaches (and rejects on) the unprefixed resource file rather than
		// failing earlier on the now-mandatory config file.
		_, err := writeGroupRestoreConfig(
			filepath.Join(bad, "restore-1"), "restore-1",
			[]groupRestoreConfigEntry{{Files: []string{"noindex.yaml"}}})
		assert.NoError(t, err)
		vf := map[string]bool{
			filepath.Join("restore-1", "noindex.yaml"):        true,
			filepath.Join("restore-1", restoreConfigFileName): true,
		}
		_, err = loadBackupResourcesByWave(bad, vf, logr.Discard())
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "no numeric index prefix")
	})
}

// TestFetchResourcesApplyLabelMissingFails verifies that an apply-label entry
// naming an object that does not exist fails the backup.
func TestFetchResourcesApplyLabelMissingFails(t *testing.T) {
	disc := coreV1Discovery()
	dc := dynamicfake.NewSimpleDynamicClient(newNamespaceScheme())
	h := &BRHandler{DynamicClient: dc, DiscoveryClient: disc, Log: logr.Discard()}

	_, err := h.fetchResources(context.Background(), BackupSpec{
		Name:       "backup-applylabel",
		ApplyLabel: "v1/configmaps/app-ns/missing-cm",
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "missing-cm")
	assert.Contains(t, err.Error(), "not found")
}

// oadpBackupConfigMap builds a ConfigMap carrying a Velero Backup/Restore CR pair, the
// shape the deprecated spec.oadpContent path consumes.
func oadpBackupConfigMap(name, namespace, backupYAML, restoreYAML string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data:       map[string]string{"backup.yaml": backupYAML, "restore.yaml": restoreYAML},
	}
}

// newOadpValidationHandler builds a BRHandler wired to a typed client holding the given
// ConfigMaps, a fake dynamic client holding the given live cluster objects, and a
// discovery client that knows the core v1 kinds the oadpContent validation tests use.
func newOadpValidationHandler(t *testing.T, cms []*corev1.ConfigMap, liveObjs ...runtime.Object) *BRHandler {
	t.Helper()
	clientObjs := make([]client.Object, 0, len(cms))
	for _, cm := range cms {
		clientObjs = append(clientObjs, cm)
	}
	c, err := getFakeClientFromObjects(clientObjs...)
	assert.NoError(t, err)
	dc := dynamicfake.NewSimpleDynamicClient(backupContentDynScheme(), liveObjs...)
	return &BRHandler{Client: c, DynamicClient: dc, DiscoveryClient: backupContentDiscovery(), Log: logr.Discard()}
}

const oadpRestoreYAML = `apiVersion: velero.io/v1
kind: Restore
metadata:
  name: r1
spec:
  backupName: b1
`

// TestValidateBackupConfigmapsStructuralFindingSkipsDrill verifies that a structural
// finding from the shared validator (Part 1) prevents the live backup drill (Part 2): an
// unknown resource kind is reported, and the live declared-namespace check (which would
// otherwise report the missing namespace) never runs.
func TestValidateBackupConfigmapsStructuralFindingSkipsDrill(t *testing.T) {
	backupYAML := `apiVersion: velero.io/v1
kind: Backup
metadata:
  name: b1
spec:
  includedNamespaces:
  - app-ns
  includedNamespaceScopedResources:
  - widgets
`
	// No "app-ns" namespace exists live, so if the drill ran it would also report a
	// missing-namespace finding.
	h := newOadpValidationHandler(t, []*corev1.ConfigMap{
		oadpBackupConfigMap("backup-cm", "openshift-adp", backupYAML, oadpRestoreYAML),
	})

	err := h.ValidateBackupConfigmaps(context.Background(), []ibuv1.ConfigMapRef{
		{Name: "backup-cm", Namespace: "openshift-adp"},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "widgets", "the structural finding for the unknown kind must be reported")
	assert.NotContains(t, err.Error(), "does not exist",
		"the live drill must not run while a structural finding is present")
}

// TestValidateBackupConfigmapsLiveDrillFinding verifies that a structurally valid
// oadpContent referencing a non-existent namespace yields a live-drill finding (Part 2),
// returned as a plain, requeueable error at Prep.
func TestValidateBackupConfigmapsLiveDrillFinding(t *testing.T) {
	backupYAML := `apiVersion: velero.io/v1
kind: Backup
metadata:
  name: b1
spec:
  includedNamespaces:
  - missing-ns
  includedNamespaceScopedResources:
  - configmaps
`
	h := newOadpValidationHandler(t, []*corev1.ConfigMap{
		oadpBackupConfigMap("backup-cm", "openshift-adp", backupYAML, oadpRestoreYAML),
	})

	err := h.ValidateBackupConfigmaps(context.Background(), []ibuv1.ConfigMapRef{
		{Name: "backup-cm", Namespace: "openshift-adp"},
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "missing-ns")
	assert.Contains(t, err.Error(), "does not exist")
}

// TestValidateBackupConfigmapsReturnsPlainError verifies that at Prep a validation finding
// is returned as a plain error, not a terminal BRStatusError, so the controller can wrap it
// as retryable and requeue (parity with ValidateBackupContent).
func TestValidateBackupConfigmapsReturnsPlainError(t *testing.T) {
	backupYAML := `apiVersion: velero.io/v1
kind: Backup
metadata:
  name: b1
spec:
  includedNamespaces:
  - missing-ns
  includedNamespaceScopedResources:
  - configmaps
`
	h := newOadpValidationHandler(t, []*corev1.ConfigMap{
		oadpBackupConfigMap("backup-cm", "openshift-adp", backupYAML, oadpRestoreYAML),
	})

	err := h.ValidateBackupConfigmaps(context.Background(), []ibuv1.ConfigMapRef{
		{Name: "backup-cm", Namespace: "openshift-adp"},
	})
	assert.Error(t, err)
	assert.False(t, IsBRFailedValidationError(err), "a Prep finding must be a plain, requeueable error")
	assert.False(t, IsBRFailedError(err), "a Prep finding must be a plain, requeueable error")
}

// TestStartBackupFromConfigmapsRevalidationIsTerminal verifies that the same invalid
// oadpContent re-validated at Upgrade pre-pivot (via StartBackup) is terminal: the shared
// validator's finding is returned as a BRFailedValidationError, so the upgrade aborts
// without requeuing.
func TestStartBackupFromConfigmapsRevalidationIsTerminal(t *testing.T) {
	backupYAML := `apiVersion: velero.io/v1
kind: Backup
metadata:
  name: b1
spec:
  includedNamespaces:
  - missing-ns
  includedNamespaceScopedResources:
  - configmaps
`
	h := newOadpValidationHandler(t, []*corev1.ConfigMap{
		oadpBackupConfigMap("backup-cm", "openshift-adp", backupYAML, oadpRestoreYAML),
	})

	_, err := h.StartBackup(context.Background(), []ibuv1.ConfigMapRef{
		{Name: "backup-cm", Namespace: "openshift-adp"},
	}, nil)
	assert.Error(t, err)
	assert.True(t, IsBRFailedValidationError(err),
		"a revalidation finding at Upgrade pre-pivot must be terminal, got: %v", err)
	assert.Contains(t, err.Error(), "missing-ns")
}

// TestStartBackupFromConfigmapsGetConfigmapsErrorIsTerminal verifies that a non-NotFound
// error while fetching the referenced backup ConfigMaps at Upgrade pre-pivot is terminal
// (BRFailedValidationError), so the upgrade aborts instead of requeuing forever — matching
// the IsNotFound sibling branch and the backupContent path. Any error in the Upgrade stage
// is terminal.
func TestStartBackupFromConfigmapsGetConfigmapsErrorIsTerminal(t *testing.T) {
	cm := oadpBackupConfigMap("backup-cm", "openshift-adp", `apiVersion: velero.io/v1
kind: Backup
metadata:
  name: b1
spec:
  includedNamespaces:
  - app-ns
  includedNamespaceScopedResources:
  - configmaps
`, oadpRestoreYAML)
	c := fake.NewClientBuilder().
		WithScheme(testscheme).
		WithObjects(cm).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok {
					// A generic (non-NotFound) API error, e.g. a transient API server failure.
					return k8serrors.NewInternalError(fmt.Errorf("simulated API server error"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	h := &BRHandler{
		Client:          c,
		DynamicClient:   dynamicfake.NewSimpleDynamicClient(backupContentDynScheme()),
		DiscoveryClient: backupContentDiscovery(),
		Log:             logr.Discard(),
	}

	_, err := h.StartBackup(context.Background(), []ibuv1.ConfigMapRef{
		{Name: "backup-cm", Namespace: "openshift-adp"},
	}, nil)
	assert.Error(t, err)
	assert.True(t, IsBRFailedValidationError(err),
		"a non-NotFound GetConfigMaps error at Upgrade pre-pivot must be terminal, got: %v", err)
	assert.Contains(t, err.Error(), "failed to get backup configmaps")
}

// allResourceFileNames returns every resource file name (joined) across all restore
// group directories under a backup root, for asserting which resources were written.
func allResourceFileNames(t *testing.T, root string) string {
	t.Helper()
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	var joined string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(root, e.Name()))
		require.NoError(t, err)
		for _, f := range files {
			joined += f.Name() + "\n"
		}
	}
	return joined
}

// TestStartBackupSecondRunRemovesStaleFiles is the re-entrancy regression test: a
// second StartBackup that captures a smaller resource set must not leave stale
// resource files behind (prepareLocalBackupDir clears the directory first), and the
// pruned backup must still restore successfully.
func TestStartBackupSecondRunRemovesStaleFiles(t *testing.T) {
	ctx := context.Background()

	ns := newUnstructuredWithLabels("Namespace", "app-ns", "", nil)
	cm1 := newUnstructuredWithLabels("ConfigMap", "cm1", "app-ns", nil)
	cm2 := newUnstructuredWithLabels("ConfigMap", "cm2", "app-ns", nil)
	bc := &backupcontentv1.BackupContent{
		ObjectMeta: metav1.ObjectMeta{Name: "bc", Namespace: "lca-ns"},
		Spec: backupcontentv1.BackupContentSpec{
			Namespaces:          []string{"app-ns"},
			NamespacedResources: []backupcontentv1.ResourceSelector{{Kind: "configmaps"}},
		},
	}
	h, tmp := startBackupTestHandler(t, "lca-ns", []runtime.Object{ns, cm1, cm2}, bc)
	root := filepath.Join(tmp, LocalBackupPath)

	// First backup captures both configmaps.
	_, err := h.StartBackup(ctx, nil, []ibuv1.BackupContentRef{{Name: "bc"}})
	require.NoError(t, err)
	firstRun := allResourceFileNames(t, root)
	assert.Contains(t, firstRun, "cm1")
	assert.Contains(t, firstRun, "cm2")

	// Remove cm2 so the second run captures a smaller set.
	cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	require.NoError(t, h.DynamicClient.Resource(cmGVR).Namespace("app-ns").Delete(ctx, "cm2", metav1.DeleteOptions{}))

	// Second backup must leave no stale cm2 file behind.
	_, err = h.StartBackup(ctx, nil, []ibuv1.BackupContentRef{{Name: "bc"}})
	require.NoError(t, err)
	secondRun := allResourceFileNames(t, root)
	assert.Contains(t, secondRun, "cm1")
	assert.NotContains(t, secondRun, "cm2", "a shrunk second backup must not leave the stale cm2 file behind")

	// The pruned backup restores successfully (and cm2 is not resurrected).
	rt, err := h.StartRestore(ctx, nil, []ibuv1.BackupContentRef{{Name: "bc"}})
	require.NoError(t, err)
	assert.Empty(t, rt.FailedRestores)
	assert.Contains(t, rt.SucceededRestores, "ConfigMap/app-ns/cm1")
	assert.NotContains(t, rt.SucceededRestores, "ConfigMap/app-ns/cm2",
		"the stale resource must not be restored after being pruned from the backup")
}

// clusterScopedAPIResources advertises a cluster-scoped type (persistentvolumes)
// and a namespace-scoped one (configmaps) for the fetchClusterScopedResources tests.
func clusterScopedAPIResources() []*metav1.APIResourceList {
	return []*metav1.APIResourceList{
		{GroupVersion: "v1", APIResources: []metav1.APIResource{
			{Name: "persistentvolumes", SingularName: "persistentvolume", Namespaced: false, Kind: "PersistentVolume"},
			{Name: "configmaps", SingularName: "configmap", Namespaced: true, Kind: "ConfigMap"},
		}},
	}
}

// TestFetchClusterScopedResources verifies the oadpContent cluster-scoped fetch
// path: a successful list, a label-selector-scoped list, an excluded kind, and a
// propagated list error.
func TestFetchClusterScopedResources(t *testing.T) {
	ctx := context.Background()
	apiLists := clusterScopedAPIResources()
	failed := map[string]bool{}

	t.Run("successful list returns all cluster-scoped resources", func(t *testing.T) {
		dc := dynamicfake.NewSimpleDynamicClient(backupContentDynScheme(),
			newUnstructuredWithLabels("PersistentVolume", "pv1", "", nil),
			newUnstructuredWithLabels("PersistentVolume", "pv2", "", nil))
		h := &BRHandler{DynamicClient: dc, Log: logr.Discard()}

		res, err := h.fetchClusterScopedResources(ctx, "persistentvolumes", BackupSpec{Name: "b"}, apiLists, failed)
		assert.NoError(t, err)
		assert.ElementsMatch(t, []string{"pv1", "pv2"}, resourceNames(res))
	})

	t.Run("label selector is applied to the list", func(t *testing.T) {
		dc := dynamicfake.NewSimpleDynamicClient(backupContentDynScheme(),
			newUnstructuredWithLabels("PersistentVolume", "pv1", "", nil))

		var gotSelector string
		dc.PrependReactor("list", "persistentvolumes", func(action clienttesting.Action) (bool, runtime.Object, error) {
			gotSelector = action.(clienttesting.ListAction).GetListRestrictions().Labels.String()
			return false, nil, nil
		})
		h := &BRHandler{DynamicClient: dc, Log: logr.Discard()}

		spec := BackupSpec{Name: "b", LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "keep"}}}
		_, err := h.fetchClusterScopedResources(ctx, "persistentvolumes", spec, apiLists, failed)
		assert.NoError(t, err)
		assert.Equal(t, "app=keep", gotSelector, "the configured label selector must be passed to the list call")
	})

	t.Run("excluded kind yields no resources", func(t *testing.T) {
		dc := dynamicfake.NewSimpleDynamicClient(backupContentDynScheme(),
			newUnstructuredWithLabels("PersistentVolume", "pv1", "", nil))
		h := &BRHandler{DynamicClient: dc, Log: logr.Discard()}

		spec := BackupSpec{Name: "b", ExcludedClusterScopedResources: []string{"persistentvolumes"}}
		res, err := h.fetchClusterScopedResources(ctx, "persistentvolumes", spec, apiLists, failed)
		assert.NoError(t, err)
		assert.Nil(t, res, "an excluded cluster-scoped kind must contribute no resources")
	})

	t.Run("list error is propagated", func(t *testing.T) {
		dc := dynamicfake.NewSimpleDynamicClient(backupContentDynScheme(),
			newUnstructuredWithLabels("PersistentVolume", "pv1", "", nil))
		dc.PrependReactor("list", "persistentvolumes", func(action clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serrors.NewInternalError(fmt.Errorf("list boom"))
		})
		h := &BRHandler{DynamicClient: dc, Log: logr.Discard()}

		_, err := h.fetchClusterScopedResources(ctx, "persistentvolumes", BackupSpec{Name: "b"}, apiLists, failed)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to list cluster-scoped resource")
	})
}

// TestCleanupBackups verifies that CleanupBackups is a no-op when the local backup
// directory is absent and removes it when present.
func TestCleanupBackups(t *testing.T) {
	ctx := context.Background()

	t.Run("missing backup directory is a no-op", func(t *testing.T) {
		tmp := t.TempDir()
		origHostPath := hostPath
		hostPath = tmp
		t.Cleanup(func() { hostPath = origHostPath })

		h := &BRHandler{Log: logr.Discard()}
		assert.NoError(t, h.CleanupBackups(ctx))
	})

	t.Run("present backup directory is removed", func(t *testing.T) {
		tmp := t.TempDir()
		origHostPath := hostPath
		hostPath = tmp
		t.Cleanup(func() { hostPath = origHostPath })

		backupPath := filepath.Join(tmp, LocalBackupPath)
		require.NoError(t, os.MkdirAll(backupPath, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(backupPath, "checksums.sha256"), []byte("x"), 0o600))

		h := &BRHandler{Log: logr.Discard()}
		assert.NoError(t, h.CleanupBackups(ctx))

		_, err := os.Stat(backupPath)
		assert.True(t, os.IsNotExist(err), "the local backup directory must be removed")
	})
}
