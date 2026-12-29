package undeclared

import (
	"context"
	"os/exec"
	"testing"
)

type harness struct{}

func (harness) start() { _ = exec.CommandContext(context.Background(), "docker", "run").Run() }

func TestThroughAMethod(t *testing.T) { harness{}.start() }

func TestLooksUpTheBinary(t *testing.T) { _, _ = exec.LookPath("docker") }
