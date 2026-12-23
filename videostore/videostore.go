// Package videostore contains the implementation of the video storage camera component.
package videostore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/viam-modules/video-store/videostore/indexer"
	vsutils "github.com/viam-modules/video-store/videostore/utils"
	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/video"
	rutils "go.viam.com/rdk/utils"
	"go.viam.com/rdk/utils/diskusage"
	"go.viam.com/utils"
)

// Model is the model for the video storage camera component.
var Model = resource.ModelNamespace("viam").WithFamily("video").WithModel("storage")

const (
	// Constant values for the video storage camera component.
	fallbackDeletionLimitMultiplier = 1.1
	fallbackMinFreeMultiplier       = 0.5
	fallbackDeleterIntervalMinutes  = 10 // minutes
	segmentSeconds                  = 30 // seconds
	videoFormat                     = "mp4"

	retryIntervalSeconds = 1         // seconds
	asyncTimeoutSeconds  = 60        // seconds
	streamingChunkSize   = 1024 * 64 // bytes

	uploadDirPermissions = 0o750 // directory permissions for upload paths
)

var (
	tempPath                    = os.TempDir()
	windowsTmpStoragePathPrefix = filepath.Join(os.TempDir(), "viam", "video-storage")
)

var presets = map[string]struct{}{
	"ultrafast": {},
	"superfast": {},
	"veryfast":  {},
	"faster":    {},
	"fast":      {},
	"medium":    {},
	"slow":      {},
	"slower":    {},
	"veryslow":  {},
}

type videostore struct {
	latestFrame *atomic.Value
	typ         SourceType
	config      Config
	logger      logging.Logger

	workers *utils.StoppableWorkers

	rawSegmenter *RawSegmenter
	concater     *concater

	renameWorker *utils.StoppableWorkers
	indexer      *indexer.Indexer

	// Frame polling only: unix nanoseconds of the last frame read from the camera (0 before the
	// first), and the error from the most recent read if it failed.
	lastFrameUnixNano atomic.Int64
	lastFrameErr      atomic.Pointer[string]
}

// SourceState describes the live source a VideoStore records from.
type SourceState struct {
	Type SourceType
	// CameraName is the camera frames are polled from. Empty for RTP stores, which are handed
	// packets and do not know where they come from.
	CameraName string
	// LastFrameTime is when the last frame or RTP packet arrived. Zero if none has.
	LastFrameTime time.Time
	// LastError is the error from the most recent attempt to read a frame, if it failed.
	// Always empty for RTP stores.
	LastError string
}

// SourceStateProvider is implemented by the video stores this package creates. It is separate
// from VideoStore so that existing implementations of that interface keep compiling.
type SourceStateProvider interface {
	SourceState() SourceState
}

func (vs *videostore) SourceState() SourceState {
	state := SourceState{Type: vs.typ}
	var lastFrameUnixNano int64
	switch vs.typ {
	case SourceTypeFrame:
		if vs.config.FramePoller.Camera != nil {
			state.CameraName = vs.config.FramePoller.Camera.Name().Name
		}
		lastFrameUnixNano = vs.lastFrameUnixNano.Load()
		if lastErr := vs.lastFrameErr.Load(); lastErr != nil {
			state.LastError = *lastErr
		}
	case SourceTypeRTP:
		if vs.rawSegmenter != nil {
			lastFrameUnixNano = vs.rawSegmenter.lastPacketUnixNano.Load()
		}
	case SourceTypeUnknown, SourceTypeReadOnly:
	}
	if lastFrameUnixNano != 0 {
		state.LastFrameTime = time.Unix(0, lastFrameUnixNano)
	}
	return state
}

// frameReadFailed logs a failed frame read with log and records it for SourceState.
func (vs *videostore) frameReadFailed(log func(args ...interface{}), msg string) {
	log(msg)
	vs.lastFrameErr.Store(&msg)
	vs.clearLatestFrame()
}

// VideoStore stores video and provides APIs to request the stored video.
type VideoStore interface {
	Fetch(ctx context.Context, r *FetchRequest) (*FetchResponse, error)
	FetchStream(ctx context.Context, r *FetchRequest, emit func(video.Chunk) error) error
	Save(ctx context.Context, r *SaveRequest) (*SaveResponse, error)
	Close()
	GetStorageState(ctx context.Context) (*StorageState, error)
}

