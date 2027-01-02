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

package createusb

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestChecksumManifestSchemaRoundTrips verifies that ChecksumManifest marshals to the
// expected JSON schema and round-trips (marshal/unmarshal) with version and all fields
// intact.
func TestChecksumManifestSchemaRoundTrips(t *testing.T) {
	manifest := buildChecksumManifest(ModeSelfContained, validSHA256, validSHA256, validSHA256, validSHA256)

	data, err := marshalChecksumManifest(manifest)
	require.NoError(t, err)

	// Verify the JSON contains expected structure.
	var raw map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &raw))
	assert.Equal(t, float64(checksumManifestVersion), raw["version"])
	assert.Equal(t, checksumAlgorithm, raw["algorithm"])
	excludes, ok := raw["excludes"].([]interface{})
	require.True(t, ok, "excludes must be an array")
	assert.Len(t, excludes, 2)
	assert.Equal(t, checksumManifestFileName, excludes[0])
	assert.Equal(t, digestManifestFileName, excludes[1])
	normalizations, nOk := raw["normalizations"].([]interface{})
	require.True(t, nOk, "normalizations must be an array")
	assert.Len(t, normalizations, 2, "must include both oci-prefix and content normalization rules")
	assert.Equal(t, ociLayoutNormalizationRule, normalizations[0])
	assert.Equal(t, digestManifestNormRule, normalizations[1])
	// Verify digestManifestSha256 is present.
	assert.Equal(t, validSHA256, raw["digestManifestSha256"])
	parts, ok := raw["partitions"].([]interface{})
	require.True(t, ok, "partitions must be an array")
	assert.Len(t, parts, 3)

	// Round-trip: unmarshal back into a typed struct.
	var parsed ChecksumManifest
	require.NoError(t, json.Unmarshal(data, &parsed))
	assert.Equal(t, checksumManifestVersion, parsed.Version)
	assert.Equal(t, checksumAlgorithm, parsed.Algorithm)
	require.Len(t, parsed.Excludes, 2)
	assert.Equal(t, checksumManifestFileName, parsed.Excludes[0])
	assert.Equal(t, digestManifestFileName, parsed.Excludes[1])
	require.Len(t, parsed.Normalizations, 2)
	assert.Equal(t, ociLayoutNormalizationRule, parsed.Normalizations[0])
	assert.Equal(t, digestManifestNormRule, parsed.Normalizations[1])
	assert.Equal(t, validSHA256, parsed.DigestManifestSHA256)
	require.Len(t, parsed.Partitions, 3)
	assert.Equal(t, checksumLabelP1, parsed.Partitions[0].Label)
	assert.Equal(t, kindISO, parsed.Partitions[0].Kind)
	assert.Equal(t, validSHA256, parsed.Partitions[0].SHA256)
	assert.Equal(t, labelIBIImages, parsed.Partitions[1].Label)
	assert.Equal(t, kindOCILayout, parsed.Partitions[1].Kind)
	assert.Equal(t, labelClusterConfig, parsed.Partitions[2].Label)
	assert.Equal(t, kindConfigTree, parsed.Partitions[2].Kind)
}

// TestChecksumManifestInstallOnlyProfile verifies that install-only media records only
// p1 + p2 and never includes p3 (cluster-config).
func TestChecksumManifestInstallOnlyProfile(t *testing.T) {
	manifest := buildChecksumManifest(ModeInstallOnly, "aaa", "bbb", "", "")
	assert.Len(t, manifest.Partitions, 2, "install-only must record exactly p1 + p2")
	assert.Equal(t, checksumLabelP1, manifest.Partitions[0].Label)
	assert.Equal(t, labelIBIImages, manifest.Partitions[1].Label)
}

// TestChecksumManifestSelfContainedProfile verifies that self-contained media records
// p1 + p2 + p3.
func TestChecksumManifestSelfContainedProfile(t *testing.T) {
	manifest := buildChecksumManifest(ModeSelfContained, "aaa", "bbb", "ccc", "")
	assert.Len(t, manifest.Partitions, 3, "self-contained must record p1 + p2 + p3")
	assert.Equal(t, checksumLabelP1, manifest.Partitions[0].Label)
	assert.Equal(t, labelIBIImages, manifest.Partitions[1].Label)
	assert.Equal(t, labelClusterConfig, manifest.Partitions[2].Label)
}

