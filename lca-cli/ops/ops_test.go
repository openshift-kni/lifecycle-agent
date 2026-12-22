package ops

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/openshift-kni/lifecycle-agent/internal/common"
	"github.com/openshift-kni/lifecycle-agent/internal/recert"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func newTestOps(t *testing.T, timeout time.Duration) *ops {
	t.Helper()
	log := logrus.New()
	log.SetLevel(logrus.DebugLevel)
	return &ops{log: log, etcdTimeout: timeout}
}

func TestFormatISOKernelArgs(t *testing.T) {
	assert.Nil(t, formatISOKernelArgs(nil))
	assert.Equal(t, " coreos.liveiso.fromram\n", string(formatISOKernelArgs([]string{"coreos.liveiso.fromram"})))
}

func TestMountReadOnly(t *testing.T) {
	const deviceName = "sdb1"

	t.Run("mounts the discovered device read-only", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		exec := NewMockExecute(ctrl)
		log := logrus.New()
		o := &ops{log: log, hostCommandsExecutor: exec}

		mountFolder := filepath.Join(t.TempDir(), "p2")
		// The device path returned by discovery is mounted read-only (-o ro).
		exec.EXPECT().
			Execute("mount", "-o", "ro", fmt.Sprintf("/dev/%s", deviceName), mountFolder).
			Return("", nil).
			Times(1)

		err := o.MountReadOnly(deviceName, mountFolder)
		assert.NoError(t, err)
		// The mountpoint is created.
		_, statErr := os.Stat(mountFolder)
		assert.NoError(t, statErr)
	})

	t.Run("cleans up the mountpoint it created on a failed mount", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		exec := NewMockExecute(ctrl)
		log := logrus.New()
		o := &ops{log: log, hostCommandsExecutor: exec}

		mountFolder := filepath.Join(t.TempDir(), "p2")
		exec.EXPECT().
			Execute("mount", "-o", "ro", fmt.Sprintf("/dev/%s", deviceName), mountFolder).
			Return("mount: wrong fs type", fmt.Errorf("exit status 32")).
			Times(1)

		err := o.MountReadOnly(deviceName, mountFolder)
		assert.Error(t, err)
		// A failed attempt must leave no partial state: the mountpoint is removed.
		_, statErr := os.Stat(mountFolder)
		assert.True(t, os.IsNotExist(statErr), "mountpoint must be removed after a failed mount")
	})

	t.Run("preserves a pre-existing mountpoint on a failed mount", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		exec := NewMockExecute(ctrl)
		log := logrus.New()
		o := &ops{log: log, hostCommandsExecutor: exec}

		// A mountpoint that already exists (e.g. operator-configured) must not be removed.
		mountFolder := filepath.Join(t.TempDir(), "p2")
		assert.NoError(t, os.MkdirAll(mountFolder, 0o700))
		exec.EXPECT().
			Execute("mount", "-o", "ro", fmt.Sprintf("/dev/%s", deviceName), mountFolder).
			Return("", fmt.Errorf("exit status 32")).
			Times(1)

		err := o.MountReadOnly(deviceName, mountFolder)
		assert.Error(t, err)
		_, statErr := os.Stat(mountFolder)
		assert.NoError(t, statErr, "a pre-existing mountpoint must not be removed")
	})
}

func TestPodmanArgsPrependLocalImageStore(t *testing.T) {
	o := &ops{localImageStorePath: common.RODurabilityStorePath}
	got := o.podmanArgs([]string{"run", "--rm", "image"})
	assert.Equal(t,
		[]string{"--storage-opt", "imagestore=" + common.RODurabilityStorePath, "run", "--rm", "image"},
		got,
		"the storage option is a global Podman option and must precede the subcommand")
}

func TestPodmanArgsNoLocalImageStore(t *testing.T) {
	o := &ops{}
	got := o.podmanArgs([]string{"run", "--rm", "image"})
	assert.Equal(t, []string{"run", "--rm", "image"}, got)
}

func TestRunRecertUsesLocalImageStoreAndNoPull(t *testing.T) {
	ctrl := gomock.NewController(t)
	exec := NewMockExecute(ctrl)
	log := logrus.New()
	o := &ops{log: log, hostCommandsExecutor: exec, localImageStorePath: common.RODurabilityStorePath}

	exec.EXPECT().
		Execute("podman",
			"--storage-opt", "imagestore="+common.RODurabilityStorePath,
			"run", "--rm", "--network=host", "--privileged", "--replace",
			"--name", "recert",
			"-v", "/etc:"+recert.EtcMount,
			"-v", "/etc/ssh:"+recert.EtcSSHMount,
			"-v", "/etc/kubernetes:"+recert.EtcKubernetesMount,
			"-v", "/var/lib/kubelet:"+recert.VarLibKubeletMount,
			"-v", "/var/tmp:/var/tmp",
			"-v", "/etc/machine-config-daemon:"+recert.EtcMachineConfigDaemonMount,
			"-v", "/etc/pki:"+recert.EtcPKIMount,
			"-e", "RECERT_CONFIG=/tmp/recert.yaml",
			"--pull=never",
			"quay.io/example/recert:latest",
		).
		Return("", nil).
		Times(1)

	err := o.RunRecert("quay.io/example/recert:latest", "", "/tmp/recert.yaml")
	assert.NoError(t, err)
}

