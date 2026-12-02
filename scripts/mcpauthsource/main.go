// Command mcpauthsource writes or checks internal/mcpauth/SOURCE, the record that lets every
// copy of the package detect a local edit. Run it through `make mcpauth-source`.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
	commit := flag.String("commit", "", "commit recorded in SOURCE (write mode)")
	check := flag.Bool("check", false, "fail unless SOURCE matches the current tree")

	flag.Parse()

	if err := run(*dir, *prefix, *commit, *check); err != nil {
		fmt.Fprintln(os.Stderr, "mcpauthsource:", err)
		os.Exit(1)
	}
}

func run(dir, prefix, commit string, check bool) error {
	if prefix == "" {
		return errors.New("-prefix is required")
	}

	tree, err := mcpauth.TreeHash(os.DirFS(dir), prefix)
	if err != nil {
		return err
	}

	path := filepath.Join(dir, sourceName)
	if check {
		data, err := os.ReadFile(path) //nolint:gosec // path is the SOURCE file inside the directory chosen by the developer running make
		if err != nil {
			return err
		}

		if !strings.Contains("\n"+string(data), "\ntree "+tree+"\n") {
			return fmt.Errorf("%s does not match the current tree (%s): run `make mcpauth-source` and commit", path, tree)
		}

		return nil
	}

	if commit == "" {
		return errors.New("-commit is required")
	}

	return os.WriteFile(path, []byte(fmt.Sprintf("commit %s\ntree %s\n", commit, tree)), filePerm)
}
