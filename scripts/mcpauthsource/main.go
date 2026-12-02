// Command mcpauthsource writes internal/mcpauth/SOURCE, the record that lets every
// copy of the package detect a local edit. Run it through `make mcpauth-source`.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/samber/google-contacts-mcp/internal/mcpauth"
)

const (
	// sourceName is the record file inside the package directory.
	sourceName = "SOURCE"
	// filePerm is the mode of the written record.
	filePerm = 0o644
)

func main() {
	dir := flag.String("dir", "internal/mcpauth", "package directory")
	prefix := flag.String("prefix", "", "this module's import path for the package")
	commit := flag.String("commit", "", "commit recorded in SOURCE")

	flag.Parse()

	if err := run(*dir, *prefix, *commit); err != nil {
		fmt.Fprintln(os.Stderr, "mcpauthsource:", err)
		os.Exit(1)
	}
}

func run(dir, prefix, commit string) error {
	if prefix == "" {
		return errors.New("-prefix is required")
	}

	tree, err := mcpauth.TreeHash(os.DirFS(dir), prefix)
	if err != nil {
		return err
	}

	if commit == "" {
		return errors.New("-commit is required")
	}

	return os.WriteFile(filepath.Join(dir, sourceName), []byte(fmt.Sprintf("commit %s\ntree %s\n", commit, tree)), filePerm)
}
