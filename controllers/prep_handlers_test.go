package controllers

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	ibuv1 "github.com/openshift-kni/lifecycle-agent/api/imagebasedupgrade/v1"
	"github.com/openshift-kni/lifecycle-agent/controllers/utils"
	"github.com/openshift-kni/lifecycle-agent/internal/backuprestore"
	mock_backuprestore "github.com/openshift-kni/lifecycle-agent/internal/backuprestore/mocks"
	configv1 "github.com/openshift/api/config/v1"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestImageBasedUpgradeReconciler_validateSeedOcpVersion(t *testing.T) {
	// fake client setup
	s := scheme.Scheme
	s.AddKnownTypes(configv1.GroupVersion, &configv1.ClusterVersion{})
	version := &configv1.ClusterVersion{
		ObjectMeta: metav1.ObjectMeta{
			Name: "version",
		},
		Status: configv1.ClusterVersionStatus{
			Desired: configv1.Release{
				Version: "4.14.8",
			},
		},
	}

	type args struct {
		seedOcpVersion string
	}
	tests := []struct {
		name       string
		args       args
		wantErr    assert.ErrorAssertionFunc
		wantErrMsg string
	}{
		{
			name:    "when seed OCP is greater than target cluster",
			args:    args{seedOcpVersion: "4.14.9"},
			wantErr: assert.NoError,
		},
		{
			name:       "when seed OCP is equal to target cluster, version also contains metadata",
			args:       args{seedOcpVersion: "4.14.8+metadata"},
			wantErr:    assert.Error,
			wantErrMsg: "seed OCP version (4.14.8+metadata) must be higher than current OCP version (4.14.8)",
		},
		{
			name:       "when seed OCP is less to target cluster, version is also pre release",
			args:       args{seedOcpVersion: "4.14.7-rc.1"},
			wantErr:    assert.Error,
			wantErrMsg: "seed OCP version (4.14.7-rc.1) must be higher than current OCP version (4.14.8)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(version).Build()
			r := &ImageBasedUpgradeReconciler{
				Client:          client,
				NoncachedClient: client,
				Log:             logr.Logger{},
			}

			err := r.validateSeedOcpVersion(tt.args.seedOcpVersion)
			tt.wantErr(t, err, fmt.Sprintf("validateSeedOcpVersion(%v)", tt.args.seedOcpVersion))
			if err != nil {
				assert.Equal(t, tt.wantErrMsg, err.Error())
			}
		})
	}
}

