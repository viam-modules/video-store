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

func TestScaledGigabytes(t *testing.T) {
	const gb = int64(1024 * 1024 * 1024)
	test.That(t, scaledGigabytes(5, 0.5), test.ShouldEqual, 5*gb/2)
	test.That(t, scaledGigabytes(1, 0.5), test.ShouldEqual, gb/2)
	test.That(t, scaledGigabytes(1, 1.1), test.ShouldBeGreaterThan, gb)
	test.That(t, scaledGigabytes(0, 0.5), test.ShouldEqual, 0)
}

func TestFallbackReason(t *testing.T) {
	const gb = int64(1024 * 1024 * 1024)
	const overSize, diskLow = "over 1.1x its size limit", "under 0.5x min_free_gb"

	sizeOnly := fallbackReason(12*gb, 11*gb, 10*gb, 2*gb)
	test.That(t, sizeOnly, test.ShouldContainSubstring, overSize)
	test.That(t, sizeOnly, test.ShouldNotContainSubstring, diskLow)

	diskOnly := fallbackReason(5*gb, 11*gb, 1*gb, 2*gb)
	test.That(t, diskOnly, test.ShouldContainSubstring, diskLow)
	test.That(t, diskOnly, test.ShouldNotContainSubstring, overSize)

	both := fallbackReason(12*gb, 11*gb, 1*gb, 2*gb)
	test.That(t, both, test.ShouldContainSubstring, overSize)
	test.That(t, both, test.ShouldContainSubstring, diskLow)

	notChecked := fallbackReason(12*gb, 11*gb, -1, 2*gb)
	test.That(t, notChecked, test.ShouldNotContainSubstring, "free")
}
