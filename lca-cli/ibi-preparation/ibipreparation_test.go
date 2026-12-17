package ibi_preparation

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	preinstallUtils "github.com/rh-ecosystem-edge/preinstall-utils/pkg"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/openshift-kni/lifecycle-agent/api/ibiconfig"
	"github.com/openshift-kni/lifecycle-agent/internal/common"
	"github.com/openshift-kni/lifecycle-agent/internal/ostreeclient"
	"github.com/openshift-kni/lifecycle-agent/lca-cli/ops"
)

func TestDiskPreparation(t *testing.T) {
	installationDisk := "/dev/sda"
	extraPartitionLabel := "label"
	extraPartitionStart := "-40"
	extraPartitionNumber := uint(5)

	testcases := []struct {
		name                string
		partitionError      bool
		setupFolderError    bool
		UseContainersFolder bool
		skipDiskCleanup     bool
		failCleanupDisk     bool
		CoreosInstallerArgs []string
	}{
		{
			name:                "PrepareDisk with external partition - happy flow",
			partitionError:      false,
			setupFolderError:    false,
			UseContainersFolder: false,
			skipDiskCleanup:     false,
			failCleanupDisk:     false,
		},
		{
			name:                "cleanup disk fails though installation continues",
			partitionError:      false,
			setupFolderError:    false,
			UseContainersFolder: false,
			skipDiskCleanup:     false,
			failCleanupDisk:     true,
		},
		{
			name:                "fail to create external partition",
			partitionError:      true,
			setupFolderError:    false,
			UseContainersFolder: false,
			skipDiskCleanup:     false,
			failCleanupDisk:     false,
		},
		{
			name:                "PrepareDisk without external partition - happy flow",
			partitionError:      false,
			setupFolderError:    false,
			UseContainersFolder: true,
			skipDiskCleanup:     false,
			failCleanupDisk:     false,
		},
		{
			name:                "PrepareDisk setup folder - fail",
			partitionError:      false,
			setupFolderError:    true,
			UseContainersFolder: true,
			skipDiskCleanup:     false,
			failCleanupDisk:     false,
		},
		{
			name:                "PrepareDisk with coreos installer params provided - happy flow",
			partitionError:      false,
			setupFolderError:    false,
			UseContainersFolder: false,
			skipDiskCleanup:     false,
			failCleanupDisk:     false,
			CoreosInstallerArgs: []string{"--save-partindex=5"},
		},
	}

	for _, tc := range testcases {
		ctrl := gomock.NewController(t)
		mockOps := ops.NewMockOps(ctrl)
		cleanupMock := preinstallUtils.NewMockCleanupDevice(ctrl)
		t.Run(tc.name, func(t *testing.T) {
			log := &logrus.Logger{}
			ibiCobfig := &ibiconfig.IBIPrepareConfig{
				InstallationDisk:     installationDisk,
				ExtraPartitionLabel:  extraPartitionLabel,
				ExtraPartitionStart:  extraPartitionStart,
				ExtraPartitionNumber: extraPartitionNumber,
				UseContainersFolder:  tc.UseContainersFolder,
				SkipDiskCleanup:      tc.skipDiskCleanup,
				CoreosInstallerArgs:  tc.CoreosInstallerArgs,
			}
			ibi := NewIBIPrepare(log, mockOps, nil, nil, cleanupMock,
				ibiCobfig)

			if !tc.skipDiskCleanup {
				if tc.failCleanupDisk {
					cleanupMock.EXPECT().CleanupInstallDevice(installationDisk).Return(fmt.Errorf("dummy"))
				} else {
					cleanupMock.EXPECT().CleanupInstallDevice(installationDisk).Return(nil)
				}
			}
			args := append([]string{"install", "/dev/sda"}, tc.CoreosInstallerArgs...)
			mockOps.EXPECT().RunInHostNamespace("coreos-installer", args).Return("", nil).Times(1)

			if !tc.UseContainersFolder {
				if !tc.partitionError {
					mockOps.EXPECT().CreateExtraPartition(installationDisk, extraPartitionLabel,
						extraPartitionStart, extraPartitionNumber).Return(nil).Times(1)
				} else {
					mockOps.EXPECT().CreateExtraPartition(installationDisk, extraPartitionLabel,
						extraPartitionStart, extraPartitionNumber).Return(fmt.Errorf("dummy")).Times(1)
				}

				mockOps.EXPECT().SetupContainersFolderCommands().Return(nil).Times(0)
			} else {
				mockOps.EXPECT().CreateExtraPartition(gomock.Any(), gomock.Any(),
					gomock.Any(), gomock.Any()).Return(nil).Times(0)
				if !tc.setupFolderError {
					mockOps.EXPECT().SetupContainersFolderCommands().Return(nil).Times(1)
				} else {
					mockOps.EXPECT().SetupContainersFolderCommands().Return(fmt.Errorf("dummy")).Times(1)
				}
			}

			err := ibi.diskPreparation()
			assert.Equal(t, err != nil, tc.partitionError || tc.setupFolderError)
		})
	}
}

