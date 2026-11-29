package cluster

import "testing"

func TestLockKeysCoverRadiusAndAreSortedAndDeduplicated(t *testing.T) {
	// Far from cell edges, a 3 km radius stays inside one 0.1° cell.
	if got := lockKeys("erosion", 13.05, 80.25, 3000); len(got) != 1 {
		t.Fatalf("interior point: want 1 cell, got %d", len(got))
	}
	// On a cell corner, the circle touches 4 cells.
	got := lockKeys("erosion", 13.1, 80.3, 3000)
	if len(got) != 4 {
		t.Fatalf("corner point: want 4 cells, got %d", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i-1] >= got[i] {
			t.Fatal("keys must be strictly sorted (deadlock-free lock order)")
		}
	}
}

func TestNeighbouringReportsShareALockCell(t *testing.T) {
	// Two reports 2 km apart on either side of a cell boundary must contend
	// on at least one common lock; otherwise both could create incidents.
	a := lockKeys("coastal_flooding", 13.0, 80.291, 3000)
	b := lockKeys("coastal_flooding", 13.0, 80.309, 3000)
	shared := false
	for _, x := range a {
		for _, y := range b {
			if x == y {
				shared = true
			}
		}
	}
	if !shared {
		t.Fatal("nearby reports across a cell boundary must share a lock")
	}
}

func TestLocksArePerHazard(t *testing.T) {
	if lockKeys("erosion", 13.05, 80.25, 3000)[0] == lockKeys("abnormal_waves", 13.05, 80.25, 3000)[0] {
		t.Fatal("different hazards cluster independently and must not contend")
	}
}