func TestNewOpsWithLocalImageStoreIfConfigured(t *testing.T) {
	t.Run("valid drop-in and store enable local image store mode", func(t *testing.T) {
		dir := t.TempDir()
		dropIn := filepath.Join(dir, "99-lca-ro-store.conf")
		storeCheck := filepath.Join(dir, "store")
		require.NoError(t, os.MkdirAll(storeCheck, 0o755))
		require.NoError(t, os.WriteFile(dropIn, []byte(common.RODurabilityCrioDropInContent()), 0o644))

		exec := NewMockExecute(gomock.NewController(t))
		got, err := newOpsWithLocalImageStoreIfConfigured(logrus.New(), exec, dropIn, common.RODurabilityStorePath, storeCheck)
		require.NoError(t, err)
		assert.True(t, got.LocalImageStoreEnabled())
	})

	t.Run("absent drop-in leaves connected behavior unchanged", func(t *testing.T) {
		dir := t.TempDir()
		dropIn := filepath.Join(dir, "99-lca-ro-store.conf")
		storeCheck := filepath.Join(dir, "store")

		exec := NewMockExecute(gomock.NewController(t))
		got, err := newOpsWithLocalImageStoreIfConfigured(logrus.New(), exec, dropIn, common.RODurabilityStorePath, storeCheck)
		require.NoError(t, err)
		assert.False(t, got.LocalImageStoreEnabled())
	})

	t.Run("unexpected drop-in content fails closed", func(t *testing.T) {
		dir := t.TempDir()
		dropIn := filepath.Join(dir, "99-lca-ro-store.conf")
		storeCheck := filepath.Join(dir, "store")
		require.NoError(t, os.MkdirAll(storeCheck, 0o755))
		require.NoError(t, os.WriteFile(dropIn, []byte("unexpected"), 0o644))

		exec := NewMockExecute(gomock.NewController(t))
		_, err := newOpsWithLocalImageStoreIfConfigured(logrus.New(), exec, dropIn, common.RODurabilityStorePath, storeCheck)
		assert.ErrorContains(t, err, "unexpected content")
	})

	t.Run("missing durable store fails closed", func(t *testing.T) {
		dir := t.TempDir()
		dropIn := filepath.Join(dir, "99-lca-ro-store.conf")
		storeCheck := filepath.Join(dir, "store")
		require.NoError(t, os.WriteFile(dropIn, []byte(common.RODurabilityCrioDropInContent()), 0o644))

		exec := NewMockExecute(gomock.NewController(t))
		_, err := newOpsWithLocalImageStoreIfConfigured(logrus.New(), exec, dropIn, common.RODurabilityStorePath, storeCheck)
		assert.ErrorContains(t, err, "validating local image store")
	})
}

func TestImageExistsUsesLocalImageStore(t *testing.T) {
	ctrl := gomock.NewController(t)
	exec := NewMockExecute(ctrl)
	log := logrus.New()
	o := &ops{log: log, hostCommandsExecutor: exec, localImageStorePath: common.RODurabilityStorePath}

	exec.EXPECT().
		Execute("podman",
			"--storage-opt", "imagestore="+common.RODurabilityStorePath,
			"image", "exists", "quay.io/example/recert:latest",
		).
		Return("", nil).
		Times(1)

	exists, err := o.ImageExists("quay.io/example/recert:latest")
	assert.NoError(t, err)
	assert.True(t, exists)
	assert.True(t, o.LocalImageStoreEnabled())
}

func TestWaitForEtcd_ImmediateSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	o := newTestOps(t, 5*time.Second)
	err := o.waitForEtcd(srv.URL)
	assert.NoError(t, err)
}

func TestWaitForEtcd_SucceedsAfterRetries(t *testing.T) {
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	o := newTestOps(t, 5*time.Second)
	err := o.waitForEtcd(srv.URL)
	assert.NoError(t, err)
	assert.GreaterOrEqual(t, count.Load(), int32(3))
}

func TestWaitForEtcd_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	o := newTestOps(t, 2*time.Second)
	err := o.waitForEtcd(srv.URL)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "timeout waiting for etcd")
}

func TestWaitForEtcd_ConnectionError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	url := srv.URL
	srv.Close()

	o := newTestOps(t, 2*time.Second)
	err := o.waitForEtcd(url)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "timeout waiting for etcd")
}

