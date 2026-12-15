package testkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/cli"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit/fakearia2"
)

// EnvManager, set to "1", makes a test binary that calls MaybeRunManager act
// as the manager's command line.
const EnvManager = "ADM_RUN_MANAGER"

// MaybeRunManager runs the manager instead of the tests when EnvManager is
// set. Call it first thing in TestMain, next to fakearia2.MaybeRunAria2c.
func MaybeRunManager() {
	if os.Getenv(EnvManager) == "1" {
		os.Exit(cli.Run(os.Args[1:]))
	}
}

// Aria2cShim is a path named fake_aria2c that runs this test binary as the
// fake aria2c, for aria2.binary in managed mode. The name matters: the
// supervisor knows an aria2c by its command line.
func Aria2cShim(t testing.TB, dir string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	shim := filepath.Join(dir, fakearia2.ShimName)
	if err := os.Symlink(self, shim); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	return shim
}

// ManagerCmd is the manager as a child process of this test binary.
func ManagerCmd(args ...string) *exec.Cmd {
	self, _ := os.Executable()
	cmd := exec.Command(self, args...)
	cmd.Env = append(os.Environ(), EnvManager+"=1")
	return cmd
}
