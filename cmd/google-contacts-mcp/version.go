package main

import "runtime/debug"

// version is set at build time with -ldflags "-X main.version=<v>" (make
// build does). Empty falls back to the build info: see resolveVersion.
var version string

const (
	// binaryName names this program in the User-Agent sent to Google.
	binaryName = "google-contacts-mcp"
	// develVersion is the main module version Go records for a build without
	// a usable VCS version (go build -buildvcs=false, go run): it names no release.
	develVersion = "(devel)"
	// settingVCSRevision and settingVCSModified are the build settings Go
	// records from git: the commit hash, and "true" when the tree had changes.
	settingVCSRevision = "vcs.revision"
	settingVCSModified = "vcs.modified"
	// shortRevisionLen keeps a commit hash unique in practice and short in logs.
	shortRevisionLen = 12
	// dirtySuffix marks a build from a tree with uncommitted changes.
	dirtySuffix = "-dirty"
	// fallbackVersion names a build that carries no version information at all.
	fallbackVersion = "dev"
)

// buildVersion returns this binary's version, printed by the version command
// and sent to Google and to MCP clients.
func buildVersion() string {
	return resolveVersion(version, debug.ReadBuildInfo)
}

// userAgent identifies this binary and its version to Google, never a user.
func userAgent() string {
	return binaryName + "/" + buildVersion()
}

// resolveVersion returns stamped when set; otherwise the main module version
// unless it is (devel); otherwise the VCS revision, cut to shortRevisionLen
// and suffixed with dirtySuffix for a modified tree; otherwise fallbackVersion.
func resolveVersion(stamped string, readBuildInfo func() (*debug.BuildInfo, bool)) string {
	if stamped != "" {
		return stamped
	}

	info, ok := readBuildInfo()
	if !ok || info == nil {
		return fallbackVersion
	}

	if v := info.Main.Version; v != "" && v != develVersion {
		return v
	}

	var revision string

	modified := false

	for _, s := range info.Settings {
		switch s.Key {
		case settingVCSRevision:
			revision = s.Value
		case settingVCSModified:
			modified = s.Value == "true"
		}
	}

	if revision == "" {
		return fallbackVersion
	}

	if len(revision) > shortRevisionLen {
		revision = revision[:shortRevisionLen]
	}

	if modified {
		revision += dirtySuffix
	}

	return revision
}