func TestWaitForEtcd_DefaultTimeout(t *testing.T) {
	// etcdTimeout == 0 should fall back to defaultEtcdHealthTimeout.
	// We verify that the function still works (returns on first OK)
	// without explicitly setting etcdTimeout.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	log := logrus.New()
	log.SetLevel(logrus.DebugLevel)
	o := &ops{log: log} // etcdTimeout is zero-value
	assert.Equal(t, time.Duration(0), o.etcdTimeout, "precondition: etcdTimeout should be zero")

	err := o.waitForEtcd(srv.URL)
	assert.NoError(t, err)
}

func TestWaitForEtcd_ResponseBodyDrained(t *testing.T) {
	// Verify the function works correctly when the server returns a
	// response body. This exercises the io.Copy(io.Discard) + Body.Close()
	// path that is the core fix for the resource leak.
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, `{"health":"false","reason":"ALARM NOSPACE"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"health":"true"}`)
	}))
	defer srv.Close()

	o := newTestOps(t, 5*time.Second)
	err := o.waitForEtcd(srv.URL)
	assert.NoError(t, err)
	assert.GreaterOrEqual(t, count.Load(), int32(3))
}

const (
	testInstallDisk         = "/dev/vda"
	testExtraPartitionLabel = "var-lib-containers"
	testExtraPartitionPath  = "/dev/vda5"
)

type testPartition struct{ path, label string }

var (
	testRootPartition  = testPartition{"/dev/vda4", "root"}
	testExtraPartition = testPartition{testExtraPartitionPath, testExtraPartitionLabel}
)

func lsblkJSON(partitions ...testPartition) string {
	devices := []string{`{"path":"/dev/vda","partlabel":null,"type":"disk"}`}
	for _, p := range partitions {
		label := "null"
		if p.label != "" {
			label = fmt.Sprintf("%q", p.label)
		}
		devices = append(devices, fmt.Sprintf(`{"path":%q,"partlabel":%s,"type":"part"}`, p.path, label))
	}
	return fmt.Sprintf(`{"blockdevices":[%s]}`, strings.Join(devices, ","))
}

func expectLsblk(exec *MockExecute) *gomock.Call {
	return exec.EXPECT().Execute("lsblk", "--json", "--list", "--output", "PATH,PARTLABEL,TYPE", testInstallDisk)
}

func expectListPartitions(exec *MockExecute, partitions ...testPartition) []any {
	return []any{
		exec.EXPECT().Execute("udevadm", "settle", "--timeout=10").Return("", nil),
		expectLsblk(exec).Return(lsblkJSON(partitions...), nil),
	}
}

func expectSfdiskAppend(exec *MockExecute) *gomock.Call {
	return exec.EXPECT().Execute("bash", "-c",
		`printf 'start=%s,name=%s\n' "209715200" "var-lib-containers" | sfdisk --append /dev/vda`).Return("", nil)
}

func expectFormatAndMount(exec *MockExecute) []any {
	return []any{
		exec.EXPECT().Execute("mkfs.xfs", "-f", testExtraPartitionPath).Return("", nil),
		exec.EXPECT().Execute("growpart", testInstallDisk, "4").Return("", nil),
		exec.EXPECT().Execute("mount", "/dev/disk/by-partlabel/root", "/mnt").Return("", nil),
		exec.EXPECT().Execute("mount", "/dev/disk/by-partlabel/boot", "/mnt/boot").Return("", nil),
		exec.EXPECT().Execute("xfs_growfs", "/dev/disk/by-partlabel/root").Return("", nil),
		exec.EXPECT().Execute("mount", testExtraPartitionPath, common.ContainerStoragePath).Return("", nil),
		exec.EXPECT().Execute("restorecon", "-R", common.ContainerStoragePath).Return("", nil),
	}
}

func newExtraPartitionTest(t *testing.T) (*ops, *MockExecute) {
	exec := NewMockExecute(gomock.NewController(t))
	return &ops{log: logrus.New(), hostCommandsExecutor: exec, extraPartitionTimeout: 50 * time.Millisecond}, exec
}

func createTestExtraPartition(o *ops) error {
	return o.CreateExtraPartition(testInstallDisk, testExtraPartitionLabel, "209715200", 5)
}

func TestCreateExtraPartition(t *testing.T) {
	o, exec := newExtraPartitionTest(t)

	calls := expectListPartitions(exec, testRootPartition)
	calls = append(calls, expectSfdiskAppend(exec))
	calls = append(calls, expectListPartitions(exec, testRootPartition, testExtraPartition)...)
	gomock.InOrder(append(calls, expectFormatAndMount(exec)...)...)

	assert.NoError(t, createTestExtraPartition(o))
}