func TestPostDeployment(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockOps := ops.NewMockOps(ctrl)
	log := &logrus.Logger{}
	ibiConfig := &ibiconfig.IBIPrepareConfig{}
	ibi := NewIBIPrepare(log, mockOps, nil, nil, nil, ibiConfig)

	// Test case when the post deployment script does not exist
	tmpDir := t.TempDir()
	postSH := path.Join(tmpDir, "post.sh")
	mockOps.EXPECT().RunBashInHostNamespace(gomock.Any()).Return("", nil).Times(0)
	err := ibi.postDeployment(postSH)
	assert.Nil(t, err)

	file, err := os.Create(postSH)
	assert.Nil(t, err)
	defer func() { _ = file.Close() }()
	// Test case when the post deployment script exists and executes without error
	mockOps.EXPECT().RunBashInHostNamespace(postSH).Return("", nil).Times(1)
	err = ibi.postDeployment(postSH)
	assert.Nil(t, err)

	// Test case when the post deployment script exists but fails to execute
	mockOps.EXPECT().RunBashInHostNamespace(postSH).Return("", fmt.Errorf("dummy")).Times(1)
	err = ibi.postDeployment(postSH)
	assert.NotNil(t, err)
}

func TestCleanupRhcosSysroot(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockOps := ops.NewMockOps(ctrl)
	ostreeClientMock := ostreeclient.NewMockIClient(ctrl)
	log := &logrus.Logger{}
	ibiConfig := &ibiconfig.IBIPrepareConfig{}
	ibi := NewIBIPrepare(log, mockOps, nil, ostreeClientMock, nil, ibiConfig)
	tmpDir := t.TempDir()
	common.OstreeDeployPathPrefix = tmpDir

	// Test case when rhcosOstreePath doesn't exists, we still should succeed
	ostreeClientMock.EXPECT().Undeploy(rhcosOstreeIndex).Return(nil).Times(1)
	mockOps.EXPECT().RunBashInHostNamespace(gomock.Any(), gomock.Any(), gomock.Any()).Return("", nil).Times(0)
	err := ibi.cleanupRhcosSysroot()
	assert.Nil(t, err)

	// failed to undeploy
	ostreeClientMock.EXPECT().Undeploy(rhcosOstreeIndex).Return(fmt.Errorf("dummy")).Times(1)
	err = ibi.cleanupRhcosSysroot()
	assert.NotNil(t, err)

	// Happy flow
	if err := os.MkdirAll(filepath.Join(tmpDir, rhcosOstreePath), 0o700); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	ostreeClientMock.EXPECT().Undeploy(rhcosOstreeIndex).Return(nil).Times(1)
	mockOps.EXPECT().RunBashInHostNamespace("rm", "-rf", filepath.Join(tmpDir, rhcosOstreePath)).Return("", nil).Times(1)
	err = ibi.cleanupRhcosSysroot()
	assert.Nil(t, err)

	// Failed to remove folder
	ostreeClientMock.EXPECT().Undeploy(rhcosOstreeIndex).Return(nil).Times(1)
	mockOps.EXPECT().RunBashInHostNamespace("rm", "-rf", filepath.Join(tmpDir, rhcosOstreePath)).Return("", fmt.Errorf("dummy")).Times(1)
	err = ibi.cleanupRhcosSysroot()
	assert.NotNil(t, err)
}