// CodecType repreasents a codec.
type CodecType int

const (
	// CodecTypeUnknown is an invalid type.
	CodecTypeUnknown CodecType = iota
	// CodecTypeH264 represents h264 codec.
	CodecTypeH264
	// CodecTypeH265 represents h265 codec.
	CodecTypeH265
)

func (t CodecType) String() string {
	switch t {
	case CodecTypeUnknown:
		return "CodecTypeUnknown"
	case CodecTypeH264:
		return "CodecTypeH264"
	case CodecTypeH265:
		return "CodecTypeH265"
	default:
		return "CodecTypeUnknown"
	}
}

// RTPVideoStore stores video derived from RTP packets and provides APIs to request the stored video.
type RTPVideoStore interface {
	VideoStore
	Segmenter() *RawSegmenter
}

// SaveRequest is the request to the Save method.
type SaveRequest struct {
	From     time.Time
	To       time.Time
	Metadata string
	Async    bool
	Tags     []string // list of tags for data_manager
}

// SaveResponse is the response to the Save method.
type SaveResponse struct {
	Filename string
}

// Validate returns an error if the SaveRequest is invalid.
func (r *SaveRequest) Validate() error {
	if r.From.After(r.To) {
		return errors.New("'from' timestamp is after 'to' timestamp")
	}
	if r.To.After(time.Now()) {
		return errors.New("'to' timestamp is in the future")
	}
	// Validate tags
	for i, tag := range r.Tags {
		if tag == "" {
			return fmt.Errorf("tag at index %d is empty", i)
		}
		// Ensure tag doesn't contain path separators or directory traversal
		if tag != filepath.Base(tag) {
			return fmt.Errorf("tag at index %d is invalid", i)
		}
	}
	return nil
}

// FetchRequest is the request to the Fetch method.
type FetchRequest struct {
	From      time.Time
	To        time.Time
	Container ContainerFormat
}

// FetchResponse is the resonse to the Fetch method.
type FetchResponse struct {
	Video []byte
}

// Validate returns an error if the FetchRequest is invalid.
func (r *FetchRequest) Validate() error {
	if r.From.After(r.To) {
		return errors.New("'from' timestamp is after 'to' timestamp")
	}
	return nil
}

// StorageState summarizes the state of the stored video segments and storage config info.
type StorageState struct {
	VideoRanges              indexer.VideoRanges
	StorageLimitGB           int
	DeviceStorageRemainingGB float64
	StoragePath              string
}

// NewFramePollingVideoStore returns a VideoStore that stores video it encoded from polling frames from a camera.Camera.
func NewFramePollingVideoStore(ctx context.Context, config Config, logger logging.Logger) (VideoStore, error) {
	if config.Type != SourceTypeFrame {
		return nil, fmt.Errorf("config type must be %s", SourceTypeFrame)
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}

	vs := &videostore{
		latestFrame:  &atomic.Value{},
		typ:          config.Type,
		logger:       logger,
		config:       config,
		workers:      utils.NewBackgroundStoppableWorkers(),
		renameWorker: utils.NewBackgroundStoppableWorkers(),
	}
	if err := vsutils.CreateDir(config.Storage.StoragePath); err != nil {
		return nil, err
	}
	if err := vsutils.CreateDir(vs.config.Storage.UploadPath); err != nil {
		return nil, err
	}
	var directStoragePath string
	var renamer *renamer
	if runtime.GOOS == "windows" {
		var err error
		directStoragePath, renamer, err = setupWindowsStoragePath(logger, config.Storage.StoragePath, config.Name)
		if err != nil {
			return nil, err
		}
	} else {
		directStoragePath = config.Storage.StoragePath
	}

	// Create concater to handle concatenation of video clips when requested.
	concater, err := newConcater(
		config.Storage.StoragePath,
		config.Storage.UploadPath,
		logger,
	)
	if err != nil {
		return nil, err
	}
	vs.concater = concater

	encoder, err := newEncoder(
		vs.config.Encoder,
		vs.config.FramePoller.Framerate,
		directStoragePath,
		logger,
	)
	if err != nil {
		return nil, err
	}

	if err := encoder.initialize(); err != nil {
		logger.Warnf("encoder init failed: %s", err.Error())
		return nil, err
	}

	if renamer != nil {
		vs.renameWorker.Add(renamer.processSegments)
	}

	vs.indexer = indexer.NewIndexer(config.Storage.StoragePath, config.Storage.SizeGB, config.Storage.MinFreeGB, segmentSeconds, logger)
	if err := vs.indexer.Start(ctx); err != nil {
		return nil, fmt.Errorf("failed to start indexer: %w", err)
	}

	vs.workers.Add(func(ctx context.Context) {
		vs.fetchFrames(
			ctx,
			config.FramePoller)
	})
	vs.workers.Add(func(ctx context.Context) {
		vs.processFrames(
			ctx,
			config.FramePoller.Framerate,
			encoder)
	})
	vs.workers.Add(vs.fallbackDeleter)

	return vs, nil
}

