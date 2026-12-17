// Package pluginbuild compiles the example plugins for tests.
package pluginbuild

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

var (
	once sync.Once
	path string
	err  error
	out  []byte
)

// Envelope returns the path of examples/plugins/envelope built for wasip1.
func Envelope(t testing.TB) string {
	t.Helper()
	once.Do(func() {
		_, file, _, _ := runtime.Caller(0)
		root := filepath.Join(filepath.Dir(file), "..", "..")
		dir, e := os.MkdirTemp("", "zr-plugin-")
		if e != nil {
			err = e
			return
		}
		path = filepath.Join(dir, "envelope.wasm")
		cmd := exec.Command("go", "build", "-buildmode=c-shared", "-o", path, "./examples/plugins/envelope")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
		out, err = cmd.CombinedOutput()
	})
	if err != nil {
		t.Fatalf("build example plugin: %v\n%s", err, out)
	}
	return path
}
