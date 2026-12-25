package othersvc

import (
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/servicetest"
)

// A fixture: a step runs this package, but it provides postgres, not gitea.
func TestOtherService(t *testing.T) { _ = servicetest.Address(t, servicetest.Gitea, "GITEA_TEST_URL") }
