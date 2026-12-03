package main

import (
	"runtime/debug"
	"testing"

	"github.com/samber/google-contacts-mcp/internal/config"
)

// testRevision is a full 40-character commit hash.
const testRevision = "0123456789abcdef0123456789abcdef01234567"

func TestResolveVersion_FallbackOrder(t *testing.T) {
	t.Parallel()

	vcs := func(modified string) []debug.BuildSetting {
		return []debug.BuildSetting{{Key: "vcs.revision", Value: testRevision}, {Key: "vcs.modified", Value: modified}}
	}

	cases := []struct {
		name    string
		stamped string
		info    *debug.BuildInfo
		ok      bool
		want    string
	}{
		{name: "ldflag wins", stamped: "v1.2.3", info: &debug.BuildInfo{Main: debug.Module{Version: "v9.9.9"}}, ok: true, want: "v1.2.3"},
		{name: "module version", info: &debug.BuildInfo{Main: debug.Module{Version: "v1.4.0"}, Settings: vcs("false")}, ok: true, want: "v1.4.0"},
		{name: "devel uses the revision", info: &debug.BuildInfo{Main: debug.Module{Version: develVersion}, Settings: vcs("false")}, ok: true, want: "0123456789ab"},
		{name: "empty module version uses the revision", info: &debug.BuildInfo{Settings: vcs("false")}, ok: true, want: "0123456789ab"},
		{name: "modified tree", info: &debug.BuildInfo{Main: debug.Module{Version: develVersion}, Settings: vcs("true")}, ok: true, want: "0123456789ab-dirty"},
		{name: "short revision kept whole", info: &debug.BuildInfo{Main: debug.Module{Version: develVersion}, Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "abc123"}}}, ok: true, want: "abc123"},
		{name: "devel without vcs", info: &debug.BuildInfo{Main: debug.Module{Version: develVersion}}, ok: true, want: "dev"},
		{name: "no build info", ok: false, want: "dev"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := resolveVersion(tc.stamped, func() (*debug.BuildInfo, bool) { return tc.info, tc.ok })
			if got != tc.want {
				t.Errorf("resolveVersion = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUserAgent_NamesBinaryAndVersion(t *testing.T) {
	t.Parallel()

	if got, want := userAgent(), "google-contacts-mcp/"+buildVersion(); got != want {
		t.Errorf("userAgent() = %q, want %q", got, want)
	}
}

func TestGoogleConfig_SendsUserAgent(t *testing.T) {
	t.Parallel()

	if got := googleConfig(config.Config{GoogleClientID: "id"}); got.UserAgent != userAgent() || got.ClientID != "id" {
		t.Errorf("googleConfig = %+v, want ClientID id and UserAgent %q", got, userAgent())
	}
}
