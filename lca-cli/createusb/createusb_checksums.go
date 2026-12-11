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

// This file implements the per-partition checksum manifest for media integrity and build
// repeatability (issue #11134). After each immutable partition's content is finalized, a
// SHA-256 content checksum is computed and recorded in a versioned media.checksums.json
// manifest. The writable ibi-status (p4) partition is deliberately excluded — it is
// written at prepare/reconfigure time by design and is not part of the reproducible,
// immutable payload.
//
// The manifest is written in two places:
//   - beside the output: <output>.checksums.json, for build-side / CI auditing.
//   - on the media: at the p2 mount root (beside digests.json), so a technician can
//     verify the stick in the field.
//
// Content checksums are preferred over raw block-device hashes so the value is stable
// across cosmetic filesystem-metadata differences and supports the repeatability goal
// ("same manifest → byte-reproducible-enough media").

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/sirupsen/logrus"
)

const (
	// checksumManifestFileName is the on-media checksum manifest name, written at the p2
	// root beside digests.json.
	checksumManifestFileName = "media.checksums.json"

	// checksumManifestSuffix is appended to the --output path for the audit-only
	// build-side copy (<output>.checksums.json).
	checksumManifestSuffix = ".checksums.json"

	// checksumManifestVersion is the schema version of the checksum manifest.
	checksumManifestVersion = 1

	// checksumAlgorithm is the hash algorithm used for partition checksums.
	checksumAlgorithm = "sha256"

	// normalizedOCILayoutPrefix is the deterministic prefix used in checksumTree
	// path normalization, replacing the random MkdirTemp suffix in OCI-layout
	// directory names so that two builds with identical content produce the same hash.
	normalizedOCILayoutPrefix = "oci-layout"

	// ociLayoutNormalizationRule is the identifier recorded in the checksum manifest's
	// Normalizations field. A verifier must normalize top-level directory names matching
	// the oci- prefix to normalizedOCILayoutPrefix before hashing.
	ociLayoutNormalizationRule = "oci-prefix:oci-layout"
)

// Partition kind identifiers for the checksum manifest.
const (
	kindISO        = "iso"
	kindOCILayout  = "oci-layout"
	kindConfigTree = "config-tree"
)

// checksumLabelP1 is the checksum-manifest label for the p1 (live ISO) partition.
// The on-disk filesystem label is the ISO's own volume label (set in the ISO builder),
// not a create-usb-assigned label, so this uses a separate constant from the existing
// labelLiveISO in createusb_p1.go (which carries the value "live-iso" for log messages).
const checksumLabelP1 = "p1"

// ChecksumManifest is the versioned per-partition checksum manifest for media integrity
// and build repeatability. It records one entry per immutable partition; the writable
// ibi-status (p4) partition is deliberately excluded.
type ChecksumManifest struct {
	// Version is the schema version; currently 1.
	Version int `json:"version"`
	// Algorithm is the hash algorithm used (always "sha256").
	Algorithm string `json:"algorithm"`
	// Excludes lists file names excluded from all tree-based checksums at the tree root
	// so a verifier knows to skip them when re-computing the hash. These rules are
	// applied uniformly to every tree-based partition checksum (ibi-images and
	// cluster-config). Currently media.checksums.json is excluded to avoid a
	// self-referential digest.
	Excludes []string `json:"excludes,omitempty"`
	// Normalizations lists path normalization rules applied during all tree-based
	// checksums so a verifier can reproduce the hash. Each entry is a rule identifier;
	// the verifier must apply the same normalizations when re-computing the tree hash.
	// These rules are applied uniformly to every tree-based partition checksum.
	Normalizations []string `json:"normalizations,omitempty"`
	// DigestManifestSHA256 is the SHA-256 of the on-media digests.json after content
	// normalization (replacing the ephemeral oci-* directory name in the ociLayoutPath
	// field with the deterministic "oci-layout"). This provides integrity coverage for
	// digests.json even though it is excluded from the p2 tree hash. A verifier must
	// normalize the ociLayoutPath field to "oci-layout" before hashing to reproduce
	// this value. Empty when digests.json is absent.
	DigestManifestSHA256 string `json:"digest_manifest_sha256,omitempty"`
	// Partitions is the ordered set of per-partition checksums.
	Partitions []PartitionChecksum `json:"partitions"`
}