// NewReadOnlyVideoStore returns a VideoStore that can return stored video but doesn't create new video segements.
func NewReadOnlyVideoStore(ctx context.Context, config Config, logger logging.Logger) (VideoStore, error) {
	if config.Type != SourceTypeReadOnly {
		return nil, fmt.Errorf("config type must be %s", SourceTypeReadOnly)
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}

	if err := vsutils.CreateDir(config.Storage.StoragePath); err != nil {
		return nil, err
	}
	if err := vsutils.CreateDir(config.Storage.UploadPath); err != nil {
		return nil, err
	}

	concater, err := newConcater(
		config.Storage.StoragePath,
		config.Storage.UploadPath,
		logger,
	)
	if err != nil {
		return nil, err
	}

	indexer := indexer.NewIndexer(config.Storage.StoragePath, config.Storage.SizeGB, config.Storage.MinFreeGB, segmentSeconds, logger)
	if err := indexer.Start(ctx); err != nil {
		return nil, fmt.Errorf("failed to start indexer: %w", err)
	}

	vs := &videostore{
		typ:      config.Type,
		concater: concater,
		indexer:  indexer,
		logger:   logger,
		config:   config,
		workers:  utils.NewBackgroundStoppableWorkers(),
	}

	return vs, nil
}

// NewRTPVideoStore returns a VideoStore that stores video it receives from the caller.
func NewRTPVideoStore(ctx context.Context, config Config, logger logging.Logger) (RTPVideoStore, error) {
	if config.Type != SourceTypeRTP {
		return nil, fmt.Errorf("config type must be %s", SourceTypeRTP)
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}

	if err := vsutils.CreateDir(config.Storage.StoragePath); err != nil {
		return nil, err
	}
	if err := vsutils.CreateDir(config.Storage.UploadPath); err != nil {
		return nil, err
	}

	var directStoragePath string
	var renamer *renamer
	if runtime.GOOS == "windows" {
		var err error
		directStoragePath, renamer, err = setupWindowsStoragePath(logger, config.Storage.StoragePath, config.Name)
		if err != nil {
			return nil, err
		}
	} else {
		directStoragePath = config.Storage.StoragePath
	}

	concater, err := newConcater(
		config.Storage.StoragePath,
		config.Storage.UploadPath,
		logger,
	)
	if err != nil {
		return nil, err
	}

	rawSegmenter, err := newRawSegmenter(
		directStoragePath,
		logger,
	)
	if err != nil {
		return nil, err
	}

	indexer := indexer.NewIndexer(config.Storage.StoragePath, config.Storage.SizeGB, config.Storage.MinFreeGB, segmentSeconds, logger)
	if err := indexer.Start(ctx); err != nil {
		return nil, fmt.Errorf("failed to start indexer: %w", err)
	}

	vs := &videostore{
		typ:          config.Type,
		concater:     concater,
		rawSegmenter: rawSegmenter,
		indexer:      indexer,
		logger:       logger,
		config:       config,
		workers:      utils.NewBackgroundStoppableWorkers(),
		renameWorker: utils.NewBackgroundStoppableWorkers(),
	}
	vs.workers.Add(vs.fallbackDeleter)

	if renamer != nil {
		vs.renameWorker.Add(renamer.processSegments)
	}

	return vs, nil
}

func (vs *videostore) Segmenter() *RawSegmenter {
	return vs.rawSegmenter
}

