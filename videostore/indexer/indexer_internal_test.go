package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	// SQLite driver.
	_ "github.com/mattn/go-sqlite3"
	vsutils "github.com/viam-modules/video-store/videostore/utils"
	"go.viam.com/rdk/logging"
	"go.viam.com/test"
)

// newCleanupTestIndexer returns an indexer whose index holds fileCount small files, oldest first,
// and whose free disk space reads as freeBytes.
func newCleanupTestIndexer(t *testing.T, minFreeGB, fileCount int, freeBytes int64) *Indexer {
	t.Helper()
	const fileSize = 1024
	ctx := context.Background()
	ix := NewIndexer(t.TempDir(), 1, minFreeGB, 30, logging.NewTestLogger(t))
	ix.freeBytes = func(string) (int64, error) { return freeBytes, nil }
	test.That(t, ix.setupDB(ctx), test.ShouldBeNil)
	t.Cleanup(func() { test.That(t, ix.Close(), test.ShouldBeNil) })

	baseTime := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	insert := fmt.Sprintf(
		"INSERT INTO %s (file_name, start_time_unix, duration_ms, size_bytes, width, height, codec) VALUES (?, ?, ?, ?, ?, ?, ?);",
		filesTableName,
	)
	for i := range fileCount {
		start := baseTime.Add(time.Duration(i) * 30 * time.Second)
		name := fmt.Sprintf("%d.mp4", start.Unix())
		test.That(t, os.WriteFile(filepath.Join(ix.storagePath, name), make([]byte, fileSize), 0o600), test.ShouldBeNil)
		_, err := ix.db.ExecContext(ctx, insert, name, start.Unix(), 30000, fileSize, 640, 480, "h264")
		test.That(t, err, test.ShouldBeNil)
	}
	return ix
}

func remainingFileCount(t *testing.T, ix *Indexer) int {
	t.Helper()
	files, err := ix.getFilesAscTime(context.Background())
	test.That(t, err, test.ShouldBeNil)
	return len(files)
}

func TestCleanupDBMinFreeSpace(t *testing.T) {
	ctx := context.Background()

	t.Run("deletes only the oldest file per cycle when the disk is low", func(t *testing.T) {
		ix := newCleanupTestIndexer(t, 5, 4, 1*vsutils.Gigabyte)
		oldest, err := ix.getFilesAscTime(ctx)
		test.That(t, err, test.ShouldBeNil)

		test.That(t, ix.cleanupDB(ctx), test.ShouldBeNil)
		files, err := ix.getFilesAscTime(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, len(files), test.ShouldEqual, 3)
		test.That(t, files[0].FileName, test.ShouldEqual, oldest[1].FileName)

		test.That(t, ix.cleanupDB(ctx), test.ShouldBeNil)
		test.That(t, remainingFileCount(t, ix), test.ShouldEqual, 2)
	})

	t.Run("deletes nothing when the disk has enough free space", func(t *testing.T) {
		ix := newCleanupTestIndexer(t, 5, 4, 5*vsutils.Gigabyte)
		test.That(t, ix.cleanupDB(ctx), test.ShouldBeNil)
		test.That(t, remainingFileCount(t, ix), test.ShouldEqual, 4)
	})

	t.Run("deletes nothing when min free space is turned off", func(t *testing.T) {
		ix := newCleanupTestIndexer(t, 0, 4, 0)
		test.That(t, ix.cleanupDB(ctx), test.ShouldBeNil)
		test.That(t, remainingFileCount(t, ix), test.ShouldEqual, 4)
	})

	t.Run("deletes nothing when free space can't be read", func(t *testing.T) {
		ix := newCleanupTestIndexer(t, 5, 4, 0)
		ix.freeBytes = func(string) (int64, error) { return 0, errors.New("statfs failed") }
		test.That(t, ix.cleanupDB(ctx), test.ShouldBeNil)
		test.That(t, remainingFileCount(t, ix), test.ShouldEqual, 4)
	})

	t.Run("an empty store with a low disk is not an error and does not warn about the size limit", func(t *testing.T) {
		ix := newCleanupTestIndexer(t, 5, 0, 0)
		logger, logs := logging.NewObservedTestLogger(t)
		ix.logger = logger
		test.That(t, ix.cleanupDB(ctx), test.ShouldBeNil)
		test.That(t, ix.cleanupDB(ctx), test.ShouldBeNil)
		test.That(t, logs.FilterMessageSnippet("no indexed files").Len(), test.ShouldEqual, 0)
	})
}

