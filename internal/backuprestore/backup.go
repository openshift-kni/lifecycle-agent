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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// reclaimPolicyUpdatedValue is the value of updatedReclaimPolicyAnnotation set on a PV
// whose reclaim policy LCA changed to Retain during pre-pivot, so the Idle (or recovery)
// cleanup can revert exactly those PVs.
const reclaimPolicyUpdatedValue = "true"

// +kubebuilder:rbac:groups=core,resources=persistentvolumes,verbs=get;list;watch;update

// PatchPVsReclaimPolicy - when LVMS is configured, we need to patch PVs with Retain as
// the persistentVolumeReclaimPolicy to prevent data loss during upgrade.
//
// Each PV update is hardened against short-lived failures (see updatePVReclaimPolicyWithRetry):
// an update conflict is retried after re-reading the PV, and a transient API failure is
// retried with a bounded backoff. Only a failure that persists after both retry layers is
// terminal. This runs at Upgrade pre-pivot where every error aborts the upgrade, so a single
// conflict, timeout, or throttle must not fail an otherwise recoverable patch.
//
// If the patch fails after some PVs were already changed to Retain, those PVs would
// otherwise stay Retain until Idle cleanup; this attempts to restore their previous
// reclaim policy (bounded, in-operation recovery) before returning the terminal failure. A
// cleanup failure is surfaced alongside — never replacing — the original patch failure.
func (h *BRHandler) PatchPVsReclaimPolicy(ctx context.Context) error {
	pvList := &corev1.PersistentVolumeList{}
	if err := h.List(ctx, pvList); err != nil {
		return fmt.Errorf("failed to list PersistentVolumes: %w", err)
	}

	if len(pvList.Items) == 0 {
		h.Log.Info("No PersistentVolumes found in the cluster, skipping.")
		return nil
	}

	var patched []string
	for i := range pvList.Items {
		pv := &pvList.Items[i]
		pvAnnotations := pv.GetAnnotations()
		if pvAnnotations == nil {
			continue
		}
		hasLvmsAnnotation := pvAnnotations[topolvmAnnotation] == topolvmValue
		if !hasLvmsAnnotation || pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
			continue
		}

		h.Log.Info("Patching persistentVolumeReclaimPolicy to Retain", "pv-name", pv.Name)
		err := h.updatePVReclaimPolicyWithRetry(ctx, pv.Name, func(p *corev1.PersistentVolume) {
			p.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
			if p.Annotations == nil {
				p.Annotations = map[string]string{}
			}
			p.Annotations[updatedReclaimPolicyAnnotation] = reclaimPolicyUpdatedValue
		})
		if err != nil {
			patchErr := fmt.Errorf("failed to update PersistentVolume %s: %w", pv.Name, err)
			if len(patched) == 0 {
				return patchErr
			}
			// Some PVs were already patched to Retain before this failure. Attempt to
			// restore their previous reclaim policy so a PVC deleted before Idle cleanup is
			// not retained instead of deleted. RestorePVsReclaimPolicy reverts exactly the
			// PVs carrying updatedReclaimPolicyAnnotation, i.e. the ones patched above (the
			// PV whose update just failed did not persist the annotation).
			h.Log.Info("Patch failed after PVs were already changed; attempting to restore their reclaim policy",
				"patched", patched, "error", patchErr.Error())
			if restoreErr := h.RestorePVsReclaimPolicy(ctx); restoreErr != nil {
				return fmt.Errorf("%w; additionally failed to restore reclaim policies of already-patched PVs: %w", patchErr, restoreErr)
			}
			return patchErr
		}
		patched = append(patched, pv.Name)
	}

	return nil
}

// RestorePVsReclaimPolicy restores the persistentVolumeReclaimPolicy field back to its original value,
// in PVs created by LVMS (this field was updated during pre-pivot by LCA).
//
// Each PV update is hardened the same way as PatchPVsReclaimPolicy
// (updatePVReclaimPolicyWithRetry): conflicts are retried after re-reading the PV and
// transient API failures are retried with a bounded backoff, so the recovery path and the
// Idle-cleanup path are equally resilient to short-lived failures.
func (h *BRHandler) RestorePVsReclaimPolicy(ctx context.Context) error {
	pvList := &corev1.PersistentVolumeList{}
	if err := h.List(ctx, pvList); err != nil {
		return fmt.Errorf("failed to list PersistentVolumes: %w", err)
	}

	if len(pvList.Items) == 0 {
		h.Log.Info("No PersistentVolumes found in the cluster, skipping.")
		return nil
	}

	for i := range pvList.Items {
		pv := &pvList.Items[i]
		pvAnnotations := pv.GetAnnotations()
		if pvAnnotations == nil || pvAnnotations[updatedReclaimPolicyAnnotation] != reclaimPolicyUpdatedValue {
			continue
		}

		h.Log.Info("Restoring back the persistentVolumeReclaimPolicy to Delete", "pv-name", pv.Name)
		if err := h.updatePVReclaimPolicyWithRetry(ctx, pv.Name, func(p *corev1.PersistentVolume) {
			p.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
			delete(p.Annotations, updatedReclaimPolicyAnnotation)
		}); err != nil {
			return fmt.Errorf("failed to update PersistentVolume %s: %w", pv.Name, err)
		}
	}

	return nil
}

// updatePVReclaimPolicyWithRetry updates a single PersistentVolume, applying mutate to the
// latest version of the object before each write. It combines two retry layers so a single
// short-lived failure does not fail the Upgrade:
//   - retry.RetryOnConflict re-reads the PV and re-applies mutate when the Update returns a
//     409 Conflict (another writer changed the PV between the read and the write);
//   - retryWithBackoff re-runs the whole update with a bounded backoff for transient API
//     errors (server timeout, throttling, service unavailable), matching the transient-error
//     handling used elsewhere on the backup/restore paths.
//
// The PV is always re-read from the API server (never taken from a stale list) so the write
// carries the latest resourceVersion and does not clobber a concurrent change. Only a
// failure that persists after both layers is returned.
func (h *BRHandler) updatePVReclaimPolicyWithRetry(ctx context.Context, name string, mutate func(pv *corev1.PersistentVolume)) error {
	return retryWithBackoff(ctx, func() error {
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			pv := &corev1.PersistentVolume{}
			if err := h.Get(ctx, client.ObjectKey{Name: name}, pv); err != nil {
				return err //nolint:wrapcheck
			}
			mutate(pv)
			return h.Update(ctx, pv) //nolint:wrapcheck
		})
	})
}