func (vs *videostore) Fetch(_ context.Context, r *FetchRequest) (*FetchResponse, error) {
	// Convert incoming local times to UTC for consistent timestamp handling
	// All internal operations and segmenter timestamps are in UTC
	r.From = r.From.UTC()
	r.To = r.To.UTC()
	if err := r.Validate(); err != nil {
		return nil, err
	}
	vs.logger.Debug("fetch command received and validated")
	fetchFilePath := vsutils.GenerateOutputFilePath(
		vs.config.Storage.OutputFileNamePrefix,
		r.From,
		"",
		tempPath,
		nil)

	// Always attempt to remove the concat file after the operation.
	// This handles error cases in Concat where it fails in the middle
	// of writing.
	defer func() {
		if _, statErr := os.Stat(fetchFilePath); os.IsNotExist(statErr) {
			vs.logger.Debugf("temporary file (%s) does not exist, skipping removal", fetchFilePath)
			return
		}
		if err := os.Remove(fetchFilePath); err != nil {
			vs.logger.Warnf("failed to delete temporary file (%s): %v", fetchFilePath, err)
		}
	}()
	if err := vs.concater.ConcatWithFormat(r.From, r.To, fetchFilePath, r.Container); err != nil {
		vs.logger.Error("failed to concat files ", err)
		return nil, err
	}
	videoBytes, err := vsutils.ReadVideoFile(fetchFilePath)
	if err != nil {
		return nil, err
	}
	return &FetchResponse{Video: videoBytes}, nil
}

func (vs *videostore) FetchStream(ctx context.Context, r *FetchRequest, emit func(video.Chunk) error) error {
	// Convert incoming local times to UTC for consistent timestamp handling
	// All internal operations and segmenter timestamps are in UTC
	r.From = r.From.UTC()
	r.To = r.To.UTC()
	if err := r.Validate(); err != nil {
		return err
	}
	vs.logger.Debugf("fetch stream request validated: from=%s to=%s", r.From.Format(time.RFC3339), r.To.Format(time.RFC3339))

	fetchFilePath := vsutils.GenerateOutputFilePath(
		vs.config.Storage.OutputFileNamePrefix,
		r.From,
		"",
		tempPath,
		nil)

	// Always attempt to remove the concat file after the operation.
	// This handles error cases in Concat where it fails in the middle
	// of writing.
	defer func() {
		if _, statErr := os.Stat(fetchFilePath); os.IsNotExist(statErr) {
			vs.logger.Debugf("temporary file (%s) does not exist, skipping removal", fetchFilePath)
			return
		}
		if err := os.Remove(fetchFilePath); err != nil {
			vs.logger.Warnf("failed to delete temporary file (%s): %v", fetchFilePath, err)
		}
	}()
	if err := vs.concater.ConcatWithFormat(r.From, r.To, fetchFilePath, r.Container); err != nil {
		vs.logger.Error("failed to concat files ", err)
		return err
	}
	// #nosec G304 - fetchFilePath is generated internally and not user-controlled.
	file, err := os.Open(fetchFilePath)
	if err != nil {
		return err
	}
	defer file.Close()

	buf := make([]byte, streamingChunkSize)
	for {
		select {
		case <-ctx.Done():
			vs.logger.Debug("FetchStream cancelled via context")
			return ctx.Err()
		default:
		}
		// Read uses an internal file offset that the OS/kernel maintains
		// for that open file descriptor. We don't need to manage it ourselves.
		n, readErr := file.Read(buf)
		if n > 0 {
			// Copy before emitting: buf is reused each iteration, so passing
			// buf[:n] directly would let the next file.Read overwrite the
			// backing array before an async consumer (e.g. gRPC server
			// goroutine) finishes reading the bytes.
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			if emitErr := emit(
				video.Chunk{
					Data:      chunk,
					Container: r.Container.String(),
				}); emitErr != nil {
				return emitErr
			}
		}
		if readErr != nil {
			// EOF is expected when we finish reading the file.
			if errors.Is(readErr, io.EOF) {
				vs.logger.Debug("completed streaming video file")
				break
			}
			return readErr
		}
	}
	return nil
}

