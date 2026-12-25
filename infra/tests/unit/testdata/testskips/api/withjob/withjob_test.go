package withjob

import (
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/servicetest"
)

// A fixture: a service a step provides.
func TestWithJob(t *testing.T) { _ = servicetest.Address(t, servicetest.Postgres, "DATABASE_URL") }
