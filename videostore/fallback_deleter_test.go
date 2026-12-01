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
		{name: "under the size limit and disk not low", storageSize: 5 * gb, storageLimit: 11 * gb, freeBytes: 10 * gb, minFree: 2 * gb, expected: 0},
		{name: "over the size limit", storageSize: 12 * gb, storageLimit: 11 * gb, freeBytes: 10 * gb, minFree: 2 * gb, expected: 1 * gb},
		{name: "disk low while under the size limit", storageSize: 5 * gb, storageLimit: 11 * gb, freeBytes: 1 * gb, minFree: 2 * gb, expected: 1 * gb},
		{name: "takes the larger of the two", storageSize: 12 * gb, storageLimit: 11 * gb, freeBytes: 0, minFree: 2 * gb, expected: 2 * gb},
		{name: "free space unknown", storageSize: 5 * gb, storageLimit: 11 * gb, freeBytes: -1, minFree: 2 * gb, expected: 0},
		{name: "min free space turned off", storageSize: 5 * gb, storageLimit: 11 * gb, freeBytes: 0, minFree: 0, expected: 0},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := fallbackBytesToFree(tc.storageSize, tc.storageLimit, tc.freeBytes, tc.minFree)
			test.That(t, got, test.ShouldEqual, tc.expected)
		})
	}
}
