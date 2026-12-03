package mcpauth

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io/fs"
	"strings"
)

const (
	// treeSourceFile holds the recorded hash; it cannot be part of its own input.
	treeSourceFile = "SOURCE"
	// normalizedPrefix replaces the module-specific import prefix so that every copy of the
	// package hashes identically.
	normalizedPrefix = "MCPAUTH_PREFIX"
	// hiddenPrefix marks files and directories (.DS_Store, editor folders) that are local
	// artefacts: they are neither hashed nor copied into another repository.
	hiddenPrefix = "."
)

// TreeHash returns the hex SHA-256 of every file below root (SOURCE and hidden entries
// excluded), visited in fs.WalkDir order: lexical within each directory, depth first, so the
// order is deterministic and identical in every copy. importPrefix, this copy's import path for the package, is replaced by a
// fixed token so copies that differ only by that prefix share one hash. Paths and contents
// are length-prefixed so bytes cannot move between files without changing the hash.
func TreeHash(root fs.FS, importPrefix string) (string, error) {
	h := sha256.New()
	prefix := []byte(importPrefix)
	token := []byte(normalizedPrefix)

	err := fs.WalkDir(root, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if path != "." && strings.HasPrefix(d.Name(), hiddenPrefix) {
			if d.IsDir() {
				return fs.SkipDir
			}

			return nil
		}

		if d.IsDir() || path == treeSourceFile {
			return nil
		}

		data, err := fs.ReadFile(root, path)
		if err != nil {
			return err
		}

		if len(prefix) > 0 {
			data = bytes.ReplaceAll(data, prefix, token)
		}

		writeFramed(h, []byte(path))
		writeFramed(h, data)

		return nil
	})
	if err != nil {
		return "", fmt.Errorf("hash tree: %w", err)
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// hashWriter is the subset of hash.Hash that writeFramed needs.
type hashWriter interface {
	Write(p []byte) (int, error)
}

// writeFramed writes a length prefix followed by b. hash.Hash.Write never returns an error.
func writeFramed(w hashWriter, b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	_, _ = w.Write(n[:])
	_, _ = w.Write(b)
}
