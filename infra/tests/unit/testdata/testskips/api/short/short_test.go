package short

import "testing"

// A fixture: a skip under testing.Short is allowed.
func TestShort(t *testing.T) {
	if testing.Short() {
		t.Skip("long")
	}
}