func (vs *videostore) Save(_ context.Context, r *SaveRequest) (*SaveResponse, error) {
	// Convert incoming local times to UTC for consistent timestamp handling
	// All internal operations and segmenter timestamps are in UTC
	r.From = r.From.UTC()
	r.To = r.To.UTC()
	if err := r.Validate(); err != nil {
		return nil, err
	}
	vs.logger.Debug("save command received and validated")
	uploadFilePath := vsutils.GenerateOutputFilePath(
		vs.config.Storage.OutputFileNamePrefix,
		r.From,
		r.Metadata,
		vs.config.Storage.UploadPath,
		r.Tags,
	)
	uploadFileName := filepath.Base(uploadFilePath)
	if r.Async {
		vs.logger.Debug("running save command asynchronously")
		vs.workers.Add(func(ctx context.Context) {
			vs.asyncSave(ctx, r.From, r.To, uploadFilePath)
		})
		return &SaveResponse{Filename: uploadFileName}, nil
	}

	// Create tag subdirectories if needed
	if err := os.MkdirAll(filepath.Dir(uploadFilePath), uploadDirPermissions); err != nil {
		vs.logger.Error("failed to create upload directory ", err)
		return nil, err
	}

	if err := vs.concater.Concat(r.From, r.To, uploadFilePath); err != nil {
		vs.logger.Error("failed to concat files ", err)
		return nil, err
	}
	return &SaveResponse{Filename: uploadFileName}, nil
}

// clearLatestFrame sets the latest frame atomic to a nil byte slice.
// Useful to remove stale frames when underlying cam is unhealthy.
func (vs *videostore) clearLatestFrame() {
	if frame := vs.latestFrame.Load(); frame != nil {
		vs.latestFrame.Store([]byte(nil))
	}
}

// pickImage selects the image to feed into the encoder from a non-empty
// Images() response. If sourceName is empty the response must contain exactly
// one image; otherwise the image with a matching SourceName wins.
//
// filterSourceNames passed to camera.Images() is a hint to the upstream
// camera; not every implementation honors it. Matching by SourceName here
// keeps a camera that ignores the filter (and returns all its sources) from
// silently feeding the wrong stream into the video store.
func pickImage(images []camera.NamedImage, sourceName string) (camera.NamedImage, error) {
	if sourceName == "" {
		if len(images) > 1 {
			return camera.NamedImage{}, fmt.Errorf(
				"received %d images; set source_name in the config to select one", len(images))
		}
		return images[0], nil
	}
	for _, ni := range images {
		if ni.SourceName == sourceName {
			return ni, nil
		}
	}
	return camera.NamedImage{}, fmt.Errorf("no image with source_name %q", sourceName)
}

func (vs *videostore) fetchFrames(ctx context.Context, framePoller FramePollerConfig,
) {
	frameInterval := time.Second / time.Duration(framePoller.Framerate)
	ticker := time.NewTicker(frameInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var filter []string
			if framePoller.SourceName != "" {
				filter = []string{framePoller.SourceName}
			}
			namedImages, _, err := framePoller.Camera.Images(ctx, filter, nil)
			if err != nil {
				vs.frameReadFailed(vs.logger.Warn, fmt.Sprintf("failed to get images from camera %s: %v", framePoller.Camera.Name(), err))
				time.Sleep(retryIntervalSeconds * time.Second)
				continue
			}

			if len(namedImages) == 0 {
				vs.frameReadFailed(vs.logger.Error, fmt.Sprintf("no images received from camera %s", framePoller.Camera.Name()))
				time.Sleep(retryIntervalSeconds * time.Second)
				continue
			}

			namedImage, err := pickImage(namedImages, framePoller.SourceName)
			if err != nil {
				vs.frameReadFailed(vs.logger.Error, fmt.Sprintf("camera %s: %v", framePoller.Camera.Name(), err))
				time.Sleep(retryIntervalSeconds * time.Second)
				continue
			}
			data, err := namedImage.Bytes(ctx)
			if err != nil {
				vs.frameReadFailed(vs.logger.Warn, fmt.Sprintf("failed to get bytes from image: %v", err))
				time.Sleep(retryIntervalSeconds * time.Second)
				continue
			}
			if actualMimeType, _ := rutils.CheckLazyMIMEType(namedImage.MimeType()); actualMimeType != rutils.MimeTypeJPEG {
				vs.frameReadFailed(vs.logger.Warn, fmt.Sprintf("expected image mime type %s got %s", rutils.MimeTypeJPEG, actualMimeType))
				continue
			}
			vs.latestFrame.Store(data)
			vs.lastFrameUnixNano.Store(time.Now().UnixNano())
			vs.lastFrameErr.Store(nil)
		}
	}
}

func (vs *videostore) processFrames(
	ctx context.Context,
	framerate int,
	encoder *encoder,
) {
	defer encoder.close()
	frameInterval := time.Second / time.Duration(framerate)
	ticker := time.NewTicker(frameInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			frame, ok := vs.latestFrame.Load().([]byte)
			if ok && frame != nil {
				encoder.encode(frame)
			}
		}
	}
}

