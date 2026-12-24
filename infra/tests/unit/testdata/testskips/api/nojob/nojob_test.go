package nojob

import (
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/servicetest"
)

// A fixture: a service no step provides.
func TestNoJob(t *testing.T) { _ = servicetest.Address(t, servicetest.Gitea, "GITEA_TEST_URL") }
