package stale

import (
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/internal/dockertest"
)

func TestDeclaresButRunsNothing(t *testing.T) { dockertest.Require(t) }