// TestP4NeverIncluded verifies that the ibi-status (p4) partition is never included in
// the checksum manifest for any profile.
func TestP4NeverIncluded(t *testing.T) {
	for _, mode := range []Mode{ModeInstallOnly, ModeSelfContained} {
		manifest := buildChecksumManifest(mode, "aaa", "bbb", "ccc", "")
		for _, p := range manifest.Partitions {
			assert.NotEqual(t, labelIBIStatus, p.Label,
				"ibi-status (p4) must never be included in the checksum manifest (mode=%s)", mode)
		}
	}
}

// TestChecksumFile verifies that checksumFile produces the correct SHA-256 for a known
// file content.
func TestChecksumFile(t *testing.T) {
	content := []byte("hello, checksums!")
	expectedHash := sha256.Sum256(content)
	expected := hex.EncodeToString(expectedHash[:])

	path := filepath.Join(t.TempDir(), "test.iso")
	require.NoError(t, os.WriteFile(path, content, 0o644))

	got, err := checksumFile(path)
	require.NoError(t, err)
	assert.Equal(t, expected, got)
}

// TestChecksumFileNonexistent verifies that checksumFile returns an error for a
// nonexistent file.
func TestChecksumFileNonexistent(t *testing.T) {
	_, err := checksumFile(filepath.Join(t.TempDir(), "nonexistent"))
	assert.Error(t, err)
}

// TestChecksumTree verifies that checksumTree produces a deterministic hash for a
// known tree structure.
func TestChecksumTree(t *testing.T) {
	root := t.TempDir()

	// Create a small tree.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "file-a.txt"), []byte("alpha"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "subdir", "file-b.txt"), []byte("beta"), 0o644))

	checksum1, err := checksumTree(root)
	require.NoError(t, err)
	assert.Len(t, checksum1, 64, "SHA-256 hex digest must be 64 characters")

	// Same tree content in a different temp directory produces the same checksum.
	root2 := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root2, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root2, "file-a.txt"), []byte("alpha"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root2, "subdir", "file-b.txt"), []byte("beta"), 0o644))

	checksum2, err := checksumTree(root2)
	require.NoError(t, err)
	assert.Equal(t, checksum1, checksum2, "identical trees must produce identical checksums")
}

// TestChecksumTreeDifferentContent verifies that different file content produces a
// different checksum.
func TestChecksumTreeDifferentContent(t *testing.T) {
	root1 := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root1, "file.txt"), []byte("content-a"), 0o644))

	root2 := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root2, "file.txt"), []byte("content-b"), 0o644))

	c1, err := checksumTree(root1)
	require.NoError(t, err)
	c2, err := checksumTree(root2)
	require.NoError(t, err)
	assert.NotEqual(t, c1, c2, "different content must produce different checksums")
}

// TestChecksumTreeEmptyDir verifies that checksumTree handles an empty directory (no
// files) gracefully and produces a deterministic checksum.
func TestChecksumTreeEmptyDir(t *testing.T) {
	root := t.TempDir()
	checksum, err := checksumTree(root)
	require.NoError(t, err)
	assert.Len(t, checksum, 64, "empty-tree checksum must be a valid SHA-256 hex digest")

	// An empty tree always produces the same checksum.
	root2 := t.TempDir()
	checksum2, err := checksumTree(root2)
	require.NoError(t, err)
	assert.Equal(t, checksum, checksum2, "two empty trees must produce the same checksum")
}

