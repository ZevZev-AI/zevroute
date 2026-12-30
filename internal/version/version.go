// Package version reports the build's version. Release builds set Version
// with the linker:
//
//	go build -ldflags "-X github.com/ZevZev-AI/zevroute/internal/version.Version=v0.1.0" ./cmd/zevroute
//
// A build without the flag reports the module version when it was installed
// with `go install ...@vX.Y.Z`, and "dev" otherwise.
package version

import "runtime/debug"

// Version is set at link time; empty means "work it out from build info".
var Version = ""

// String returns the version of this build.
func String() string {
	if Version != "" {
		return Version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}
