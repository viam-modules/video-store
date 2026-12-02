package videostore

import (
	"testing"

	"go.viam.com/test"
)

func TestFallbackBytesToFree(t *testing.T) {
	const gb = int64(1024 * 1024 * 1024)
	testCases := []struct {
		name                                          string
		storageSize, storageLimit, freeBytes, minFree int64
		expected                                      int64
	}{
		{"under the size limit and disk not low", 5 * gb, 11 * gb, 10 * gb, 2 * gb, 0},
		{"over the size limit", 12 * gb, 11 * gb, 10 * gb, 2 * gb, 1 * gb},
		{"disk low while under the size limit", 5 * gb, 11 * gb, 1 * gb, 2 * gb, 1 * gb},
		{"takes the larger of the two", 12 * gb, 11 * gb, 0, 2 * gb, 2 * gb},
		{"free space unknown", 5 * gb, 11 * gb, -1, 2 * gb, 0},
		{"min free space turned off", 5 * gb, 11 * gb, 0, 0, 0},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := fallbackBytesToFree(tc.storageSize, tc.storageLimit, tc.freeBytes, tc.minFree)
			test.That(t, got, test.ShouldEqual, tc.expected)
		})
	}
}
