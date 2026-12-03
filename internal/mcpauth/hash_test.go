package mcpauth

import (
	"bufio"
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

const (
	// sourceFile records the hash of the tree as published by the canonical copy.
	sourceFile = "SOURCE"
	// goModPath is the module file relative to this package directory.
	goModPath = "../../go.mod"
	// packageSuffix is the package path below the module root, identical in every copy.
	packageSuffix = "/internal/mcpauth"
	// fixtureMain and fixtureSub are file names of the in-memory trees in TestTreeHash.
	fixtureMain = "a.go"
	fixtureSub  = "sub/b.go"
)

// modulePrefix returns this copy's import path for the package, read from go.mod so the
// test file stays byte-identical across copies.
func modulePrefix(t *testing.T) string {
	t.Helper()

	data, err := os.ReadFile(goModPath)
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}

	for line := range strings.SplitSeq(string(data), "\n") {
		if path, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.Trim(strings.TrimSpace(path), `"`) + packageSuffix
		}
	}

	t.Fatalf("go.mod has no module line")

	return ""
}

// sourceTree returns the value of the "tree" line of SOURCE.
func sourceTree(t *testing.T) string {
	t.Helper()

	f, err := os.Open(sourceFile)
	if err != nil {
		t.Fatalf("open %s: %v", sourceFile, err)
	}

	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "tree "); ok {
			return strings.TrimSpace(v)
		}
	}

	if err := sc.Err(); err != nil {
		t.Fatalf("read %s: %v", sourceFile, err)
	}

	t.Fatalf("%s has no tree line", sourceFile)

	return ""
}

func TestTreeMatchesSource(t *testing.T) {
	t.Parallel()

	got, err := TreeHash(os.DirFS("."), modulePrefix(t))
	if err != nil {
		t.Fatalf("TreeHash: %v", err)
	}

	if want := sourceTree(t); got != want {
		t.Fatalf("internal/mcpauth was edited in place: edit it in google-contacts-mcp, run make mcpauth-source, then copy it again\n got tree %s\nwant tree %s", got, want)
	}
}

func TestTreeHash(t *testing.T) {
	t.Parallel()

	const prefix = "example.com/m/internal/mcpauth"

	base := fstest.MapFS{
		fixtureMain: {Data: []byte("import \"" + prefix + "/x\"")},
		fixtureSub:  {Data: []byte("b")},
		sourceFile:  {Data: []byte("tree 1")},
	}
	hash := func(fsys fstest.MapFS, p string) string {
		t.Helper()

		h, err := TreeHash(fsys, p)
		if err != nil {
			t.Fatalf("TreeHash: %v", err)
		}

		return h
	}
	want := hash(base, prefix)

	t.Run("SOURCE is excluded", func(t *testing.T) {
		t.Parallel()

		other := fstest.MapFS{fixtureMain: base[fixtureMain], fixtureSub: base[fixtureSub], sourceFile: {Data: []byte("tree 2")}}
		if got := hash(other, prefix); got != want {
			t.Fatalf("hash depends on SOURCE")
		}
	})
	t.Run("prefix is normalised", func(t *testing.T) {
		t.Parallel()

		other := fstest.MapFS{
			fixtureMain: {Data: []byte("import \"other.org/z/internal/mcpauth/x\"")},
			fixtureSub:  base[fixtureSub],
		}
		if got := hash(other, "other.org/z/internal/mcpauth"); got != want {
			t.Fatalf("hash depends on the import prefix")
		}
	})
	t.Run("hidden files and directories are ignored", func(t *testing.T) {
		t.Parallel()

		other := fstest.MapFS{
			fixtureMain:        base[fixtureMain],
			fixtureSub:         base[fixtureSub],
			".DS_Store":        {Data: []byte("finder")},
			"sub/.DS_Store":    {Data: []byte("finder")},
			".idea/workspace":  {Data: []byte("ide")},
			"sub/.hidden/file": {Data: []byte("x")},
		}
		if got := hash(other, prefix); got != want {
			t.Fatalf("hash depends on hidden files")
		}
	})
	t.Run("content change is detected", func(t *testing.T) {
		t.Parallel()

		other := fstest.MapFS{fixtureMain: base[fixtureMain], fixtureSub: {Data: []byte("c")}}
		if got := hash(other, prefix); got == want {
			t.Fatalf("content change not detected")
		}
	})
	t.Run("moving bytes between files is detected", func(t *testing.T) {
		t.Parallel()

		x := fstest.MapFS{"a": {Data: []byte("xy")}, "b": {Data: []byte("z")}}

		y := fstest.MapFS{"a": {Data: []byte("x")}, "b": {Data: []byte("yz")}}
		if hash(x, prefix) == hash(y, prefix) {
			t.Fatalf("framing is ambiguous")
		}
	})
	t.Run("rename is detected", func(t *testing.T) {
		t.Parallel()

		other := fstest.MapFS{fixtureMain: base[fixtureMain], "sub/c.go": base[fixtureSub]}
		if got := hash(other, prefix); got == want {
			t.Fatalf("rename not detected")
		}
	})
}