// PartitionChecksum is a single partition's content checksum.
type PartitionChecksum struct {
	// Label identifies the partition (e.g. "p1", "ibi-images", "cluster-config").
	Label string `json:"label"`
	// Kind describes the content type (e.g. "iso", "oci-layout", "config-tree").
	Kind string `json:"kind"`
	// SHA256 is the hex-encoded SHA-256 content checksum.
	SHA256 string `json:"sha256"`
}

// checksumFile computes the SHA-256 of a single file's content and returns the
// hex-encoded digest string. It streams the file content through the hash to avoid
// loading large files (e.g. the RHCOS live ISO) entirely into memory.
func checksumFile(path string) (string, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("opening %q for checksum: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("reading %q for checksum: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// checksumTree computes a deterministic SHA-256 content checksum of a directory tree,
// delegating to checksumTreeNormalized with no path normalization. See
// checksumTreeNormalized for the full algorithm documentation.
//
// The optional excludeNames parameter specifies base file names to skip when they
// appear at the tree root (not in subdirectories).
func checksumTree(root string, excludeNames ...string) (string, error) {
	return checksumTreeNormalized(root, nil, excludeNames...)
}

// checksumTreeNormalized computes a deterministic SHA-256 content checksum of a
// directory tree, with optional path normalization and root-only file exclusion.
//
// It walks the tree in lexicographic order and computes a per-file content hash
// for each non-directory entry. The per-file hashes (as fixed-length hex strings)
// are then combined into a single running tree hash alongside the entry's path and
// type tag. The resulting digest is stable across cosmetic filesystem-metadata
// differences (timestamps, ownership, inode layout) and depends only on the file
// paths, entry types, and content — the properties that matter for repeatability.
//
// Each entry is framed as [path \x00 TYPE_TAG \x00 hex(sha256(content)) \x00]:
//   - Regular files:  path \x00 "file"    \x00 hex(sha256(<file-content>))  \x00
//   - Symlinks:       path \x00 "symlink" \x00 hex(sha256(<target-path>))   \x00
//   - Device nodes:   path \x00 "dev"     \x00 hex(sha256(<type>:<rdev>))   \x00
//   - Other specials: path \x00 "special" \x00 hex(sha256(<type>))          \x00
//
// Using per-file content hashes (Merkle-style) instead of streaming raw content
// into the tree hash eliminates structural ambiguity from NUL bytes in binary file
// content. The hex-encoded per-file digests are fixed-length alphanumeric strings
// that cannot collide with the NUL separators or cross entry boundaries.
//
// Directories are not represented in the hash stream — the checksum captures only
// file content and structure. Empty directories and directory-only differences do
// not affect the checksum. This is intentional: the repeatability and integrity
// guarantees depend on file content, not directory metadata.
//
// Symlinks are hashed by their target path (not followed), so the checksum captures
// the link structure faithfully without chasing external references.
//
// Non-regular, non-symlink entries (device nodes, FIFOs, sockets) are hashed by their
// type metadata without opening them, so a tree containing special files does not block
// or fail checksumming. Device nodes additionally include the raw device number (rdev)
// so that distinct devices of the same type (e.g. two character devices with different
// major/minor numbers) produce distinct hashes.
//
// The normalizeRel parameter, if non-nil, normalizes each file's relative path before
// hashing and sorting, so that ephemeral path components (e.g. a random MkdirTemp
// suffix) do not affect the digest.
//
// The excludeRootNames parameter specifies base file names to skip when they appear at
// the tree root (filepath.Dir(rel) == "."). Only root-level files are excluded; nested
// files with the same basename are still included in the hash.
func checksumTreeNormalized(root string, normalizeRel func(string) string, excludeRootNames ...string) (string, error) {
	excludeSet := make(map[string]struct{}, len(excludeRootNames))
	for _, name := range excludeRootNames {
		excludeSet[name] = struct{}{}
	}
	// Collect all entries first, then sort for determinism. filepath.WalkDir returns
	// entries in lexical order within each directory, but we sort the full (normalized)
	// relative paths to guarantee a stable global order regardless of platform or
	// ephemeral path components.
	type entry struct {
		rel    string // original relative path (for error messages and file access)
		normed string // normalized relative path (for hashing and sorting)
		path   string
		info   fs.DirEntry
	}
	var entries []entry
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return fmt.Errorf("computing relative path for %q: %w", path, rerr)
		}
		// Exclude only root-level files matching excludeRootNames, not nested files
		// with the same basename.
		if _, excluded := excludeSet[d.Name()]; excluded && filepath.Dir(rel) == "." {
			return nil
		}
		normed := filepath.ToSlash(rel)
		if normalizeRel != nil {
			normed = normalizeRel(normed)
		}
		entries = append(entries, entry{rel: rel, normed: normed, path: path, info: d})
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("walking tree %q for checksum: %w", root, err)
	}

	// Sort by normalized path so the hash is deterministic even when ephemeral path
	// components (e.g. a random MkdirTemp suffix) change the lexicographic order.
	sort.Slice(entries, func(i, j int) bool { return entries[i].normed < entries[j].normed })

	h := sha256.New()
	for _, e := range entries {
		// Hash the normalized relative path so two trees with identical content under
		// different roots produce the same checksum. The path uses '/' as separator for
		// cross-platform determinism.
		if _, werr := h.Write([]byte(e.normed)); werr != nil {
			return "", fmt.Errorf("hashing path %q: %w", e.rel, werr)
		}
		if _, werr := h.Write([]byte{0}); werr != nil {
			return "", fmt.Errorf("writing path separator for %q: %w", e.rel, werr)
		}

		// Compute a per-file content hash. The content is hashed separately to avoid
		// streaming raw (possibly NUL-containing) binary content into the tree hash,
		// which would create structural ambiguity at entry boundaries. The resulting
		// hex digest is a fixed-length alphanumeric string that cannot collide with
		// the NUL separators.
		var typeTag string
		var contentDigest string

		switch {
		case e.info.Type()&os.ModeSymlink != 0:
			typeTag = "symlink"
			target, lerr := os.Readlink(e.path)
			if lerr != nil {
				return "", fmt.Errorf("reading symlink %q: %w", e.path, lerr)
			}
			contentDigest = hashBytes([]byte(target))

		case e.info.Type().IsRegular():
			typeTag = "file"
			d, ferr := hashFileContent(e.path)
			if ferr != nil {
				return "", ferr
			}
			contentDigest = d

		default:
			isDevice := e.info.Type()&(os.ModeDevice|os.ModeCharDevice) != 0
			if isDevice {
				typeTag = "dev"
				content := e.info.Type().String()
				fi, fierr := e.info.Info()
				if fierr != nil {
					return "", fmt.Errorf("stat %q for device identity: %w", e.path, fierr)
				}
				if st, ok := fi.Sys().(*syscall.Stat_t); ok {
					content += fmt.Sprintf(":%d", st.Rdev)
				}
				contentDigest = hashBytes([]byte(content))
			} else {
				typeTag = "special"
				contentDigest = hashBytes([]byte(e.info.Type().String()))
			}
		}

		// Write: TYPE_TAG \x00 hex(sha256(content)) \x00
		if _, werr := h.Write([]byte(typeTag)); werr != nil {
			return "", fmt.Errorf("writing type tag for %q: %w", e.rel, werr)
		}
		if _, werr := h.Write([]byte{0}); werr != nil {
			return "", fmt.Errorf("writing type separator for %q: %w", e.rel, werr)
		}
		if _, werr := h.Write([]byte(contentDigest)); werr != nil {
			return "", fmt.Errorf("writing content digest for %q: %w", e.rel, werr)
		}
		if _, werr := h.Write([]byte{0}); werr != nil {
			return "", fmt.Errorf("writing content terminator for %q: %w", e.rel, werr)
		}
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// hashBytes computes the hex-encoded SHA-256 of a byte slice.
func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// hashFileContent computes the hex-encoded SHA-256 of a file's content by streaming
// through the hash to avoid loading large files entirely into memory.
func hashFileContent(path string) (string, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("opening %q for per-file checksum: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	fh := sha256.New()
	if _, err := io.Copy(fh, f); err != nil {
		return "", fmt.Errorf("reading %q for per-file checksum: %w", path, err)
	}
	return hex.EncodeToString(fh.Sum(nil)), nil
}

// normalizeOCILayoutPrefix replaces the first path component matching the OCI-layout
// directory prefix (oci-XXXXXXXX from MkdirTemp) with a deterministic "oci-layout" so
// that two builds with identical image content but different temp-dir suffixes produce
// the same tree hash. It is passed as the normalizeRel callback to
// checksumTreeNormalized for the p2 checksum.
func normalizeOCILayoutPrefix(rel string) string {
	idx := strings.IndexByte(rel, '/')
	var top string
	if idx >= 0 {
		top = rel[:idx]
	} else {
		top = rel
	}
	if strings.HasPrefix(top, ociLayoutDirPrefix) && top != normalizedOCILayoutPrefix {
		if idx >= 0 {
			return normalizedOCILayoutPrefix + rel[idx:]
		}
		return normalizedOCILayoutPrefix
	}
	return rel
}

// digestManifestNormRule is the normalization rule identifier recorded in the
// checksum manifest to document the content normalization applied to digests.json
// before computing its standalone checksum. A verifier must normalize the
// ociLayoutPath field to "oci-layout" before hashing to reproduce the value.
const digestManifestNormRule = "content:digests-json:oci-layout-path"

// buildChecksumManifest constructs the ChecksumManifest for the given mode.
// install-only records p1 + p2; self-contained also records p3. The partition set follows
// the profile so identical manifests produce identical checksums, supporting the
// repeatability goal.
func buildChecksumManifest(mode Mode, isoChecksum, p2Checksum, p3Checksum, digestManifestChecksum string) *ChecksumManifest {
	partitions := []PartitionChecksum{
		{Label: checksumLabelP1, Kind: kindISO, SHA256: isoChecksum},
		{Label: labelIBIImages, Kind: kindOCILayout, SHA256: p2Checksum},
	}
	if mode == ModeSelfContained && p3Checksum != "" {
		partitions = append(partitions, PartitionChecksum{
			Label: labelClusterConfig, Kind: kindConfigTree, SHA256: p3Checksum,
		})
	}
	normalizations := []string{ociLayoutNormalizationRule}
	if digestManifestChecksum != "" {
		normalizations = append(normalizations, digestManifestNormRule)
	}
	return &ChecksumManifest{
		Version:              checksumManifestVersion,
		Algorithm:            checksumAlgorithm,
		Excludes:             []string{checksumManifestFileName, digestManifestFileName},
		Normalizations:       normalizations,
		DigestManifestSHA256: digestManifestChecksum,
		Partitions:           partitions,
	}
}

// checksumDigestManifest computes a normalized SHA-256 of the on-media digests.json
// file in the given staging root. It normalizes the ociLayoutPath field (replacing
// the ephemeral oci-* temp directory name with "oci-layout") so the checksum is
// deterministic across builds with different MkdirTemp suffixes. Returns an empty
// string if digests.json does not exist in the staging root.
func checksumDigestManifest(stagingRoot string) (string, error) {
	digestPath := filepath.Join(stagingRoot, digestManifestFileName)
	data, err := os.ReadFile(filepath.Clean(digestPath))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("reading %s for checksum: %w", digestPath, err)
	}

	// Parse the JSON to normalize the ociLayoutPath field.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", fmt.Errorf("parsing %s for normalization: %w", digestPath, err)
	}

	// Normalize ociLayoutPath: replace oci-* with the deterministic prefix.
	if layoutRaw, ok := raw["ociLayoutPath"]; ok {
		var layoutPath string
		if err := json.Unmarshal(layoutRaw, &layoutPath); err == nil {
			if strings.HasPrefix(layoutPath, ociLayoutDirPrefix) && layoutPath != normalizedOCILayoutPrefix {
				normalized, nerr := json.Marshal(normalizedOCILayoutPrefix)
				if nerr != nil {
					return "", fmt.Errorf("re-encoding normalized ociLayoutPath: %w", nerr)
				}
				raw["ociLayoutPath"] = json.RawMessage(normalized)
			}
		}
	}

	// Re-marshal with sorted keys for determinism. json.Marshal on a map sorts keys.
	normalizedData, err := json.Marshal(raw)
	if err != nil {
		return "", fmt.Errorf("re-marshaling normalized %s: %w", digestPath, err)
	}

	return hashBytes(normalizedData), nil
}

// marshalChecksumManifest serializes the ChecksumManifest to deterministic JSON (sorted
// keys via the struct field order, which is fixed). The output uses json.MarshalIndent
// for human readability.
func marshalChecksumManifest(m *ChecksumManifest) ([]byte, error) {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshaling checksum manifest: %w", err)
	}
	// Append a trailing newline for POSIX text-file compliance.
	data = append(data, '\n')
	return data, nil
}

