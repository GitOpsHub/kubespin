package version

import (
	"runtime"
	"strings"
	"testing"
)

func TestString(t *testing.T) {
	origVersion, origCommit, origBuildDate := Version, Commit, BuildDate
	t.Cleanup(func() {
		Version, Commit, BuildDate = origVersion, origCommit, origBuildDate
	})

	Version = "v1.2.3"
	Commit = "abc1234"
	BuildDate = "2026-01-02T03:04:05Z"

	got := String()
	for _, want := range []string{
		"kubespin v1.2.3",
		"commit abc1234",
		"built 2026-01-02T03:04:05Z",
		runtime.GOOS + "/" + runtime.GOARCH,
		runtime.Version(),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("String() = %q, want substring %q", got, want)
		}
	}
}