// fallbackDeleter is a go routine that cleans up old clips if storage is full.
// It runs on interval and deletes the oldest clip(s) until the storage size is below the configured max.
// The actual deletion logic should only execute when the indexer is failing to clean up on its own.
// This is a worst case scenario prevention mechanism to ensure the disk doesn't fill up and lock up the system
// if we end up in a state where the indexer isn't doing its job properly.
func (vs *videostore) fallbackDeleter(ctx context.Context) {
	// cleanup returns false when the context is done.
	cleanup := func() bool {
		if err := vs.cleanupStorage(ctx); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return false
			}
			vs.logger.Error("[fallback deleter] failed to clean up storage: ", err)
		}
		return true
	}

	// Run once at startup: on a disk that is already full the indexer can't write its index,
	// so it never reaches its own cleanup.
	if !cleanup() {
		return
	}
	ticker := time.NewTicker(fallbackDeleterIntervalMinutes * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !cleanup() {
				return
			}
		}
	}
}

func (vs *videostore) cleanupStorage(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	// Both limits are looser than the indexer's (more storage used, less free disk space) to avoid
	// clashing with it, so this only runs when the indexer is in a bad state.
	fallbackStorageLimit := scaledGigabytes(vs.config.Storage.SizeGB, fallbackDeletionLimitMultiplier)
	currStorageSize, err := vsutils.GetDirectorySize(vs.config.Storage.StoragePath)
	if err != nil {
		return err
	}
	freeBytes := int64(-1)
	fallbackMinFree := scaledGigabytes(vs.config.Storage.MinFreeGB, fallbackMinFreeMultiplier)
	if fallbackMinFree > 0 {
		fsUsage, err := diskusage.Statfs(vs.config.Storage.StoragePath)
		if err != nil {
			vs.logger.Warnf("[fallback deleter] failed to read free disk space, skipping the min_free_gb check: %v", err)
		} else {
			freeBytes = vsutils.BytesToInt64(fsUsage.AvailableBytes)
		}
	}
	bytesToFree := fallbackBytesToFree(currStorageSize, fallbackStorageLimit, freeBytes, fallbackMinFree)
	if bytesToFree <= 0 {
		vs.logger.Debugf("[fallback deleter] storage size (%d bytes) is below fallback limit (%d bytes) "+
			"and the disk is not low, no cleanup needed", currStorageSize, fallbackStorageLimit)
		return nil
	}

	vs.logger.Warnf(
		"[fallback deleter] %s, indexer is likely in an unhealthy state. "+
			"Deleting %d bytes of the oldest files manually to avoid system lockup",
		fallbackReason(currStorageSize, fallbackStorageLimit, freeBytes, fallbackMinFree),
		bytesToFree,
	)

	files, err := vsutils.GetSortedFiles(vs.config.Storage.StoragePath)
	if err != nil {
		return err
	}
	var freed int64
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}

		if freed >= bytesToFree {
			break
		}

		fileInfo, err := os.Stat(file.Name)
		if err != nil {
			vs.logger.Warnf("[fallback deleter] failed to stat file during fallback deletion %s: %v", file.Name, err)
			continue
		}
		fileSize := fileInfo.Size()

		vs.logger.Infof("[fallback deleter] deleting file during fallback deletion: %s", file.Name)
		err = os.Remove(file.Name)
		if err != nil {
			vs.logger.Warnf("[fallback deleter] failed to delete file during fallback deletion %s: %v", file.Name, err)
			continue
		}
		vs.logger.Infof("[fallback deleter] deleted file during fallback deletion: %s", file.Name)
		freed += fileSize
	}
	return nil
}

// scaledGigabytes returns gb*multiplier in bytes, without rounding to a whole number of gigabytes first.
func scaledGigabytes(gb int, multiplier float64) int64 {
	return int64(float64(gb) * multiplier * float64(vsutils.Gigabyte))
}