func TestGetVideoRangesFromFiles(t *testing.T) {
	baseTime := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	testCases := []struct {
		name           string
		files          []fileMetadata
		expectedRanges VideoRanges
	}{
		{
			name:           "empty files",
			files:          []fileMetadata{},
			expectedRanges: VideoRanges{},
		},
		{
			name: "zero duration file",
			files: []fileMetadata{
				{FileName: "vid1.mp4", StartTimeUnix: baseTime.Unix(), DurationMs: 0, SizeBytes: 100},
			},
			expectedRanges: VideoRanges{
				StorageUsedBytes: 100,
				TotalDurationMs:  0,
				VideoCount:       1,
				Ranges: []VideoRange{
					{Start: baseTime, End: baseTime},
				},
			},
		},
		{
			name: "multiple slop duration gaps",
			files: []fileMetadata{
				{FileName: "vid1.mp4", StartTimeUnix: baseTime.Unix(), DurationMs: 10000, SizeBytes: 100},
				{FileName: "vid2.mp4", StartTimeUnix: baseTime.Add(20 * time.Second).Unix(), DurationMs: 10000, SizeBytes: 150},
				{FileName: "vid3.mp4", StartTimeUnix: baseTime.Add(40 * time.Second).Unix(), DurationMs: 10000, SizeBytes: 200},
			},
			expectedRanges: VideoRanges{
				StorageUsedBytes: 450,
				TotalDurationMs:  30000,
				VideoCount:       3,
				Ranges: []VideoRange{
					{Start: baseTime, End: baseTime.Add(10 * time.Second)},
					{Start: baseTime.Add(20 * time.Second), End: baseTime.Add(30 * time.Second)},
					{Start: baseTime.Add(40 * time.Second), End: baseTime.Add(50 * time.Second)},
				},
			},
		},
		{
			name: "merge contiguous, gap splits",
			files: []fileMetadata{
				// vid1: 0s-10s
				{FileName: "vid1.mp4", StartTimeUnix: baseTime.Unix(), DurationMs: 10000, SizeBytes: 100},
				// vid2: 10s-20s (contiguous with vid1)
				{FileName: "vid2.mp4", StartTimeUnix: baseTime.Add(10 * time.Second).Unix(), DurationMs: 10000, SizeBytes: 150},
				// vid3: 30s-40s (gap > slopDuration from vid2)
				{FileName: "vid3.mp4", StartTimeUnix: baseTime.Add(30 * time.Second).Unix(), DurationMs: 10000, SizeBytes: 200},
			},
			expectedRanges: VideoRanges{
				StorageUsedBytes: 450,
				TotalDurationMs:  30000,
				VideoCount:       3,
				Ranges: []VideoRange{
					{Start: baseTime, End: baseTime.Add(20 * time.Second)},
					{Start: baseTime.Add(30 * time.Second), End: baseTime.Add(40 * time.Second)},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resultRanges := getVideoRangesFromFiles(tc.files)

			test.That(t, resultRanges.StorageUsedBytes, test.ShouldEqual, tc.expectedRanges.StorageUsedBytes)
			test.That(t, resultRanges.TotalDurationMs, test.ShouldEqual, tc.expectedRanges.TotalDurationMs)
			test.That(t, resultRanges.VideoCount, test.ShouldEqual, tc.expectedRanges.VideoCount)

			test.That(t, len(resultRanges.Ranges), test.ShouldEqual, len(tc.expectedRanges.Ranges))

			for i := range tc.expectedRanges.Ranges {
				expectedR := tc.expectedRanges.Ranges[i]
				actualR := resultRanges.Ranges[i]

				test.That(t, actualR.Start, test.ShouldEqual, expectedR.Start)
				test.That(t, actualR.End, test.ShouldEqual, expectedR.End)
			}
		})
	}
}