func TestCreateExtraPartition_WaitsForPartitionToShowUp(t *testing.T) {
	o, exec := newExtraPartitionTest(t)
	o.extraPartitionTimeout = 0

	calls := expectListPartitions(exec, testRootPartition)
	calls = append(calls,
		expectSfdiskAppend(exec),
		// Not listed yet, and udevadm settle failing does not stop the lookup.
		exec.EXPECT().Execute("udevadm", "settle", "--timeout=10").Return("", fmt.Errorf("settle timed out")),
		expectLsblk(exec).Return(lsblkJSON(testRootPartition), nil),
	)
	// Listed, but its label is not known yet.
	calls = append(calls, expectListPartitions(exec, testRootPartition, testPartition{path: testExtraPartitionPath})...)
	// lsblk failing after the append is retried.
	calls = append(calls,
		exec.EXPECT().Execute("udevadm", "settle", "--timeout=10").Return("", nil),
		expectLsblk(exec).Return("", fmt.Errorf("lsblk: /dev/vda: not a block device")),
	)
	calls = append(calls, expectListPartitions(exec, testRootPartition, testExtraPartition)...)
	gomock.InOrder(append(calls, expectFormatAndMount(exec)...)...)

	assert.NoError(t, createTestExtraPartition(o))
}

func TestCreateExtraPartition_SkipsPartitionThatExistedBefore(t *testing.T) {
	kept := testPartition{"/dev/vda6", testExtraPartitionLabel}
	for name, keptBefore := range map[string]testPartition{
		"label listed before the append":     kept,
		"label not listed before the append": {path: kept.path},
	} {
		t.Run(name, func(t *testing.T) {
			o, exec := newExtraPartitionTest(t)
			o.extraPartitionTimeout = 0

			calls := expectListPartitions(exec, testRootPartition, keptBefore)
			calls = append(calls, expectSfdiskAppend(exec))
			calls = append(calls, expectListPartitions(exec, testRootPartition, kept)...)
			calls = append(calls, expectListPartitions(exec, testRootPartition, testExtraPartition, kept)...)
			gomock.InOrder(append(calls, expectFormatAndMount(exec)...)...)

			assert.NoError(t, createTestExtraPartition(o))
		})
	}
}

func TestCreateExtraPartition_FailsWhenPartitionNeverShowsUp(t *testing.T) {
	for name, lsblk := range map[string]struct {
		output  string
		err     error
		message string
	}{
		"not listed": {output: lsblkJSON(testRootPartition), message: "returned [{Path:/dev/vda4 PartLabel:root}]"},
		"listed with no label": {
			output:  lsblkJSON(testRootPartition, testPartition{path: testExtraPartitionPath}),
			message: "{Path:/dev/vda5 PartLabel:}",
		},
		"two new partitions with the label": {
			output:  lsblkJSON(testExtraPartition, testPartition{"/dev/vda6", testExtraPartitionLabel}),
			message: "{Path:/dev/vda6 PartLabel:var-lib-containers}",
		},
		"lsblk fails":           {err: fmt.Errorf("lsblk: /dev/vda: not a block device"), message: "not a block device"},
		"lsblk output not JSON": {output: "lsblk: /dev/vda5 is busy", message: "failed to parse lsblk output"},
		"lsblk lists no device": {output: `{"blockdevices":[]}`, message: "lsblk listed no devices for /dev/vda"},
	} {
		t.Run(name, func(t *testing.T) {
			o, exec := newExtraPartitionTest(t)

			calls := expectListPartitions(exec, testRootPartition)
			gomock.InOrder(append(calls, expectSfdiskAppend(exec))...)
			exec.EXPECT().Execute("udevadm", "settle", "--timeout=10").Return("", nil).MinTimes(1)
			expectLsblk(exec).Return(lsblk.output, lsblk.err).MinTimes(1)

			err := createTestExtraPartition(o)
			require.Error(t, err)
			assert.Contains(t, err.Error(), `no single new partition labeled "var-lib-containers" showed up on /dev/vda`)
			assert.Contains(t, err.Error(), lsblk.message)
		})
	}
}

func TestCreateExtraPartition_DoesNotAppendWhenFirstLookupFails(t *testing.T) {
	for name, lsblk := range map[string]struct {
		output string
		err    error
	}{
		"lsblk fails":           {err: fmt.Errorf("lsblk: /dev/vda: not a block device")},
		"lsblk output not JSON": {output: "lsblk: /dev/vda: not a block device"},
		"lsblk lists no device": {output: `{"blockdevices":[]}`},
	} {
		t.Run(name, func(t *testing.T) {
			o, exec := newExtraPartitionTest(t)

			exec.EXPECT().Execute("udevadm", "settle", "--timeout=10").Return("", nil)
			expectLsblk(exec).Return(lsblk.output, lsblk.err)

			err := createTestExtraPartition(o)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to list the partitions of /dev/vda")
		})
	}
}