// newBackupContentValidateReconciler builds a reconciler whose client knows the
// cluster version (so validateSeedOcpVersion passes) and the IBU (so the warning
// annotation patch can be applied), wired to a mock BackuperRestorer.
func newBackupContentValidateReconciler(t *testing.T, ibu *ibuv1.ImageBasedUpgrade, mockBR *mock_backuprestore.MockBackuperRestorer) *ImageBasedUpgradeReconciler {
	s := scheme.Scheme
	assert.NoError(t, configv1.AddToScheme(s))
	assert.NoError(t, ibuv1.AddToScheme(s))
	version := &configv1.ClusterVersion{
		ObjectMeta: metav1.ObjectMeta{Name: "version"},
		Status:     configv1.ClusterVersionStatus{Desired: configv1.Release{Version: "4.14.8"}},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(version, ibu).Build()
	return &ImageBasedUpgradeReconciler{
		Client:          c,
		NoncachedClient: c,
		Log:             logr.Discard(),
		BackupRestore:   mockBR,
	}
}

func newBackupContentIBU() *ibuv1.ImageBasedUpgrade {
	return &ibuv1.ImageBasedUpgrade{
		ObjectMeta: metav1.ObjectMeta{Name: "upgrade"},
		Spec: ibuv1.ImageBasedUpgradeSpec{
			SeedImageRef:  ibuv1.SeedImageRef{Version: "4.14.9"},
			BackupContent: []ibuv1.BackupContentRef{{Name: "bc1"}},
		},
	}
}

// TestValidateIBUSpecBackupContentFindingRequeues verifies a BackupContent validation
// finding is non-terminal at Prep: it is wrapped as retryable so Prep requeues instead
// of failing (BackupContent is re-validated terminally at Upgrade pre-pivot).
func TestValidateIBUSpecBackupContentFindingRequeues(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockBR := mock_backuprestore.NewMockBackuperRestorer(ctrl)
	ibu := newBackupContentIBU()
	r := newBackupContentValidateReconciler(t, ibu, mockBR)

	mockBR.EXPECT().
		ValidateBackupContent(gomock.Any(), ibu.Spec.BackupContent).
		Return(fmt.Errorf("backup content validation failed: widgets not found"))

	err := r.validateIBUSpec(context.Background(), ibu)
	assert.Error(t, err)
	var retryable *retryableValidationError
	assert.True(t, errors.As(err, &retryable), "a BackupContent finding must requeue Prep, not fail terminally")
}

// newOadpContentIBU builds an IBU configured with the deprecated spec.oadpContent source.
func newOadpContentIBU() *ibuv1.ImageBasedUpgrade {
	return &ibuv1.ImageBasedUpgrade{
		ObjectMeta: metav1.ObjectMeta{Name: "upgrade"},
		Spec: ibuv1.ImageBasedUpgradeSpec{
			SeedImageRef: ibuv1.SeedImageRef{Version: "4.14.9"},
			//nolint:staticcheck // SA1019: OADPContent is deprecated but still honoured for backward compatibility
			OADPContent: []ibuv1.ConfigMapRef{{Name: "backup-cm", Namespace: "openshift-adp"}},
		},
	}
}

// TestValidateIBUSpecOadpContentFindingRequeues verifies that a deprecated-oadpContent
// validation finding is non-terminal at Prep (parity with BackupContent): it is wrapped as
// retryable so Prep requeues instead of failing, since oadpContent is re-validated
// terminally at Upgrade pre-pivot.
func TestValidateIBUSpecOadpContentFindingRequeues(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockBR := mock_backuprestore.NewMockBackuperRestorer(ctrl)
	ibu := newOadpContentIBU()
	r := newBackupContentValidateReconciler(t, ibu, mockBR)

	mockBR.EXPECT().
		//nolint:staticcheck // SA1019: OADPContent is deprecated but still honoured for backward compatibility
		ValidateBackupConfigmaps(gomock.Any(), ibu.Spec.OADPContent).
		Return(fmt.Errorf("oadpContent validation failed: declared namespace \"missing-ns\" does not exist"))

	err := r.validateIBUSpec(context.Background(), ibu)
	assert.Error(t, err)
	var retryable *retryableValidationError
	assert.True(t, errors.As(err, &retryable), "an oadpContent finding must requeue Prep, not fail terminally")
}

// TestValidateIBUSpecBackupContentValid verifies a valid BackupContent completes Prep
// without failing and without annotating the IBU.
func TestValidateIBUSpecBackupContentValid(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockBR := mock_backuprestore.NewMockBackuperRestorer(ctrl)
	ibu := newBackupContentIBU()
	r := newBackupContentValidateReconciler(t, ibu, mockBR)

	mockBR.EXPECT().
		ValidateBackupContent(gomock.Any(), ibu.Spec.BackupContent).
		Return(nil)

	err := r.validateIBUSpec(context.Background(), ibu)
	assert.NoError(t, err)
	assert.Empty(t, ibu.GetAnnotations(),
		"a valid BackupContent must not persist any IBU annotation")
}

// TestValidateIBUSpecBackupContentTransient verifies a transient failure is wrapped
// as retryable so Prep requeues instead of failing terminally.
func TestValidateIBUSpecBackupContentTransient(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockBR := mock_backuprestore.NewMockBackuperRestorer(ctrl)
	ibu := newBackupContentIBU()
	r := newBackupContentValidateReconciler(t, ibu, mockBR)

	mockBR.EXPECT().
		ValidateBackupContent(gomock.Any(), ibu.Spec.BackupContent).
		Return(fmt.Errorf("the server could not be reached"))

	err := r.validateIBUSpec(context.Background(), ibu)
	assert.Error(t, err)
	assert.False(t, backuprestore.IsBRFailedValidationError(err))
	var retryable *retryableValidationError
	assert.True(t, errors.As(err, &retryable), "a transient failure must be retryable")
}

// TestHandleValidateIBUSpecErrorRetryable verifies how a retryable BackupContent
// validation error is turned into a Prep result: Prep stays in progress (it is NOT
// marked failed), the in-progress condition carries the expected message, and the
// reconcile requeues on the fixed health-check interval with a nil error (so an admin's
// fix is noticed promptly instead of waiting on controller-runtime's growing backoff).
func TestHandleValidateIBUSpecErrorRetryable(t *testing.T) {
	ibu := newBackupContentIBU()
	r := &ImageBasedUpgradeReconciler{Log: logr.Discard()}

	valErr := &retryableValidationError{err: fmt.Errorf("error validating backup content: widgets not found")}
	res, err := r.handleValidateIBUSpecError(valErr, ibu)

	assert.NoError(t, err, "a retryable validation error must not surface an error (no error backoff)")
	assert.Equal(t, requeueWithHealthCheckInterval(), res, "Prep must requeue on the fixed health-check interval")

	// Prep is in progress with the expected message.
	inProgress := meta.FindStatusCondition(ibu.Status.Conditions, string(utils.ConditionTypes.PrepInProgress))
	if assert.NotNil(t, inProgress, "PrepInProgress condition must be set") {
		assert.Equal(t, metav1.ConditionTrue, inProgress.Status)
		assert.Equal(t, string(utils.ConditionReasons.InProgress), inProgress.Reason)
		assert.Equal(t, "Validating IBU spec, will retry: error validating backup content: widgets not found", inProgress.Message)
	}

	// Prep must NOT be marked failed.
	completed := meta.FindStatusCondition(ibu.Status.Conditions, string(utils.ConditionTypes.PrepCompleted))
	assert.Nil(t, completed, "a retryable validation error must not fail Prep")
}

// TestHandleValidateIBUSpecErrorTerminal verifies that a non-retryable validation error
// fails Prep terminally (no requeue) and records the expected failure message.
func TestHandleValidateIBUSpecErrorTerminal(t *testing.T) {
	ibu := newBackupContentIBU()
	r := &ImageBasedUpgradeReconciler{Log: logr.Discard()}

	res, err := r.handleValidateIBUSpecError(fmt.Errorf("failed to validate seed image OCP version: too low"), ibu)

	assert.NoError(t, err)
	assert.Equal(t, doNotRequeue(), res, "a terminal validation error must not requeue")

	// Prep is marked failed.
	completed := meta.FindStatusCondition(ibu.Status.Conditions, string(utils.ConditionTypes.PrepCompleted))
	if assert.NotNil(t, completed, "a non-retryable validation error must fail Prep") {
		assert.Equal(t, metav1.ConditionFalse, completed.Status)
		assert.Equal(t, string(utils.ConditionReasons.Failed), completed.Reason)
	}
	inProgress := meta.FindStatusCondition(ibu.Status.Conditions, string(utils.ConditionTypes.PrepInProgress))
	if assert.NotNil(t, inProgress) {
		assert.Equal(t, metav1.ConditionFalse, inProgress.Status)
		assert.Equal(t, "failed to validate IBU spec: failed to validate seed image OCP version: too low", inProgress.Message)
	}
}

// TestValidateIBUSpecNoBackupSource verifies that with neither backup source
// configured, no BackupContent validation runs and Prep validation passes.
func TestValidateIBUSpecNoBackupSource(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockBR := mock_backuprestore.NewMockBackuperRestorer(ctrl) // no calls expected
	ibu := &ibuv1.ImageBasedUpgrade{
		ObjectMeta: metav1.ObjectMeta{Name: "upgrade"},
		Spec:       ibuv1.ImageBasedUpgradeSpec{SeedImageRef: ibuv1.SeedImageRef{Version: "4.14.9"}},
	}
	r := newBackupContentValidateReconciler(t, ibu, mockBR)

	err := r.validateIBUSpec(context.Background(), ibu)
	assert.NoError(t, err)
}

// TestPrepSuccessMessage verifies the PrepCompleted message names the validated
// BackupContent CRs and reports when no backup is configured.
func TestPrepSuccessMessage(t *testing.T) {
	assert.NoError(t, ibuv1.AddToScheme(scheme.Scheme))

	t.Run("names validated BackupContent", func(t *testing.T) {
		ibu := newBackupContentIBU()
		_, err := prepSuccessDoNotRequeue(logr.Discard(), ibu)
		assert.NoError(t, err)
		msg := prepCompletedMessage(t, ibu)
		assert.Contains(t, msg, "validated BackupContent: bc1")
	})

	t.Run("names validated oadpContent", func(t *testing.T) {
		ibu := newOadpContentIBU()
		_, err := prepSuccessDoNotRequeue(logr.Discard(), ibu)
		assert.NoError(t, err)
		msg := prepCompletedMessage(t, ibu)
		assert.Contains(t, msg, "validated oadpContent: backup-cm")
	})

	t.Run("no application backup configured", func(t *testing.T) {
		ibu := &ibuv1.ImageBasedUpgrade{ObjectMeta: metav1.ObjectMeta{Name: "upgrade"}}
		_, err := prepSuccessDoNotRequeue(logr.Discard(), ibu)
		assert.NoError(t, err)
		msg := prepCompletedMessage(t, ibu)
		assert.Contains(t, msg, "no application backup configured")
	})
}

// prepCompletedMessage returns the message of the PrepCompleted condition.
func prepCompletedMessage(t *testing.T, ibu *ibuv1.ImageBasedUpgrade) string {
	t.Helper()
	for _, c := range ibu.Status.Conditions {
		if c.Type == "PrepCompleted" {
			return c.Message
		}
	}
	return ""
}
