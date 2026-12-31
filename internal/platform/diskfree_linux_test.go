package platform

import (
	"testing"

	"golang.org/x/sys/unix"
)

// A Mac's folder bound into a container has blocks of 4 KiB and asks for
// transfers of 1 MiB: its disk is not 256 times as large for that.
func TestSpaceOfCountsInFragments(t *testing.T) {
	st := unix.Statfs_t{Bsize: 1 << 20, Frsize: 4096, Blocks: 120_699_413, Bavail: 17_427_023}
	if total, free := spaceOf(&st); total != 494_384_795_648 || free != 71_381_086_208 {
		t.Errorf("total %d, free %d; want 494384795648 and 71381086208", total, free)
	}
	st.Bsize, st.Frsize = 4096, 0
	if total, _ := spaceOf(&st); total != 494_384_795_648 {
		t.Errorf("without Frsize: total %d, want 494384795648", total)
	}
}