func TestCleanupRhcosSysrootBootEntries(t *testing.T) {
	const bootCsum = "a5a2249251aaf43ab60eb7c86436474d574c42b84971780a14699ab77ed5c36a"
	otherBootCsum := strings.Repeat("b", 64)
	rhcosBootDir := "rhcos-" + bootCsum
	seedBootDir := "rhcos_5.1.0_ec.3-" + bootCsum

	testcases := []struct {
		name string
		// dirs and files are created under <prefix>/boot/ostree; nil dirs means boot/ostree itself is missing
		dirs    []string
		files   []string
		removed []string
		rmError bool
		// rhcosSysroot creates <prefix>/ostree/deploy/rhcos, which must be removed as well
		rhcosSysroot bool
	}{
		{
			name:         "rhcos boot dir with the same checksum as the seed is removed, seed boot dir is kept",
			dirs:         []string{rhcosBootDir, seedBootDir},
			removed:      []string{rhcosBootDir},
			rhcosSysroot: true,
		},
		{
			name: "rhcos boot dir already removed by ostree, nothing to remove",
			dirs: []string{seedBootDir},
		},
		{
			name: "only names of stateroot rhcos followed by a boot checksum are removed",
			dirs: []string{
				rhcosBootDir,
				"rhcos-" + otherBootCsum,
				seedBootDir,
				"rhcos_192-168-128-80-" + bootCsum,
				"rhcos-" + bootCsum[:63],
				"rhcos-" + bootCsum + "0",
				"rhcos-" + strings.ToUpper(bootCsum),
				"fedora-" + bootCsum,
			},
			removed: []string{rhcosBootDir, "rhcos-" + otherBootCsum},
		},
		{
			name:  "a file is not removed",
			dirs:  []string{seedBootDir},
			files: []string{rhcosBootDir},
		},
		{
			name: "boot/ostree is missing, we still should succeed",
		},
		{
			name:    "failed to remove rhcos boot dir",
			dirs:    []string{rhcosBootDir, seedBootDir},
			removed: []string{rhcosBootDir},
			rmError: true,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockOps := ops.NewMockOps(ctrl)
			ostreeClientMock := ostreeclient.NewMockIClient(ctrl)
			ibi := NewIBIPrepare(&logrus.Logger{}, mockOps, nil, ostreeClientMock, nil, &ibiconfig.IBIPrepareConfig{})
			tmpDir := t.TempDir()
			origPrefix := common.OstreeDeployPathPrefix
			t.Cleanup(func() { common.OstreeDeployPathPrefix = origPrefix })
			common.OstreeDeployPathPrefix = tmpDir

			bootOstreeDir := filepath.Join(tmpDir, bootOstreePath)
			for _, dir := range tc.dirs {
				assert.NoError(t, os.MkdirAll(filepath.Join(bootOstreeDir, dir), 0o700))
			}
			for _, file := range tc.files {
				assert.NoError(t, os.WriteFile(filepath.Join(bootOstreeDir, file), nil, 0o600))
			}

			// The mock controller is strict: removing anything not listed in tc.removed fails the test.
			var rmErr error
			if tc.rmError {
				rmErr = fmt.Errorf("dummy")
			}
			ostreeClientMock.EXPECT().Undeploy(rhcosOstreeIndex).Return(nil).Times(1)
			for _, dir := range tc.removed {
				mockOps.EXPECT().RunBashInHostNamespace("rm", "-rf", filepath.Join(bootOstreeDir, dir)).Return("", rmErr).Times(1)
			}
			if tc.rhcosSysroot {
				assert.NoError(t, os.MkdirAll(filepath.Join(tmpDir, rhcosOstreePath), 0o700))
				mockOps.EXPECT().RunBashInHostNamespace("rm", "-rf", filepath.Join(tmpDir, rhcosOstreePath)).Return("", nil).Times(1)
			}

			err := ibi.cleanupRhcosSysroot()
			assert.Equal(t, tc.rmError, err != nil)
		})
	}
}
