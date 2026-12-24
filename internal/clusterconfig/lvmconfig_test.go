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

package clusterconfig

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/openshift-kni/lifecycle-agent/internal/common"
	"github.com/stretchr/testify/assert"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var (
	lv1 = &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "local.storage.openshift.io/v1",
			"kind":       "LocalVolume",
			"metadata": map[string]any{
				"name":      "lv1",
				"namespace": "openshift-local-storage",
			},
			"spec": map[string]any{
				"storageClassDevices": []any{
					map[string]interface{}{"storageClassName": "local-sc1"},
				},
			},
		},
	}

	lv2 = &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "local.storage.openshift.io/v1",
			"kind":       "LocalVolume",
			"metadata": map[string]any{
				"name":      "lv2",
				"namespace": "openshift-local-storage",
			},
			"spec": map[string]any{
				"storageClassDevices": []any{
					map[string]interface{}{"storageClassName": "local-sc2"},
				},
			},
		},
	}

	sc1 = &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: "local-sc1",
		},
	}

	sc2 = &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: "local-sc2",
		},
	}

	lvCRD = &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: "localvolumes.local.storage.openshift.io",
		},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Kind:     "LocalVolume",
				ListKind: "LocalVolumeList",
			},
		},
	}
)

func init() {
	testscheme.AddKnownTypes(apiextensionsv1.SchemeGroupVersion, &apiextensionsv1.CustomResourceDefinition{})
}

func TestFetchLvmConfig(t *testing.T) {
	testcases := []struct {
		name           string
		objs           []client.Object
		lvmFilesToCopy []string
		validateFunc   func(t *testing.T, lvmConfigDir, manifestsDir string)
	}{
		{
			name:           "success path",
			objs:           []client.Object{lvCRD, lv1, lv2, sc1, sc2},
			lvmFilesToCopy: []string{common.LvmDevicesPath},
			validateFunc: func(t *testing.T, lvmConfigDir, manifestsDir string) {
				// validate lvm devices file
				lvmDevicesPath := filepath.Join(lvmConfigDir, filepath.Base(common.LvmDevicesPath))
				_, err := os.Stat(lvmDevicesPath)
				assert.NoError(t, err)

				// validate lvs
				manifests, err := os.ReadDir(manifestsDir)
				if err != nil {
					t.Errorf("Unexpected err: %v", err)
				}
				assert.Equal(t, 4, len(manifests))
			},
		},
		{
			name:           "lvm devices file does not exist",
			objs:           []client.Object{lvCRD, lv1, sc1},
			lvmFilesToCopy: []string{},
			validateFunc: func(t *testing.T, lvmConfigDir, manifestsDir string) {
				manifests, err := os.ReadDir(manifestsDir)
				if err != nil {
					t.Errorf("Unexpected err: %v", err)
				}
				assert.Equal(t, 2, len(manifests))
			},
		},
		{
			name:           "no localvolumes found",
			objs:           []client.Object{lvCRD},
			lvmFilesToCopy: []string{},
			validateFunc: func(t *testing.T, lvmConfigDir, manifestsDir string) {
				manifests, err := os.ReadDir(manifestsDir)
				if err != nil {
					t.Errorf("Unexpected err: %v", err)
				}
				assert.Equal(t, 0, len(manifests))
			},
		},
		{
			name:           "localvolume CRD doesn't exist",
			objs:           []client.Object{},
			lvmFilesToCopy: []string{},
			validateFunc: func(t *testing.T, lvmConfigDir, manifestsDir string) {
				manifests, err := os.ReadDir(manifestsDir)
				if err != nil {
					t.Errorf("Unexpected err: %v", err)
				}
				assert.Equal(t, 0, len(manifests))
			},
		},
	}

	for _, tc := range testcases {
		tmpDir := t.TempDir()
		lvmConfigDir := filepath.Join(tmpDir, common.OptOpenshift, common.LvmConfigDir)
		manifestsDir := filepath.Join(tmpDir, common.OptOpenshift, common.ClusterConfigDir, ManifestDir)

		t.Run(tc.name, func(t *testing.T) {
			// Create the original files
			hostPath = filepath.Join(tmpDir, "host")
			for _, file := range tc.lvmFilesToCopy {
				lvmFilePath := filepath.Join(hostPath, file)
				if err := os.MkdirAll(filepath.Dir(lvmFilePath), 0o700); err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				file, err := os.Create(lvmFilePath)
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				_ = file.Close()
			}

			if err := os.MkdirAll(manifestsDir, 0o700); err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(tc.objs...).Build()
			ucc := &UpgradeClusterConfigGather{
				Client: c,
				Log:    logr.Discard(),
				Scheme: c.Scheme(),
			}

			err := ucc.FetchLvmConfig(context.Background(), tmpDir)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			tc.validateFunc(t, lvmConfigDir, manifestsDir)
		})
	}
}

