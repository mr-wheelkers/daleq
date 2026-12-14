package disks

import "testing"

func TestLow(t *testing.T) {
	for _, c := range []struct {
		free, total uint64
		low         bool
	}{{10e9, 490e9, true}, {60e9, 2000e9, false}, {52e9, 490e9, false}, {5e9, 30e9, false}, {2e9, 30e9, true}, {0, 0, false}} {
		if got := low(c.free, c.total) != ""; got != c.low {
			t.Errorf("%v of %v: %v", c.free, c.total, got)
		}
	}
}

func TestListHasTheUsersDisk(t *testing.T) {
	list := List()
	if len(list) == 0 || list[0].Total == 0 {
		t.Fatalf("%+v", list)
	}
}