// TestRepeatability verifies that two assemblies of the same content produce identical
// partition checksums, supporting the repeatability goal. The p2 staging trees use
// different oci- random suffixes (as MkdirTemp would produce in real builds) and
// checksumTreeNormalized with normalizeOCILayoutPrefix — the same code path that
// computeAndWriteChecksums uses — to demonstrate that normalization makes the p2 hash
// repeatable despite ephemeral directory names.
func TestRepeatability(t *testing.T) {
	// Simulate two builds of the same manifest: same ISO content, same p2 tree, same p3 tree.
	isoDir := t.TempDir()
	isoContent := []byte("rhcos-live.iso-content-for-test")
	iso1 := filepath.Join(isoDir, "build1.iso")
	iso2 := filepath.Join(isoDir, "build2.iso")
	require.NoError(t, os.WriteFile(iso1, isoContent, 0o644))
	require.NoError(t, os.WriteFile(iso2, isoContent, 0o644))

	// Create identical p2 staging trees with different oci- suffixes, mirroring the
	// real MkdirTemp pattern that computeAndWriteChecksums encounters.
	p2a := t.TempDir()
	p2b := t.TempDir()
	ociSuffixes := []string{"oci-abc123", "oci-xyz789"}
	for i, root := range []string{p2a, p2b} {
		ociDir := ociSuffixes[i]
		require.NoError(t, os.MkdirAll(filepath.Join(root, ociDir, "blobs"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, ociDir, "index.json"), []byte(`{"schemaVersion":2}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, ociDir, "blobs", "layer"), []byte("blob-data"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "digests.json"), []byte(`{"version":3}`), 0o644))
	}

	// Create identical p3 trees.
	p3a := t.TempDir()
	p3b := t.TempDir()
	for _, root := range []string{p3a, p3b} {
		require.NoError(t, os.WriteFile(filepath.Join(root, "config.yaml"), []byte("key: value"), 0o644))
	}

	// Build checksums for both "builds" using the production code path:
	// checksumTreeNormalized with normalizeOCILayoutPrefix and the documented excludes.
	isoC1, err := checksumFile(iso1)
	require.NoError(t, err)
	isoC2, err := checksumFile(iso2)
	require.NoError(t, err)

	p2C1, err := checksumTreeNormalized(p2a, normalizeOCILayoutPrefix,
		checksumManifestFileName, digestManifestFileName)
	require.NoError(t, err)
	p2C2, err := checksumTreeNormalized(p2b, normalizeOCILayoutPrefix,
		checksumManifestFileName, digestManifestFileName)
	require.NoError(t, err)

	p3C1, err := checksumTreeNormalized(p3a, normalizeOCILayoutPrefix,
		checksumManifestFileName, digestManifestFileName)
	require.NoError(t, err)
	p3C2, err := checksumTreeNormalized(p3b, normalizeOCILayoutPrefix,
		checksumManifestFileName, digestManifestFileName)
	require.NoError(t, err)

	assert.Equal(t, isoC1, isoC2, "ISO checksums must be identical for identical content")
	assert.Equal(t, p2C1, p2C2, "p2 checksums must be identical despite different oci- suffixes")
	assert.Equal(t, p3C1, p3C2, "p3 checksums must be identical for identical trees")

	m1 := buildChecksumManifest(ModeSelfContained, isoC1, p2C1, p3C1, "")
	m2 := buildChecksumManifest(ModeSelfContained, isoC2, p2C2, p3C2, "")

	data1, err := marshalChecksumManifest(m1)
	require.NoError(t, err)
	data2, err := marshalChecksumManifest(m2)
	require.NoError(t, err)
	assert.Equal(t, data1, data2, "two builds of the same manifest must produce byte-identical checksum manifests")
}

// TestComputeAndWriteChecksumsInstallOnly verifies that computeAndWriteChecksums writes
// the manifest to both paths for install-only media with the correct partition set.
func TestComputeAndWriteChecksumsInstallOnly(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "usb.img")

	// Create a fake ISO.
	isoPath := filepath.Join(dir, "test.iso")
	require.NoError(t, os.WriteFile(isoPath, []byte("iso-content"), 0o644))

	// Create a fake staging root (p2).
	stagingRoot := filepath.Join(dir, "staging")
	require.NoError(t, os.MkdirAll(stagingRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stagingRoot, "digests.json"), []byte(`{"version":3}`), 0o644))

	log := testLogger()
	err := computeAndWriteChecksums(log, ModeInstallOnly, isoPath, stagingRoot, "", outputPath)
	require.NoError(t, err)

	// Verify on-media manifest (at staging root, beside digests.json).
	onMediaPath := filepath.Join(stagingRoot, checksumManifestFileName)
	assert.FileExists(t, onMediaPath)
	onMediaData, err := os.ReadFile(onMediaPath)
	require.NoError(t, err)

	var onMedia ChecksumManifest
	require.NoError(t, json.Unmarshal(onMediaData, &onMedia))
	assert.Equal(t, checksumManifestVersion, onMedia.Version)
	assert.Equal(t, checksumAlgorithm, onMedia.Algorithm)
	assert.Len(t, onMedia.Partitions, 2, "install-only: p1 + p2 only")
	assert.Equal(t, checksumLabelP1, onMedia.Partitions[0].Label)
	assert.Equal(t, kindISO, onMedia.Partitions[0].Kind)
	assert.Equal(t, labelIBIImages, onMedia.Partitions[1].Label)
	assert.Equal(t, kindOCILayout, onMedia.Partitions[1].Kind)
	// digests.json checksum should be present since digests.json exists.
	assert.NotEmpty(t, onMedia.DigestManifestSHA256, "digest manifest checksum should be set")

	// Verify beside-output copy.
	besidePath := outputPath + checksumManifestSuffix
	assert.FileExists(t, besidePath)
	besideData, err := os.ReadFile(besidePath)
	require.NoError(t, err)
	assert.Equal(t, onMediaData, besideData, "on-media and beside-output copies must be byte-identical")
}

// TestComputeAndWriteChecksumsSelfContained verifies that computeAndWriteChecksums writes
// the manifest with p1 + p2 + p3 for self-contained media.
func TestComputeAndWriteChecksumsSelfContained(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "usb.img")

	// Create a fake ISO.
	isoPath := filepath.Join(dir, "test.iso")
	require.NoError(t, os.WriteFile(isoPath, []byte("iso-content"), 0o644))

	// Create a fake staging root (p2).
	stagingRoot := filepath.Join(dir, "staging")
	require.NoError(t, os.MkdirAll(stagingRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stagingRoot, "digests.json"), []byte(`{"version":3}`), 0o644))

	// Create a fake p3 root.
	p3Root := filepath.Join(dir, "p3")
	require.NoError(t, os.MkdirAll(p3Root, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(p3Root, "config.yaml"), []byte("key: value"), 0o644))

	log := testLogger()
	err := computeAndWriteChecksums(log, ModeSelfContained, isoPath, stagingRoot, p3Root, outputPath)
	require.NoError(t, err)

	// Verify on-media manifest.
	onMediaPath := filepath.Join(stagingRoot, checksumManifestFileName)
	onMediaData, err := os.ReadFile(onMediaPath)
	require.NoError(t, err)

	var manifest ChecksumManifest
	require.NoError(t, json.Unmarshal(onMediaData, &manifest))
	assert.Len(t, manifest.Partitions, 3, "self-contained: p1 + p2 + p3")
	assert.Equal(t, checksumLabelP1, manifest.Partitions[0].Label)
	assert.Equal(t, labelIBIImages, manifest.Partitions[1].Label)
	assert.Equal(t, labelClusterConfig, manifest.Partitions[2].Label)
	assert.Equal(t, kindConfigTree, manifest.Partitions[2].Kind)

	// p4 must not be present.
	for _, p := range manifest.Partitions {
		assert.NotEqual(t, labelIBIStatus, p.Label, "p4 must never be included")
	}
}

// TestChecksumManifestDeterministicJSON verifies that the same ChecksumManifest always
// produces byte-identical JSON, supporting comparison of two builds.
func TestChecksumManifestDeterministicJSON(t *testing.T) {
	m := buildChecksumManifest(ModeInstallOnly, "aaa", "bbb", "", "")

	data1, err := marshalChecksumManifest(m)
	require.NoError(t, err)
	data2, err := marshalChecksumManifest(m)
	require.NoError(t, err)
	assert.Equal(t, data1, data2, "identical manifests must produce byte-identical JSON")
}

// TestChecksumTreeWithSymlink verifies that symlinks are handled correctly by hashing
// their target path rather than following them.
func TestChecksumTreeWithSymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target.txt")
	require.NoError(t, os.WriteFile(target, []byte("target content"), 0o644))
	require.NoError(t, os.Symlink("target.txt", filepath.Join(root, "link.txt")))

	checksum, err := checksumTree(root)
	require.NoError(t, err)
	assert.Len(t, checksum, 64)

	// Same tree structure with symlink produces the same checksum.
	root2 := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root2, "target.txt"), []byte("target content"), 0o644))
	require.NoError(t, os.Symlink("target.txt", filepath.Join(root2, "link.txt")))

	checksum2, err := checksumTree(root2)
	require.NoError(t, err)
	assert.Equal(t, checksum, checksum2, "identical trees with symlinks must produce identical checksums")
}

// TestChecksumTreeExcludeNames verifies that excludeNames correctly skips the specified
// files from the hash, so the manifest itself does not influence the p2 checksum.
func TestChecksumTreeExcludeNames(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "digests.json"), []byte(`{"version":3}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "data.bin"), []byte("payload"), 0o644))

	// Compute hash without exclude.
	hashAll, err := checksumTree(root)
	require.NoError(t, err)

	// Add the manifest file.
	require.NoError(t, os.WriteFile(filepath.Join(root, checksumManifestFileName), []byte("manifest"), 0o644))

	// Without exclude, the hash changes.
	hashWithManifest, err := checksumTree(root)
	require.NoError(t, err)
	assert.NotEqual(t, hashAll, hashWithManifest, "adding a file must change the hash")

	// With exclude, the hash matches the original (pre-manifest) hash.
	hashExcluded, err := checksumTree(root, checksumManifestFileName)
	require.NoError(t, err)
	assert.Equal(t, hashAll, hashExcluded, "excluding the manifest must reproduce the original hash")
}

// TestVerificationRoundTrip verifies the end-to-end scenario: after
// computeAndWriteChecksums writes media.checksums.json into the staging root, a verifier
// re-computing checksumTreeNormalized with the documented exclusions and normalizations
// gets the same p2 hash recorded in the manifest.
func TestVerificationRoundTrip(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "usb.img")

	// Create a fake ISO.
	isoPath := filepath.Join(dir, "test.iso")
	require.NoError(t, os.WriteFile(isoPath, []byte("iso-content"), 0o644))

	// Create a fake staging root (p2).
	stagingRoot := filepath.Join(dir, "staging")
	require.NoError(t, os.MkdirAll(stagingRoot, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stagingRoot, "digests.json"), []byte(`{"version":3}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(stagingRoot, "oci", "blobs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stagingRoot, "oci", "index.json"), []byte(`{"schemaVersion":2}`), 0o644))

	log := testLogger()
	err := computeAndWriteChecksums(log, ModeInstallOnly, isoPath, stagingRoot, "", outputPath)
	require.NoError(t, err)

	// The manifest is now on the staging root — read it.
	onMediaPath := filepath.Join(stagingRoot, checksumManifestFileName)
	manifestData, err := os.ReadFile(onMediaPath)
	require.NoError(t, err)

	var manifest ChecksumManifest
	require.NoError(t, json.Unmarshal(manifestData, &manifest))
	require.Len(t, manifest.Excludes, 2, "manifest must document its exclusions")
	assert.Equal(t, checksumManifestFileName, manifest.Excludes[0])
	assert.Equal(t, digestManifestFileName, manifest.Excludes[1])
	require.GreaterOrEqual(t, len(manifest.Normalizations), 1, "manifest must document its normalizations")
	assert.Equal(t, ociLayoutNormalizationRule, manifest.Normalizations[0])

	// A verifier re-computes the p2 tree hash using the documented exclusions and
	// normalizations. The normalization is a no-op here (the test uses "oci/" not
	// "oci-*/"), but it exercises the verifier's intended code path.
	verifierP2, err := checksumTreeNormalized(stagingRoot, normalizeOCILayoutPrefix, manifest.Excludes...)
	require.NoError(t, err)

	// The re-computed hash must match the recorded p2 hash.
	require.Len(t, manifest.Partitions, 2)
	assert.Equal(t, manifest.Partitions[1].SHA256, verifierP2,
		"verifier re-computation of p2 must match the recorded hash")

	// Verify the separate digest manifest checksum is present and correct.
	assert.NotEmpty(t, manifest.DigestManifestSHA256, "digest manifest checksum must be present")
	// A verifier can reproduce the checksum by normalizing ociLayoutPath.
	verifierDigests, verr := checksumDigestManifest(stagingRoot)
	require.NoError(t, verr)
	assert.Equal(t, manifest.DigestManifestSHA256, verifierDigests,
		"verifier re-computation of digests.json checksum must match the recorded value")
}

// TestChecksumTreeRootOnlyExclude verifies that excludeNames only excludes files at
// the tree root, not nested files with the same basename.
func TestChecksumTreeRootOnlyExclude(t *testing.T) {
	root := t.TempDir()

	// Create a root-level file and a nested file with the same name as the exclude target.
	require.NoError(t, os.WriteFile(filepath.Join(root, "data.bin"), []byte("payload"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, checksumManifestFileName), []byte("root manifest"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "subdir", checksumManifestFileName), []byte("nested manifest"), 0o644))

	// Hash with exclusion: root-level manifest excluded, nested manifest included.
	hashExcluded, err := checksumTree(root, checksumManifestFileName)
	require.NoError(t, err)

	// Build a reference tree without the root-level manifest but with the nested one.
	rootRef := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(rootRef, "data.bin"), []byte("payload"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(rootRef, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(rootRef, "subdir", checksumManifestFileName), []byte("nested manifest"), 0o644))

	hashRef, err := checksumTree(rootRef)
	require.NoError(t, err)

	assert.Equal(t, hashRef, hashExcluded,
		"excluding a root-level file must not exclude nested files with the same name")
}

// TestChecksumTreeSpecialFile verifies that checksumTree handles non-regular,
// non-symlink entries (such as FIFOs) without blocking or erroring by hashing
// their type metadata instead of opening them.
func TestChecksumTreeSpecialFile(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "regular.txt"), []byte("hello"), 0o644))

	// Create a FIFO (named pipe) — opening it for read would block indefinitely.
	fifoPath := filepath.Join(root, "my.fifo")
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o644))

	// checksumTree must complete without blocking.
	checksum, err := checksumTree(root)
	require.NoError(t, err)
	assert.Len(t, checksum, 64)

	// Same tree with FIFO produces the same checksum (deterministic).
	root2 := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root2, "regular.txt"), []byte("hello"), 0o644))
	require.NoError(t, syscall.Mkfifo(filepath.Join(root2, "my.fifo"), 0o644))

	checksum2, err := checksumTree(root2)
	require.NoError(t, err)
	assert.Equal(t, checksum, checksum2, "identical trees with FIFOs must produce identical checksums")
}

// TestChecksumTreeTypeDisambiguation verifies that the type-tagged hash framing
// produces distinct hashes for entries of different types even when the payload
// bytes are identical. A regular file, a symlink, and a special file (FIFO) at the
// same relative path must never collide.
func TestChecksumTreeTypeDisambiguation(t *testing.T) {
	// Tree A: a regular file named "entry" with content "target.txt".
	rootFile := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(rootFile, "entry"), []byte("target.txt"), 0o644))

	// Tree B: a symlink named "entry" pointing to "target.txt" (same bytes as file content).
	rootLink := t.TempDir()
	require.NoError(t, os.Symlink("target.txt", filepath.Join(rootLink, "entry")))

	// Tree C: a FIFO named "entry" (different type entirely).
	rootFIFO := t.TempDir()
	require.NoError(t, syscall.Mkfifo(filepath.Join(rootFIFO, "entry"), 0o644))

	hashFile, err := checksumTree(rootFile)
	require.NoError(t, err)
	hashLink, err := checksumTree(rootLink)
	require.NoError(t, err)
	hashFIFO, err := checksumTree(rootFIFO)
	require.NoError(t, err)

	assert.NotEqual(t, hashFile, hashLink,
		"regular file and symlink with same payload must produce different hashes")
	assert.NotEqual(t, hashFile, hashFIFO,
		"regular file and FIFO must produce different hashes")
	assert.NotEqual(t, hashLink, hashFIFO,
		"symlink and FIFO must produce different hashes")
}

// TestChecksumTreeNormalization verifies that checksumTreeNormalized normalizes
// OCI-layout directory prefixes so two builds with different MkdirTemp suffixes
// produce the same hash.
func TestChecksumTreeNormalization(t *testing.T) {
	// Build two trees with different oci- random suffixes but identical content.
	root1 := t.TempDir()
	oci1 := filepath.Join(root1, "oci-abc123")
	require.NoError(t, os.MkdirAll(filepath.Join(oci1, "blobs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(oci1, "index.json"), []byte(`{"schemaVersion":2}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(oci1, "blobs", "layer"), []byte("blob-data"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root1, "lca-cli"), []byte("binary"), 0o755))

	root2 := t.TempDir()
	oci2 := filepath.Join(root2, "oci-xyz789")
	require.NoError(t, os.MkdirAll(filepath.Join(oci2, "blobs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(oci2, "index.json"), []byte(`{"schemaVersion":2}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(oci2, "blobs", "layer"), []byte("blob-data"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root2, "lca-cli"), []byte("binary"), 0o755))

	// Without normalization: different hashes (different directory names in paths).
	raw1, err := checksumTree(root1)
	require.NoError(t, err)
	raw2, err := checksumTree(root2)
	require.NoError(t, err)
	assert.NotEqual(t, raw1, raw2, "without normalization, different oci- prefixes produce different hashes")

	// With normalization: identical hashes.
	norm1, err := checksumTreeNormalized(root1, normalizeOCILayoutPrefix)
	require.NoError(t, err)
	norm2, err := checksumTreeNormalized(root2, normalizeOCILayoutPrefix)
	require.NoError(t, err)
	assert.Equal(t, norm1, norm2, "with normalization, different oci- prefixes must produce identical hashes")
}

// TestNormalizeOCILayoutPrefix verifies the path normalization function.
func TestNormalizeOCILayoutPrefix(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"oci-abc123/index.json", "oci-layout/index.json"},
		{"oci-abc123/blobs/sha256/xxx", "oci-layout/blobs/sha256/xxx"},
		{"oci-abc123", "oci-layout"},
		{"store/overlay/xxx", "store/overlay/xxx"},
		{"lca-cli", "lca-cli"},
		{"oci/file", "oci/file"}, // no hyphen suffix — not an oci- temp dir
		{"other-prefix/file", "other-prefix/file"},
		{"oci-layout/index.json", "oci-layout/index.json"}, // already canonical
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			assert.Equal(t, tt.expected, normalizeOCILayoutPrefix(tt.input))
		})
	}
}

