package camera

import (
	"testing"
	"time"

	"github.com/viam-modules/video-store/videostore"
	"github.com/viam-modules/video-store/videostore/indexer"
	vsutils "github.com/viam-modules/video-store/videostore/utils"
	"go.viam.com/test"
)

func TestStatusResponse(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	stateWithVideoEnding := func(ends ...time.Time) *videostore.StorageState {
		state := &videostore.StorageState{
			StorageLimitGB:           100,
			DeviceStorageRemainingGB: 250.5,
			StoragePath:              "/video",
		}
		state.VideoRanges.StorageUsedBytes = 2 * vsutils.Gigabyte
		for _, end := range ends {
			state.VideoRanges.Ranges = append(state.VideoRanges.Ranges, indexer.VideoRange{Start: end.Add(-time.Hour), End: end})
		}
		return state
	}

	t.Run("recording when the newest video ended recently", func(t *testing.T) {
		status := StatusResponse(stateWithVideoEnding(now.Add(-24*time.Hour), now.Add(-20*time.Second)), now)
		test.That(t, status["recording"], test.ShouldBeTrue)
		test.That(t, status["last_video_end"], test.ShouldEqual, "2026-12-02_11-59-40Z")
		test.That(t, status["seconds_since_last_video"], test.ShouldEqual, 20.0)
	})

	t.Run("not recording when the newest video is old", func(t *testing.T) {
		status := StatusResponse(stateWithVideoEnding(now.Add(-10*time.Minute)), now)
		test.That(t, status["recording"], test.ShouldBeFalse)
		test.That(t, status["seconds_since_last_video"], test.ShouldEqual, 600.0)
	})

	t.Run("uses the newest range whatever the order", func(t *testing.T) {
		status := StatusResponse(stateWithVideoEnding(now.Add(-20*time.Second), now.Add(-24*time.Hour)), now)
		test.That(t, status["recording"], test.ShouldBeTrue)
	})

	t.Run("not recording with no stored video", func(t *testing.T) {
		status := StatusResponse(stateWithVideoEnding(), now)
		test.That(t, status["recording"], test.ShouldBeFalse)
		_, hasLastVideoEnd := status["last_video_end"]
		test.That(t, hasLastVideoEnd, test.ShouldBeFalse)
		_, hasSeconds := status["seconds_since_last_video"]
		test.That(t, hasSeconds, test.ShouldBeFalse)
	})

	t.Run("reports disk usage", func(t *testing.T) {
		status := StatusResponse(stateWithVideoEnding(now), now)
		test.That(t, status["disk_usage"], test.ShouldResemble, map[string]interface{}{
			"storage_used_gb":             2.0,
			"storage_limit_gb":            100.0,
			"device_storage_remaining_gb": 250.5,
			"storage_path":                "/video",
		})
	})
}

