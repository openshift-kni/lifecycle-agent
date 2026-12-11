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
)

// Partition kind identifiers for the checksum manifest.
const (
	kindISO        = "iso"
	kindOCILayout  = "oci-layout"
	kindConfigTree = "config-tree"
)

// ChecksumManifest is the versioned per-partition checksum manifest for media integrity
// and build repeatability. It records one entry per immutable partition; the writable
// ibi-status (p4) partition is deliberately excluded.
type ChecksumManifest struct {
	// Version is the schema version; currently 1.
	Version int `json:"version"`
	// Algorithm is the hash algorithm used (always "sha256").
	Algorithm string `json:"algorithm"`
	// Excludes lists file names excluded from tree-based checksums so a verifier knows
	// to skip them when re-computing the hash. The checksum manifest itself is always
	// excluded from the p2 hash to avoid a self-referential digest.
	Excludes []string `json:"excludes,omitempty"`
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

// checksumTree computes a deterministic SHA-256 content checksum of a directory tree.
// It walks the tree in lexicographic order, hashing each non-directory entry's relative
// path and content into a single running hash. The resulting digest is stable across
// cosmetic filesystem-metadata differences (timestamps, ownership, inode layout) and
// depends only on the file paths and content — the properties that matter for
// repeatability.
//
// Each entry is framed as [path \x00 content \x00] (with a null-byte separator between
// the relative path and the content, and a null-byte terminator after the content) so
// that distinct tree structures produce distinct hash inputs — e.g. a file named "ab"
// with content "cd" is never confused with a file named "a" containing "bcd".
//
// Symlinks are hashed by their target path (not followed), so the checksum captures
// the link structure faithfully without chasing external references.
//
// The optional excludeNames parameter specifies base file names to skip during the
// walk. This is used to exclude the checksum manifest itself from the p2 hash so a
// verifier re-computing the tree hash on the mounted partition gets the same value.
func checksumTree(root string, excludeNames ...string) (string, error) {
	excludeSet := make(map[string]struct{}, len(excludeNames))
	for _, name := range excludeNames {
		excludeSet[name] = struct{}{}
	}
	// Collect all entries first, then sort for determinism. filepath.WalkDir returns
	// entries in lexical order within each directory, but we sort the full relative
	// paths to guarantee a stable global order regardless of platform.
	type entry struct {
		rel  string
		path string
		info fs.DirEntry
	}
	var entries []entry
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if _, excluded := excludeSet[d.Name()]; excluded {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return fmt.Errorf("computing relative path for %q: %w", path, rerr)
		}
		entries = append(entries, entry{rel: rel, path: path, info: d})
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("walking tree %q for checksum: %w", root, err)
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })

	h := sha256.New()
	for _, e := range entries {
		// Hash the relative path so two trees with identical content under different
		// roots produce the same checksum. Use '/' as separator for cross-platform
		// determinism. A null byte separates the path from the content so distinct
		// tree structures are never ambiguous (see function doc).
		normalizedRel := filepath.ToSlash(e.rel)
		if _, werr := h.Write([]byte(normalizedRel)); werr != nil {
			return "", fmt.Errorf("hashing path %q: %w", e.rel, werr)
		}
		if _, werr := h.Write([]byte{0}); werr != nil {
			return "", fmt.Errorf("writing path separator for %q: %w", e.rel, werr)
		}

		// Symlinks: hash the target path instead of following the link.
		if e.info.Type()&os.ModeSymlink != 0 {
			target, lerr := os.Readlink(e.path)
			if lerr != nil {
				return "", fmt.Errorf("reading symlink %q: %w", e.path, lerr)
			}
			if _, werr := h.Write([]byte(target)); werr != nil {
				return "", fmt.Errorf("hashing symlink target for %q: %w", e.rel, werr)
			}
			if _, werr := h.Write([]byte{0}); werr != nil {
				return "", fmt.Errorf("writing content terminator for %q: %w", e.rel, werr)
			}
			continue
		}

		// Regular files: stream content into the hash.
		f, ferr := os.Open(filepath.Clean(e.path))
		if ferr != nil {
			return "", fmt.Errorf("opening %q for checksum: %w", e.path, ferr)
		}
		if _, cerr := io.Copy(h, f); cerr != nil {
			_ = f.Close()
			return "", fmt.Errorf("reading %q for checksum: %w", e.path, cerr)
		}
		_ = f.Close()
		if _, werr := h.Write([]byte{0}); werr != nil {
			return "", fmt.Errorf("writing content terminator for %q: %w", e.rel, werr)
		}
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// buildChecksumManifest constructs the ChecksumManifest for the given mode.
// install-only records p1 + p2; self-contained also records p3. The partition set follows
// the profile so identical manifests produce identical checksums, supporting the
// repeatability goal.
func buildChecksumManifest(mode Mode, isoChecksum, p2Checksum, p3Checksum string) *ChecksumManifest {
	partitions := []PartitionChecksum{
		{Label: "p1", Kind: kindISO, SHA256: isoChecksum},
		{Label: labelIBIImages, Kind: kindOCILayout, SHA256: p2Checksum},
	}
	if mode == ModeSelfContained && p3Checksum != "" {
		partitions = append(partitions, PartitionChecksum{
			Label: labelClusterConfig, Kind: kindConfigTree, SHA256: p3Checksum,
		})
	}
	return &ChecksumManifest{
		Version:    checksumManifestVersion,
		Algorithm:  checksumAlgorithm,
		Excludes:   []string{checksumManifestFileName},
		Partitions: partitions,
	}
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
	// The checksum manifest itself (media.checksums.json) is excluded from the hash so a
	// verifier re-computing the tree hash on the mounted partition gets the same value —
	// otherwise the manifest would be self-referential. A verifier must call
	// checksumTree(mount, "media.checksums.json") to reproduce this value.
	p2Checksum, err := checksumTree(stagingRoot, checksumManifestFileName)
	if err != nil {
		return fmt.Errorf("computing p2 (ibi-images) checksum: %w", err)
	}
	log.Infof("create-usb: p2 (ibi-images) checksum: %s", p2Checksum)

	// p3: self-contained only — deterministic content checksum of the config tree.
	var p3Checksum string
	if mode == ModeSelfContained && p3Root != "" {
		p3Checksum, err = checksumTree(p3Root)
		if err != nil {
			return fmt.Errorf("computing p3 (cluster-config) checksum: %w", err)
		}
		log.Infof("create-usb: p3 (cluster-config) checksum: %s", p3Checksum)
	}

	manifest := buildChecksumManifest(mode, isoChecksum, p2Checksum, p3Checksum)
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
