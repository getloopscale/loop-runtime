package bare

import "testing"

// A fixture: a bare skip.

func TestBare(t *testing.T) {
	if true {
		t.Skip("no database")
	}
}