func TestValidateLocalVolumeForceWipe(t *testing.T) {
	lvWithForceWipe := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "local.storage.openshift.io/v1",
			"kind":       "LocalVolume",
			"metadata": map[string]any{
				"name":      "lv-wipe",
				"namespace": "openshift-local-storage",
			},
			"spec": map[string]any{
				"storageClassDevices": []any{
					map[string]any{
						"storageClassName":                  "local-sc1",
						"forceWipeDevicesAndDestroyAllData": true,
					},
				},
			},
		},
	}

	lvWithoutForceWipe := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "local.storage.openshift.io/v1",
			"kind":       "LocalVolume",
			"metadata": map[string]any{
				"name":      "lv-safe",
				"namespace": "openshift-local-storage",
			},
			"spec": map[string]any{
				"storageClassDevices": []any{
					map[string]any{
						"storageClassName":                  "local-sc1",
						"forceWipeDevicesAndDestroyAllData": false,
					},
				},
			},
		},
	}

	lvWithForceWipeOmitted := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "local.storage.openshift.io/v1",
			"kind":       "LocalVolume",
			"metadata": map[string]any{
				"name":      "lv-omitted",
				"namespace": "openshift-local-storage",
			},
			"spec": map[string]any{
				"storageClassDevices": []any{
					map[string]any{
						"storageClassName": "local-sc1",
					},
				},
			},
		},
	}

	lvWithMixedStorageClassDevices := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "local.storage.openshift.io/v1",
			"kind":       "LocalVolume",
			"metadata": map[string]any{
				"name":      "lv-mixed-sc",
				"namespace": "openshift-local-storage",
			},
			"spec": map[string]any{
				"storageClassDevices": []any{
					map[string]any{
						"storageClassName":                  "local-sc-safe",
						"forceWipeDevicesAndDestroyAllData": false,
					},
					map[string]any{
						"storageClassName":                  "local-sc-wipe",
						"forceWipeDevicesAndDestroyAllData": true,
					},
				},
			},
		},
	}

	lvWithForceWipe2 := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "local.storage.openshift.io/v1",
			"kind":       "LocalVolume",
			"metadata": map[string]any{
				"name":      "lv-wipe-2",
				"namespace": "openshift-local-storage",
			},
			"spec": map[string]any{
				"storageClassDevices": []any{
					map[string]any{
						"storageClassName":                  "local-sc2",
						"forceWipeDevicesAndDestroyAllData": true,
					},
				},
			},
		},
	}

	testcases := []struct {
		name          string
		objs          []client.Object
		wantErr       bool
		wantOffenders []string
		errMsgs       []string
	}{
		{
			name:          "forceWipeDevicesAndDestroyAllData is true",
			objs:          []client.Object{lvCRD, lvWithForceWipe},
			wantErr:       true,
			wantOffenders: []string{"openshift-local-storage/lv-wipe"},
			errMsgs:       []string{"forceWipeDevicesAndDestroyAllData: true", "openshift-local-storage/lv-wipe"},
		},
		{
			name:    "forceWipeDevicesAndDestroyAllData is false",
			objs:    []client.Object{lvCRD, lvWithoutForceWipe},
			wantErr: false,
		},
		{
			name:    "forceWipeDevicesAndDestroyAllData is omitted",
			objs:    []client.Object{lvCRD, lvWithForceWipeOmitted},
			wantErr: false,
		},
		{
			name:    "no LocalVolume CRD (LSO not installed)",
			objs:    []client.Object{},
			wantErr: false,
		},
		{
			name:    "no LocalVolume CRs exist",
			objs:    []client.Object{lvCRD},
			wantErr: false,
		},
		{
			name:          "multiple LocalVolumes with mixed settings",
			objs:          []client.Object{lvCRD, lvWithoutForceWipe, lvWithForceWipe},
			wantErr:       true,
			wantOffenders: []string{"openshift-local-storage/lv-wipe"},
			errMsgs:       []string{"forceWipeDevicesAndDestroyAllData: true", "openshift-local-storage/lv-wipe"},
		},
		{
			name:          "multiple LocalVolumes with forceWipe accumulates all offenders",
			objs:          []client.Object{lvCRD, lvWithForceWipe, lvWithoutForceWipe, lvWithForceWipe2},
			wantErr:       true,
			wantOffenders: []string{"openshift-local-storage/lv-wipe", "openshift-local-storage/lv-wipe-2"},
			errMsgs:       []string{"forceWipeDevicesAndDestroyAllData: true", "openshift-local-storage/lv-wipe", "openshift-local-storage/lv-wipe-2"},
		},
		{
			name:          "single LocalVolume with mixed storageClassDevices entries",
			objs:          []client.Object{lvCRD, lvWithMixedStorageClassDevices},
			wantErr:       true,
			wantOffenders: []string{"openshift-local-storage/lv-mixed-sc"},
			errMsgs:       []string{"forceWipeDevicesAndDestroyAllData: true", "openshift-local-storage/lv-mixed-sc"},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(tc.objs...).Build()

			err := ValidateLocalVolumeForceWipe(context.Background(), c, logr.Discard())
			if tc.wantErr {
				assert.Error(t, err)
				for _, msg := range tc.errMsgs {
					assert.Contains(t, err.Error(), msg)
				}
				// Verify the error is a ForceWipeValidationError with the expected offenders
				var forceWipeErr *ForceWipeValidationError
				if assert.True(t, errors.As(err, &forceWipeErr), "expected ForceWipeValidationError") {
					assert.ElementsMatch(t, tc.wantOffenders, forceWipeErr.Offenders)
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateLocalVolumeForceWipe_TransientErrors(t *testing.T) {
	t.Run("non-NotFound CRD Get error is not misclassified as ForceWipeValidationError", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(lvCRD).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
					return fmt.Errorf("apiserver unavailable")
				},
			}).Build()

		err := ValidateLocalVolumeForceWipe(context.Background(), c, logr.Discard())
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "failed to get LocalVolume CRD")
			var forceWipeErr *ForceWipeValidationError
			assert.False(t, errors.As(err, &forceWipeErr),
				"transient CRD Get error must not be classified as ForceWipeValidationError")
		}
	})

	t.Run("LocalVolume List error is not misclassified as ForceWipeValidationError", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(lvCRD).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
					return fmt.Errorf("apiserver unavailable")
				},
			}).Build()

		err := ValidateLocalVolumeForceWipe(context.Background(), c, logr.Discard())
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "failed to list LocalVolumes")
			var forceWipeErr *ForceWipeValidationError
			assert.False(t, errors.As(err, &forceWipeErr),
				"transient List error must not be classified as ForceWipeValidationError")
		}
	})
}

func TestFetchLvmConfig_FetchLocalVolumesErrorWrapping(t *testing.T) {
	tmpDir := t.TempDir()
	hostPath = filepath.Join(tmpDir, "host")

	// Register the CRD and a LocalVolume so fetchLocalVolumes reaches the
	// MarshalToFile call, then sabotage the manifestsDir so writing fails.
	c := fake.NewClientBuilder().WithScheme(testscheme).WithObjects(lvCRD, lv1, sc1).Build()
	ucc := &UpgradeClusterConfigGather{
		Client: c,
		Log:    logr.Discard(),
		Scheme: c.Scheme(),
	}

	// Create manifestsDir as a FILE instead of a directory so that
	// MarshalToFile will fail when trying to write the LocalVolume JSON.
	manifestsDir := filepath.Join(tmpDir, common.OptOpenshift, common.ClusterConfigDir, ManifestDir)
	parentDir := filepath.Dir(manifestsDir)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	f, err := os.Create(manifestsDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	f.Close()

	err = ucc.FetchLvmConfig(context.Background(), tmpDir)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "failed to fetch local volumes:")
	}
}