func TestToSaveCommand(t *testing.T) {
	t.Run("valid command without tags", func(t *testing.T) {
		command := map[string]interface{}{
			"from":     "2024-09-06_15-00-33",
			"to":       "2024-09-06_15-01-33",
			"metadata": "test-metadata",
			"async":    true,
		}

		req, err := ToSaveCommand(command)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, req, test.ShouldNotBeNil)
		test.That(t, req.Metadata, test.ShouldEqual, "test-metadata")
		test.That(t, req.Async, test.ShouldBeTrue)
		test.That(t, req.Tags, test.ShouldBeNil)
	})

	t.Run("valid command with tags", func(t *testing.T) {
		command := map[string]interface{}{
			"from": "2024-09-06_15-00-33",
			"to":   "2024-09-06_15-01-33",
			"tags": []interface{}{"location", "quality"},
		}

		req, err := ToSaveCommand(command)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, req, test.ShouldNotBeNil)
		test.That(t, req.Tags, test.ShouldResemble, []string{"location", "quality"})
	})

	t.Run("valid command with string slice tags", func(t *testing.T) {
		command := map[string]interface{}{
			"from": "2024-09-06_15-00-33",
			"to":   "2024-09-06_15-01-33",
			"tags": []string{"location", "quality"},
		}

		req, err := ToSaveCommand(command)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, req, test.ShouldNotBeNil)
		test.That(t, req.Tags, test.ShouldResemble, []string{"location", "quality"})
	})

	t.Run("valid command with empty tags array", func(t *testing.T) {
		command := map[string]interface{}{
			"from": "2024-09-06_15-00-33",
			"to":   "2024-09-06_15-01-33",
			"tags": []interface{}{},
		}

		req, err := ToSaveCommand(command)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, req, test.ShouldNotBeNil)
		test.That(t, len(req.Tags), test.ShouldEqual, 0)
	})

	t.Run("valid command with tags but no metadata", func(t *testing.T) {
		command := map[string]interface{}{
			"from": "2024-09-06_15-00-33",
			"to":   "2024-09-06_15-01-33",
			"tags": []interface{}{"location", "quality"},
		}

		req, err := ToSaveCommand(command)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, req, test.ShouldNotBeNil)
		test.That(t, req.Tags, test.ShouldResemble, []string{"location", "quality"})
		test.That(t, req.Metadata, test.ShouldEqual, "")
	})

	t.Run("invalid tags - non-string element", func(t *testing.T) {
		command := map[string]interface{}{
			"from": "2024-09-06_15-00-33",
			"to":   "2024-09-06_15-01-33",
			"tags": []interface{}{"location", 123, "quality"},
		}

		req, err := ToSaveCommand(command)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldEqual, "tag at index 1 is not a string")
		test.That(t, req, test.ShouldBeNil)
	})

	t.Run("invalid tags - not an array", func(t *testing.T) {
		command := map[string]interface{}{
			"from": "2024-09-06_15-00-33",
			"to":   "2024-09-06_15-01-33",
			"tags": "location",
		}

		req, err := ToSaveCommand(command)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldEqual, "tags must be an array of strings")
		test.That(t, req, test.ShouldBeNil)
	})

	t.Run("missing from timestamp", func(t *testing.T) {
		command := map[string]interface{}{
			"to": "2024-09-06_15-01-33",
		}

		req, err := ToSaveCommand(command)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldEqual, "from timestamp not found")
		test.That(t, req, test.ShouldBeNil)
	})

	t.Run("missing to timestamp", func(t *testing.T) {
		command := map[string]interface{}{
			"from": "2024-09-06_15-00-33",
		}

		req, err := ToSaveCommand(command)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldEqual, "to timestamp not found")
		test.That(t, req, test.ShouldBeNil)
	})
}

func TestToFetchCommand(t *testing.T) {
	t.Run("valid command", func(t *testing.T) {
		command := map[string]interface{}{
			"from": "2024-09-06_15-00-33",
			"to":   "2024-09-06_15-01-33",
		}

		req, err := ToFetchCommand(command)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, req, test.ShouldNotBeNil)
		test.That(t, req.Container, test.ShouldEqual, videostore.ContainerDefault)
	})

	t.Run("valid command with container format", func(t *testing.T) {
		command := map[string]interface{}{
			"from":      "2024-09-06_15-00-33",
			"to":        "2024-09-06_15-01-33",
			"container": "fmp4",
		}

		req, err := ToFetchCommand(command)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, req, test.ShouldNotBeNil)
		test.That(t, req.Container, test.ShouldEqual, videostore.ContainerFMP4)
	})
}

func TestParseTimeRange(t *testing.T) {
	t.Run("valid time range", func(t *testing.T) {
		command := map[string]interface{}{
			"from": "2024-09-06_15-00-33",
			"to":   "2024-09-06_15-01-33",
		}

		from, to, err := parseTimeRange(command)
		test.That(t, err, test.ShouldBeNil)

		expectedFrom, _ := vsutils.ParseDateTimeString("2024-09-06_15-00-33")
		expectedTo, _ := vsutils.ParseDateTimeString("2024-09-06_15-01-33")
		test.That(t, from.Equal(expectedFrom), test.ShouldBeTrue)
		test.That(t, to.Equal(expectedTo), test.ShouldBeTrue)
	})

	t.Run("invalid from format", func(t *testing.T) {
		command := map[string]interface{}{
			"from": "invalid",
			"to":   "2024-09-06_15-01-33",
		}

		_, _, err := parseTimeRange(command)
		test.That(t, err, test.ShouldNotBeNil)
	})

	t.Run("missing from", func(t *testing.T) {
		command := map[string]interface{}{
			"to": "2024-09-06_15-01-33",
		}

		_, _, err := parseTimeRange(command)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldEqual, "from timestamp not found")
	})

	t.Run("missing to", func(t *testing.T) {
		command := map[string]interface{}{
			"from": "2024-09-06_15-00-33",
		}

		_, _, err := parseTimeRange(command)
		test.That(t, err, test.ShouldNotBeNil)
		test.That(t, err.Error(), test.ShouldEqual, "to timestamp not found")
	})
}
