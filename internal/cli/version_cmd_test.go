package cli

import (
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

func TestDescribeBuild(t *testing.T) {
	const sha = "e9f2b0396be4d549d98a457aa0ef49b95aea3e07"
	platform := "platform: " + runtime.GOOS + "/" + runtime.GOARCH
	stamped := func(modified string) *debug.BuildInfo {
		return &debug.BuildInfo{
			GoVersion: "go1.26.11",
			Main:      debug.Module{Version: "v0.0.0-20261126000850-e9f2b0396be4"},
			Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: sha},
				{Key: "vcs.modified", Value: modified},
			},
		}
	}

	tests := []struct {
		name     string
		override string
		info     *debug.BuildInfo
		want     []string
	}{
		{
			name: "clean checkout",
			info: stamped("false"),
			want: []string{"syncd v0.0.0-20261126000850-e9f2b0396be4", "revision: " + sha + " (clean)", "go: go1.26.11", platform},
		},
		{
			name: "dirty checkout",
			info: stamped("true"),
			want: []string{"syncd v0.0.0-20261126000850-e9f2b0396be4", "revision: " + sha + " (dirty)", "go: go1.26.11", platform},
		},
		{
			name:     "ldflags override",
			override: "v1.2.3",
			info:     stamped("false"),
			want:     []string{"syncd v1.2.3", "revision: " + sha + " (clean)", "go: go1.26.11", platform},
		},
		{
			// go run, go test, or a build from a source tarball.
			name: "no VCS stamp",
			info: &debug.BuildInfo{GoVersion: "go1.26.11", Main: debug.Module{Version: "(devel)"}},
			want: []string{"syncd (devel)", "revision: unknown", "go: go1.26.11", platform},
		},
		{
			name: "no build info",
			want: []string{"syncd (devel)", "revision: unknown", "go: " + runtime.Version(), platform},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := describeBuild(tt.override, tt.info)
			if want := strings.Join(tt.want, "\n") + "\n"; got != want {
				t.Errorf("describeBuild:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// Both spellings must print the same report, and nothing else.
func TestVersionCommandAndFlag(t *testing.T) {
	info, _ := debug.ReadBuildInfo()
	want := describeBuild(version, info)
	for _, arg := range []string{"version", "--version"} {
		t.Run(arg, func(t *testing.T) {
			got, err := executeRoot(t, arg)
			if err != nil {
				t.Fatalf("syncd %s: %v", arg, err)
			}
			if got != want {
				t.Errorf("syncd %s printed:\n%s\nwant:\n%s", arg, got, want)
			}
		})
	}
}