// fallbackReason says which limit made the fallback deleter run. A negative freeBytes means free
// space was not checked.
func fallbackReason(storageSize, storageLimit, freeBytes, minFree int64) string {
	var reasons []string
	if storageSize > storageLimit {
		reasons = append(reasons, fmt.Sprintf("storage is over %.1fx its size limit (%d bytes used > %d bytes limit)",
			fallbackDeletionLimitMultiplier, storageSize, storageLimit))
	}
	if freeBytes >= 0 && freeBytes < minFree {
		reasons = append(reasons, fmt.Sprintf("disk free space is under %.1fx min_free_gb (%d bytes free < %d bytes minimum)",
			fallbackMinFreeMultiplier, freeBytes, minFree))
	}
	return strings.Join(reasons, " and ")
}

// fallbackBytesToFree returns how many bytes the fallback deleter should free: the amount the
// store is over its size limit, or the amount the disk is short of its minimum free space,
// whichever is larger. A negative freeBytes means free space is unknown or not checked.
func fallbackBytesToFree(storageSize, storageLimit, freeBytes, minFree int64) int64 {
	bytesToFree := storageSize - storageLimit
	if freeBytes >= 0 && minFree-freeBytes > bytesToFree {
		bytesToFree = minFree - freeBytes
	}
	return max(bytesToFree, 0)
}

// asyncSave command will run the concat operation in the background.
// It waits for the segment duration before running to ensure the last segment
// is written to storage before concatenation.
// TODO: (seanp) Optimize this to immediately run as soon as the current segment is completed.
func (vs *videostore) asyncSave(ctx context.Context, from, to time.Time, path string) {
	segmentDur := time.Duration(segmentSeconds) * time.Second
	totalTimeout := time.Duration(asyncTimeoutSeconds)*time.Second + segmentDur
	ctx, cancel := context.WithTimeout(ctx, totalTimeout)
	defer cancel()
	timer := time.NewTimer(segmentDur)
	defer timer.Stop()
	select {
	case <-timer.C:
		vs.logger.Debugf("executing concat for %s", path)
		// Create tag subdirectories if needed
		if err := os.MkdirAll(filepath.Dir(path), uploadDirPermissions); err != nil {
			vs.logger.Error("failed to create upload directory ", err)
			return
		}
		err := vs.concater.Concat(from, to, path)
		if err != nil {
			vs.logger.Error("failed to concat files ", err)
		}
		return
	case <-ctx.Done():
		vs.logger.Error("asyncSave operation cancelled or timed out")
		return
	}
}

// Close closes the video storage camera component.
func (vs *videostore) Close() {
	if vs.workers != nil {
		vs.workers.Stop()
	}

	if vs.indexer != nil {
		if err := vs.indexer.Close(); err != nil {
			vs.logger.Errorw("error closing indexer", "error", err)
		}
	}

	if vs.rawSegmenter != nil {
		if err := vs.rawSegmenter.Close(); err != nil {
			vs.logger.Errorw("error closing raw segmenter", "error", err)
		}
	}
	if vs.renameWorker != nil {
		// Stop will cause renamer to flush out all remaining files
		vs.renameWorker.Stop()
	}
}

func setupWindowsStoragePath(logger logging.Logger, storagePath, name string) (string, *renamer, error) {
	windowsTmpStoragePath := filepath.Join(windowsTmpStoragePathPrefix, name)
	logger.Debug("creating temporary storage path for windows", windowsTmpStoragePath)
	if err := vsutils.CreateDir(windowsTmpStoragePath); err != nil {
		return "", nil, fmt.Errorf("failed to create temporary storage path: %w", err)
	}
	renamer := newRenamer(windowsTmpStoragePath, storagePath, logger)
	return windowsTmpStoragePath, renamer, nil
}

// GetStorageState returns the current storage state for this VideoStore using the indexer.
func (vs *videostore) GetStorageState(ctx context.Context) (*StorageState, error) {
	if vs.indexer == nil {
		return nil, errors.New("indexer not initialized")
	}

	videoRangesResult, err := vs.indexer.GetVideoList(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get storage state from indexer: %w", err)
	}

	fsUsage, err := diskusage.Statfs(vs.config.Storage.StoragePath)
	if err != nil {
		return nil, fmt.Errorf("failed to get filesystem stats for remaining space: %w", err)
	}

	return &StorageState{
		VideoRanges:              videoRangesResult,
		StorageLimitGB:           vs.config.Storage.SizeGB,
		StoragePath:              vs.config.Storage.StoragePath,
		DeviceStorageRemainingGB: float64(fsUsage.AvailableBytes) / float64(vsutils.Gigabyte),
	}, nil
}