// computeAndWriteChecksums computes per-partition checksums and writes the manifest to
// both the beside-output path and the staging root (which will be copied onto the
// ibi-images partition beside digests.json). It is called from assembleMedia after
// all immutable partition content is staged but before the partitions are created.
//
// Parameters:
//   - mode: the manifest profile (install-only or self-contained)
//   - isoPath: the customized live ISO path (p1 content)
//   - stagingRoot: the ibi-images staging directory (p2 content)
//   - p3Root: the rendered config tree (p3 content; empty for install-only)
//   - outputPath: the --output .img path (checksums file written beside it)
func computeAndWriteChecksums(log *logrus.Logger, mode Mode, isoPath, stagingRoot, p3Root, outputPath string) error {
	log.Info("create-usb: computing per-partition checksums for media integrity manifest")

	// p1: SHA-256 of the ISO image file.
	isoChecksum, err := checksumFile(isoPath)
	if err != nil {
		return fmt.Errorf("computing p1 (live ISO) checksum: %w", err)
	}
	log.Infof("create-usb: p1 (live-iso) checksum: %s", isoChecksum)

	// p2: deterministic content checksum of the OCI-layout tree in the staging root.
	// The checksum manifest (media.checksums.json) and the digest manifest (digests.json)
	// are excluded from the tree hash — the former to avoid a self-referential digest,
	// the latter because it contains the ephemeral OCI-layout directory name from
	// MkdirTemp (its integrity is covered by DigestManifestSHA256 instead).
	// The OCI-layout directory prefix (oci-XXXXXXXX) is normalized to "oci-layout" before
	// hashing so two builds with identical content produce the same digest. A verifier
	// must call checksumTreeNormalized(mount, normalizeOCILayoutPrefix, manifest.Excludes...)
	// to reproduce this value.
	p2Checksum, err := checksumTreeNormalized(stagingRoot, normalizeOCILayoutPrefix,
		checksumManifestFileName, digestManifestFileName)
	if err != nil {
		return fmt.Errorf("computing p2 (ibi-images) checksum: %w", err)
	}
	log.Infof("create-usb: p2 (ibi-images) checksum: %s", p2Checksum)

	// digests.json: compute a separate normalized checksum so the central digest
	// manifest is integrity-checked despite its exclusion from the p2 tree hash.
	// The normalization replaces the ephemeral ociLayoutPath value (oci-XXXXX from
	// MkdirTemp) with the deterministic "oci-layout" before hashing, so two builds
	// with identical image content produce the same checksum.
	digestManifestChecksum, err := checksumDigestManifest(stagingRoot)
	if err != nil {
		// Not fatal — digests.json may legitimately be absent in test setups.
		log.WithError(err).Warn("create-usb: could not compute digest manifest checksum")
		digestManifestChecksum = ""
	} else if digestManifestChecksum != "" {
		log.Infof("create-usb: digests.json normalized checksum: %s", digestManifestChecksum)
	}

	// p3: self-contained only — deterministic content checksum of the config tree.
	// The same excludes and normalizations are applied for consistency with the
	// manifest's global rules, even though they are typically no-ops for p3.
	var p3Checksum string
	if mode == ModeSelfContained && p3Root != "" {
		p3Checksum, err = checksumTreeNormalized(p3Root, normalizeOCILayoutPrefix,
			checksumManifestFileName, digestManifestFileName)
		if err != nil {
			return fmt.Errorf("computing p3 (cluster-config) checksum: %w", err)
		}
		log.Infof("create-usb: p3 (cluster-config) checksum: %s", p3Checksum)
	}

	manifest := buildChecksumManifest(mode, isoChecksum, p2Checksum, p3Checksum, digestManifestChecksum)
	data, err := marshalChecksumManifest(manifest)
	if err != nil {
		return err
	}

	// Write to the staging root (beside digests.json) so it ends up on the ibi-images
	// partition when copyStagedIBIImages copies the staged tree.
	onMediaPath := filepath.Join(stagingRoot, checksumManifestFileName)
	if _, err := publishFile(onMediaPath, data, true); err != nil {
		return fmt.Errorf("writing on-media checksum manifest to %s: %w", onMediaPath, err)
	}
	log.Infof("create-usb: wrote on-media checksum manifest to %s", onMediaPath)

	// Write beside the output for build-side / CI auditing (best-effort, same as
	// <output>.digests.json).
	besidePath := outputPath + checksumManifestSuffix
	if _, err := publishFile(besidePath, data, false); err != nil {
		log.WithError(err).WithField("path", besidePath).
			Warn("failed to write audit-only beside-output checksum manifest copy")
	} else {
		log.Infof("create-usb: wrote beside-output checksum manifest to %s", besidePath)
	}

	return nil
}
