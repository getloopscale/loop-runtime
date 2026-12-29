package declared

import (
	"os/exec"
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/internal/dockertest"
)

func startServer(t *testing.T) { run(t, "run", "-d", "server") }

func run(t *testing.T, args ...string) { _ = exec.Command("docker", args...).Run() }

func TestUsesAServer(t *testing.T) {
	dockertest.Require(t)
	startServer(t)
}

func TestUsesNoDocker(t *testing.T) { _ = exec.Command("git", "status").Run() }
