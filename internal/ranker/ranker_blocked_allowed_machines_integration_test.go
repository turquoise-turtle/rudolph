//go:build integration

package ranker_test

// Blocked and Allowed tie-break (owner approved, 2026-12-04): among binaries with the same Count, the one run on more
// Macs says more about the fleet than one Mac running it in a loop, so the first 100 rows of the Blocked and Allowed
// lists (the ones with Machines) are ordered by Count (highest first), then Machines (highest first), then FileSHA256.
// Which 500 binaries make a list is unchanged (Count, then FileSHA256), no row moves into or out of the first 100, and
// rows past 100 keep Count then FileSHA256. The unknown lists keep their own order.

import (
	"fmt"
	"testing"

	"github.com/airbnb/rudolph/internal/testutil/ddblocal"
)

// kindCounter writes a day counter for binary i that counts n executions as the given kind, Blocked or Allowed.
func kindCounter(t *testing.T, kind string, i, n int) {
	t.Helper()
	switch kind {
	case "Blocked":
		counter(t, 0, i, n, 0, fmt.Sprintf("bin%d", i))
	case "Allowed":
		counter(t, 0, i, 0, n, fmt.Sprintf("bin%d", i))
	default:
		t.Fatalf("kindCounter: unexpected kind %q", kind)
	}
}

func markers(t *testing.T, i, macs int) {
	t.Helper()
	for m := 0; m < macs; m++ {
		marker(t, i, fmt.Sprintf("MAC-%03d", m), 0)
	}
}

func TestRanker_BlockedAndAllowedTiesOrderedByMachines(t *testing.T) {
	for _, kind := range []string{"Blocked", "Allowed"} {
		t.Run(kind, func(t *testing.T) {
			ddblocal.Reset(t)
			// Equal count: binary 2 runs on more Macs, so it ranks first although its SHA-256 sorts after binary 1's.
			kindCounter(t, kind, 1, 10)
			markers(t, 1, 1)
			kindCounter(t, kind, 2, 10)
			markers(t, 2, 3)
			// Equal count and equal Macs: SHA-256 decides.
			kindCounter(t, kind, 3, 5)
			markers(t, 3, 2)
			kindCounter(t, kind, 4, 5)
			markers(t, 4, 2)
			// A higher count still beats more Macs.
			kindCounter(t, kind, 5, 20)
			markers(t, 5, 1)
			kindCounter(t, kind, 6, 4)
			markers(t, 6, 5)
			run(t, now)

			want := "5:20/1 2:10/3 1:10/1 3:5/2 4:5/2 6:4/5"
			for _, window := range []int{1, 7, 90} {
				if got := summary(list(t, kind, window)); got != want {
					t.Errorf("%s %d days: %s, want %s (count, then Macs, then SHA)", kind, window, got, want)
				}
			}
		})
	}
}

// A tie group that straddles row 100: the reorder stays inside the first 100 rows, so a binary past row 100 with more
// Macs does not move in, and rows past 100 keep count then SHA-256.
func TestRanker_BlockedAndAllowedTieAcrossRowHundred(t *testing.T) {
	for _, kind := range []string{"Blocked", "Allowed"} {
		t.Run(kind, func(t *testing.T) {
			ddblocal.Reset(t)
			for i := 1; i <= 150; i++ {
				n := 1
				switch {
				case i <= 95:
					n = 1000 - i
				case i <= 110:
					n = 10 // ranks 96 to 110, across row 100
				}
				kindCounter(t, kind, i, n)
				marker(t, i, "MAC-000", 0)
			}
			for _, m := range []string{"MAC-001", "MAC-002"} {
				marker(t, 99, m, 0) // inside the first 100: moves to the head of its tie group
			}
			for _, m := range []string{"MAC-001", "MAC-002", "MAC-003", "MAC-004", "MAC-005"} {
				marker(t, 110, m, 0) // past row 100: stays there whatever its Macs
				marker(t, 150, m, 0)
			}
			run(t, now)

			rows := list(t, kind, 1)
			if len(rows) != 150 {
				t.Fatalf("%d rows, want 150", len(rows))
			}
			var want []int
			for i := 1; i <= 95; i++ {
				want = append(want, i)
			}
			want = append(want, 99, 96, 97, 98, 100)
			for i := 101; i <= 150; i++ {
				want = append(want, i)
			}
			for i, r := range rows {
				if got := mustIndex(r.SHA); got != want[i] {
					t.Errorf("%s row %d is binary %d (count %d, %d Macs), want binary %d", kind, i+1, got, r.Count, r.Machines, want[i])
				}
			}
			if rows[95].Machines != 3 {
				t.Errorf("%s row 96 has %d Macs, want binary 99's 3", kind, rows[95].Machines)
			}
			for i := 100; i < len(rows); i++ {
				if rows[i].Machines != 0 {
					t.Errorf("%s row %d has Machines %d; rows past 100 have none", kind, i+1, rows[i].Machines)
				}
			}
		})
	}
}

// The unknown lists keep their order (no global rule first, then Macs, then count, then SHA-256) while Blocked, built
// from the same counters, now breaks count ties by Macs.
func TestRanker_UnknownOrderUnchangedByBlockedTieBreak(t *testing.T) {
	ddblocal.Reset(t)
	unknownCounter(t, 0, 1, 10, 0, "one")
	markers(t, 1, 1)
	unknownCounter(t, 0, 2, 10, 0, "two")
	markers(t, 2, 3)
	unknownCounter(t, 0, 3, 50, 0, "three")
	markers(t, 3, 1)
	unknownCounter(t, 0, 4, 5, 0, "four")
	markers(t, 4, 4)
	runWithStore(t)

	for _, kind := range []string{"Unknown", "UnknownBlocked"} {
		if got, want := usummary(unknownList(t, kind, 1)), "4:5/4 2:10/3 3:50/1 1:10/1"; got != want {
			t.Errorf("%s 1 day: %s, want %s (Macs, then count, then SHA)", kind, got, want)
		}
	}
	if got, want := usummary(unknownList(t, "Blocked", 1)), "3:50/1 2:10/3 1:10/1 4:5/4"; got != want {
		t.Errorf("Blocked 1 day: %s, want %s (count, then Macs, then SHA)", got, want)
	}
}
