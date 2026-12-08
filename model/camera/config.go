package camera

import (
	"fmt"
	"path/filepath"

	"github.com/viam-modules/video-store/videostore"
	"go.viam.com/rdk/components/camera"
	rutils "go.viam.com/rdk/utils"
	"go.viam.com/utils"
)

// Storage is the config for storage.
type Storage struct {
	SizeGB int `json:"size_gb"`
	// MinFreeGB is how much free space to keep on the disk that holds the storage path.
	// Unset uses defaultMinFreeGB, and 0 turns it off.
	MinFreeGB   *int   `json:"min_free_gb,omitempty"`
	UploadPath  string `json:"upload_path,omitempty"`
	StoragePath string `json:"storage_path,omitempty"`
}

// Video is the config for storge.
type Video struct {
	Codec   string `json:"codec,omitempty"`
	Bitrate int    `json:"bitrate,omitempty"`
	Preset  string `json:"preset,omitempty"`
	Format  string `json:"format,omitempty"`
}

// Config is the configuration for the video storage camera component.
type Config struct {
	Camera     string  `json:"camera,omitempty"`
	SourceName string  `json:"source_name,omitempty"`
	Sync       string  `json:"sync"`
	Storage    Storage `json:"storage"`
	Video      Video   `json:"video,omitempty"`
	Framerate  int     `json:"framerate,omitempty"`
	YUYV       bool    `json:"yuyv,omitempty"`
}

// Validate validates the configuration for the video storage camera component.
func (cfg *Config) Validate(path string) ([]string, []string, error) {
	if cfg.Storage == (Storage{}) {
		return nil, nil, utils.NewConfigValidationFieldRequiredError(path, "storage")
	}
	if cfg.Storage.SizeGB == 0 {
		return nil, nil, utils.NewConfigValidationFieldRequiredError(path, "size_gb")
	}
	if cfg.Storage.MinFreeGB != nil && *cfg.Storage.MinFreeGB < 0 {
		return nil, nil, fmt.Errorf("invalid min_free_gb %d, must be 0 or greater", *cfg.Storage.MinFreeGB)
	}
	if cfg.Sync == "" {
		return nil, nil, utils.NewConfigValidationFieldRequiredError(path, "sync")
	}
	if cfg.Framerate < 0 {
		return nil, nil, fmt.Errorf("invalid framerate %d, must be greater than 0", cfg.Framerate)
	}

	_, err := ToFrameVideoStoreVideoConfig(cfg, "someprefix", nil)
	if err != nil {
		return nil, nil, err
	}
	// This allows for an implicit camera dependency so we do not need to explicitly
	// add the camera dependency in the config.
	if cfg.Camera != "" {
		return []string{cfg.Camera}, nil, nil
	}
	return []string{}, nil, nil
}

func applyVideoEncoderDefaults(c Video) videostore.EncoderConfig {
	if c.Bitrate == 0 {
		c.Bitrate = defaultVideoBitrate
	}
	if c.Preset == "" {
		c.Preset = defaultVideoPreset
	}
	return videostore.EncoderConfig{
		Bitrate: c.Bitrate,
		Preset:  c.Preset,
	}
}

func applyStorageDefaults(c Storage, name string) videostore.StorageConfig {
	if c.UploadPath == "" {
		home := rutils.PlatformHomeDir()
		c.UploadPath = filepath.Join(home, defaultUploadPath, name)
	}
	if c.StoragePath == "" {
		home := rutils.PlatformHomeDir()
		c.StoragePath = filepath.Join(home, defaultStoragePath, name)
	}
	minFreeGB := defaultMinFreeGB
	if c.MinFreeGB != nil {
		minFreeGB = *c.MinFreeGB
	}
	return videostore.StorageConfig{
		SizeGB:               c.SizeGB,
		MinFreeGB:            minFreeGB,
		OutputFileNamePrefix: name,
		UploadPath:           c.UploadPath,
		StoragePath:          c.StoragePath,
	}
}

// ToFrameVideoStoreVideoConfig converts a Config into a videostore.Config.
func ToFrameVideoStoreVideoConfig(
	config *Config,
	name string,
	camera camera.Camera,
) (videostore.Config, error) {
	framerate := config.Framerate
	if config.Framerate == 0 {
		framerate = defaultFramerate
	}

	storage := applyStorageDefaults(config.Storage, name)

	fvsc := videostore.Config{
		Name:    name,
		Type:    videostore.SourceTypeFrame,
		Encoder: applyVideoEncoderDefaults(config.Video),
		Storage: storage,
		FramePoller: videostore.FramePollerConfig{
			Framerate:  framerate,
			YUYV:       config.YUYV,
			Camera:     camera,
			SourceName: config.SourceName,
		},
	}

	return fvsc, nil
}