// TestChecksumTreeNULByteInContent verifies that the per-file content hashing
// prevents structural collisions when file content contains NUL bytes. Without
// per-file hashing, two different trees could produce identical hash streams if
// file content contained NUL bytes that looked like entry boundaries.
func TestChecksumTreeNULByteInContent(t *testing.T) {
	// Tree A: file "a" with content that includes NUL bytes and looks like another entry.
	rootA := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(rootA, "a"),
		[]byte("X\x00b\x00file\x00YZ"), 0o644))

	// Tree B: file "a" with short content and file "b" with content "YZ".
	rootB := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(rootB, "a"), []byte("X"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(rootB, "b"), []byte("YZ"), 0o644))

	hashA, err := checksumTree(rootA)
	require.NoError(t, err)
	hashB, err := checksumTree(rootB)
	require.NoError(t, err)

	assert.NotEqual(t, hashA, hashB,
		"trees with NUL-containing content must produce distinct hashes (per-file hashing prevents structural collisions)")
}

// TestChecksumDigestManifest verifies that checksumDigestManifest normalizes the
// ociLayoutPath field and produces a deterministic hash.
func TestChecksumDigestManifest(t *testing.T) {
	// Two staging roots with different oci- directory names in digests.json.
	root1 := t.TempDir()
	root2 := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root1, "digests.json"),
		[]byte(`{"version":3,"ociLayoutPath":"oci-abc123","images":[]}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root2, "digests.json"),
		[]byte(`{"version":3,"ociLayoutPath":"oci-xyz789","images":[]}`), 0o644))

	hash1, err := checksumDigestManifest(root1)
	require.NoError(t, err)
	assert.NotEmpty(t, hash1)

	hash2, err := checksumDigestManifest(root2)
	require.NoError(t, err)
	assert.NotEmpty(t, hash2)

	assert.Equal(t, hash1, hash2,
		"normalized digests.json checksums must be identical despite different ociLayoutPath values")

	// Absent digests.json returns empty string without error.
	emptyRoot := t.TempDir()
	hash3, err := checksumDigestManifest(emptyRoot)
	require.NoError(t, err)
	assert.Empty(t, hash3, "absent digests.json must return empty checksum")

	// Different non-layout content must produce different hashes.
	root3 := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root3, "digests.json"),
		[]byte(`{"version":4,"ociLayoutPath":"oci-abc123","images":[]}`), 0o644))
	hash4, err := checksumDigestManifest(root3)
	require.NoError(t, err)
	assert.NotEqual(t, hash1, hash4,
		"different digests.json content must produce different normalized checksums")
}

// TestChecksumDigestManifestAlreadyNormalized verifies that a digests.json with
// ociLayoutPath already set to the normalized value produces a deterministic hash.
func TestChecksumDigestManifestAlreadyNormalized(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "digests.json"),
		[]byte(`{"version":3,"ociLayoutPath":"oci-layout","images":[]}`), 0o644))

	hash, err := checksumDigestManifest(root)
	require.NoError(t, err)
	assert.NotEmpty(t, hash)

	// Same content in another root produces the same hash.
	root2 := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root2, "digests.json"),
		[]byte(`{"version":3,"ociLayoutPath":"oci-layout","images":[]}`), 0o644))

	hash2, err := checksumDigestManifest(root2)
	require.NoError(t, err)
	assert.Equal(t, hash, hash2)
}
