package deej

import (
	"fmt"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/spf13/viper"
	"go.uber.org/zap"

	"github.com/omriharel/deej/pkg/deej/util"
)

// CanonicalConfig provides application-wide access to configuration fields,
// as well as loading/file watching logic for deej's configuration file
type CanonicalConfig struct {

	// guards the fields below, which get replaced by a config reload while other
	// goroutines read them. use the accessor methods outside of this file
	lock sync.RWMutex

	SliderMapping *sliderMap

	ConnectionInfo connectionInfo

	InvertSliders bool

	NoiseReductionLevel string

	// only used for showing the sliders to the user
	SliderNames  map[int]string
	SliderColors map[int]string

	// by how many degrees a knob points further to the right than its position says,
	// depending on how it was put on the potentiometer
	SliderAlignment map[int]int

	// whether monitors that can't be controlled should get darker along with those that can (beta)
	DimOtherMonitors bool

	// called whenever the config has been (re)loaded
	onLoad func()

	// serializes changes to the config file made by us
	saveLock sync.Mutex

	// set if we've changed the config file ourselves, so there's no need to notify the user about it. guarded by lock
	savedByUs bool

	logger             *zap.SugaredLogger
	notifier           Notifier
	stopWatcherChannel chan struct{}

	reloadConsumers []chan bool

	userConfig     *viper.Viper
	internalConfig *viper.Viper
}

// connectionInfo describes how to reach the arduino board
type connectionInfo struct {
	COMPort  string
	BaudRate int

	// optional USB identifiers used when COMPort is "auto"
	USBVID string
	USBPID string
}

const (
	userConfigFilepath     = "config.yaml"
	internalConfigFilepath = "preferences.yaml"

	userConfigName     = "config"
	internalConfigName = "preferences"

	userConfigPath = "."

	configType = "yaml"

	configKeySliderMapping       = "slider_mapping"
	configKeyInvertSliders       = "invert_sliders"
	configKeyCOMPort             = "com_port"
	configKeyBaudRate            = "baud_rate"
	configKeyUSBVID              = "usb_vid"
	configKeyUSBPID              = "usb_pid"
	configKeyNoiseReductionLevel = "noise_reduction"
	configKeySliderNames         = "slider_names"
	configKeySliderColors        = "slider_colors"
	configKeySliderAlignment     = "slider_alignment"
	configKeyDimOtherMonitors    = "dim_other_monitors"

	defaultBaudRate = 9600
)

// defaultCOMPort uses automatic detection on Linux, where USB serial device
// names are not stable. Other platforms keep the historical default.
func defaultCOMPort() string {
	if runtime.GOOS == "linux" {
		return autoCOMPort
	}

	return "COM4"
}

// has to be defined as a non-constant because we're using path.Join
var internalConfigPath = path.Join(".", logDirectory)

var defaultSliderMapping = func() *sliderMap {
	emptyMap := newSliderMap()
	emptyMap.set(0, []string{masterSessionName})

	return emptyMap
}()

// NewConfig creates a config instance for the deej object and sets up viper instances for deej's config files
func NewConfig(logger *zap.SugaredLogger, notifier Notifier) (*CanonicalConfig, error) {
	logger = logger.Named("config")

	cc := &CanonicalConfig{
		logger:             logger,
		notifier:           notifier,
		reloadConsumers:    []chan bool{},
		stopWatcherChannel: make(chan struct{}),
	}

	// distinguish between the user-provided config (config.yaml) and the internal config (logs/preferences.yaml)
	userConfig := viper.New()
	userConfig.SetConfigName(userConfigName)
	userConfig.SetConfigType(configType)
	userConfig.AddConfigPath(userConfigPath)

	userConfig.SetDefault(configKeySliderMapping, map[string][]string{})
	userConfig.SetDefault(configKeyInvertSliders, false)
	userConfig.SetDefault(configKeyCOMPort, defaultCOMPort())
	userConfig.SetDefault(configKeyBaudRate, defaultBaudRate)
	userConfig.SetDefault(configKeyUSBVID, "")
	userConfig.SetDefault(configKeyUSBPID, "")

	internalConfig := viper.New()
	internalConfig.SetConfigName(internalConfigName)
	internalConfig.SetConfigType(configType)
	internalConfig.AddConfigPath(internalConfigPath)

	cc.userConfig = userConfig
	cc.internalConfig = internalConfig

	logger.Debug("Created config instance")

	return cc, nil
}

// Load reads deej's config files from disk and tries to parse them
func (cc *CanonicalConfig) Load() error {
	cc.logger.Debugw("Loading config", "path", userConfigFilepath)

	// make sure it exists
	if !util.FileExists(userConfigFilepath) {
		cc.logger.Warnw("Config file not found", "path", userConfigFilepath)
		cc.notifier.Notify("Can't find configuration!",
			fmt.Sprintf("%s must be in the same directory as deej. Please re-launch", userConfigFilepath))

		return fmt.Errorf("config file doesn't exist: %s", userConfigFilepath)
	}

	// load the user config
	if err := cc.userConfig.ReadInConfig(); err != nil {
		cc.logger.Warnw("Viper failed to read user config", "error", err)

		// if the error is yaml-format-related, show a sensible error. otherwise, show 'em to the logs
		if strings.Contains(err.Error(), "yaml:") {
			cc.notifier.Notify("Invalid configuration!",
				fmt.Sprintf("Please make sure %s is in a valid YAML format.", userConfigFilepath))
		} else {
			cc.notifier.Notify("Error loading configuration!", "Please check deej's logs for more details.")
		}

		return fmt.Errorf("read user config: %w", err)
	}

	// load the internal config - this doesn't have to exist, so it can error
	if err := cc.internalConfig.ReadInConfig(); err != nil {
		cc.logger.Debugw("Viper failed to read internal config", "error", err, "reminder", "this is fine")
	}

	// canonize the configuration with viper's helpers
	if err := cc.populateFromVipers(); err != nil {
		cc.logger.Warnw("Failed to populate config fields", "error", err)
		return fmt.Errorf("populate config fields: %w", err)
	}

	cc.logger.Info("Loaded config successfully")
	cc.logger.Infow("Config values",
		"sliderMapping", cc.SliderMapping,
		"connectionInfo", cc.ConnectionInfo,
		"invertSliders", cc.InvertSliders)

	if cc.onLoad != nil {
		cc.onLoad()
	}

	return nil
}

// SubscribeToChanges allows external components to receive updates when the config is reloaded
func (cc *CanonicalConfig) SubscribeToChanges() chan bool {
	c := make(chan bool)
	cc.reloadConsumers = append(cc.reloadConsumers, c)

	return c
}

// WatchConfigFileChanges watches the user config file and reloads it whenever
// it changes. It blocks until StopWatchingConfigFile is called.
//
// This doesn't use viper's own watcher because that one permanently stops if
// the file is removed, even if an editor puts it right back.
func (cc *CanonicalConfig) WatchConfigFileChanges() {
	cc.logger.Debugw("Starting to watch user config file for changes", "path", userConfigFilepath)

	// editors often touch a file several times per save. wait for them to be done with it
	const quietTimeBeforeReload = 100 * time.Millisecond

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		cc.logger.Warnw("Failed to watch config file, changes will need a restart", "error", err)
		return
	}
	defer watcher.Close()

	// watch directories instead of the file itself, because many programs save by
	// replacing the file with a new one. if the config is a symlink (as it often is
	// with dotfile managers), the file it points to can change independently
	watchedFiles := map[string]bool{}
	watchConfigFile := func() {
		paths := []string{userConfigFilepath}
		if target, err := filepath.EvalSymlinks(userConfigFilepath); err == nil {
			paths = append(paths, target)
		}

		watchedFiles = map[string]bool{}
		for _, path := range paths {
			absolutePath, err := filepath.Abs(path)
			if err != nil {
				continue
			}

			if err := watcher.Add(filepath.Dir(absolutePath)); err != nil {
				cc.logger.Warnw("Failed to watch config directory", "path", filepath.Dir(absolutePath), "error", err)
				continue
			}

			watchedFiles[absolutePath] = true
		}
	}
	watchConfigFile()

	var reload <-chan time.Time

	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}

			// replacing a file shows up as a create event
			if event.Op&(fsnotify.Write|fsnotify.Create) != 0 && watchedFiles[filepath.Clean(event.Name)] {
				reload = time.After(quietTimeBeforeReload)
			}

		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}

			cc.logger.Warnw("Config file watcher error", "error", err)

		case <-reload:
			reload = nil

			cc.logger.Debug("Config file modified, attempting reload")
			watchConfigFile()

			previousBehavior := cc.behavior()
			savedByUs := cc.wasSavedByUs()

			if err := cc.Load(); err != nil {
				cc.logger.Warnw("Failed to reload config file", "error", err)
				continue
			}

			cc.logger.Info("Reloaded config successfully")

			// this makes all sliders apply their volume again, so don't do it for e.g. a new slider name
			if !reflect.DeepEqual(previousBehavior, cc.behavior()) {
				cc.onConfigReloaded()
			}

			if savedByUs {
				continue
			}

			// last, since showing a notification can take a while
			cc.notifier.Notify("Configuration reloaded!", "Your changes have been applied.")

		case <-cc.stopWatcherChannel:
			cc.logger.Debug("Stopping user config file watcher")
			return
		}
	}
}

// StopWatchingConfigFile signals our filesystem watcher to stop. It should only be called once
func (cc *CanonicalConfig) StopWatchingConfigFile() {
	close(cc.stopWatcherChannel)
}

// behavior returns every setting that affects what deej does
func (cc *CanonicalConfig) behavior() interface{} {
	cc.lock.RLock()
	defer cc.lock.RUnlock()

	return []interface{}{cc.SliderMapping.m, cc.ConnectionInfo, cc.InvertSliders, cc.NoiseReductionLevel}
}

func (cc *CanonicalConfig) wasSavedByUs() bool {
	cc.lock.Lock()
	defer cc.lock.Unlock()

	savedByUs := cc.savedByUs
	cc.savedByUs = false

	return savedByUs
}

func (cc *CanonicalConfig) connection() connectionInfo {
	cc.lock.RLock()
	defer cc.lock.RUnlock()

	return cc.ConnectionInfo
}

func (cc *CanonicalConfig) sliderMapping() *sliderMap {
	cc.lock.RLock()
	defer cc.lock.RUnlock()

	return cc.SliderMapping
}

func (cc *CanonicalConfig) sliderBehavior() (invertSliders bool, noiseReductionLevel string) {
	cc.lock.RLock()
	defer cc.lock.RUnlock()

	return cc.InvertSliders, cc.NoiseReductionLevel
}

func (cc *CanonicalConfig) dimOtherMonitors() bool {
	cc.lock.RLock()
	defer cc.lock.RUnlock()

	return cc.DimOtherMonitors
}

func (cc *CanonicalConfig) populateFromVipers() error {
	cc.lock.Lock()
	defer cc.lock.Unlock()

	userMapping := cc.userConfig.GetStringMapStringSlice(configKeySliderMapping)
	for sliderIdxString := range userMapping {
		if _, ok := parseSliderIndex(sliderIdxString); !ok {
			cc.logger.Warnw("Ignoring invalid slider number, these should be 0 or above",
				"key", configKeySliderMapping,
				"invalidValue", sliderIdxString)
		}
	}

	// merge the slider mappings from the user and internal configs
	cc.SliderMapping = sliderMapFromConfigs(
		userMapping,
		cc.internalConfig.GetStringMapStringSlice(configKeySliderMapping),
	)

	// get the rest of the config fields - viper saves us a lot of effort here
	cc.ConnectionInfo.COMPort = cc.userConfig.GetString(configKeyCOMPort)
	cc.ConnectionInfo.USBVID = strings.TrimSpace(cc.userConfig.GetString(configKeyUSBVID))
	cc.ConnectionInfo.USBPID = strings.TrimSpace(cc.userConfig.GetString(configKeyUSBPID))

	cc.ConnectionInfo.BaudRate = cc.userConfig.GetInt(configKeyBaudRate)
	if cc.ConnectionInfo.BaudRate <= 0 {
		cc.logger.Warnw("Invalid baud rate specified, using default value",
			"key", configKeyBaudRate,
			"invalidValue", cc.ConnectionInfo.BaudRate,
			"defaultValue", defaultBaudRate)

		cc.ConnectionInfo.BaudRate = defaultBaudRate
	}

	cc.InvertSliders = cc.userConfig.GetBool(configKeyInvertSliders)
	cc.NoiseReductionLevel = cc.userConfig.GetString(configKeyNoiseReductionLevel)

	cc.DimOtherMonitors = cc.userConfig.GetBool(configKeyDimOtherMonitors)

	cc.SliderNames = cc.sliderStrings(configKeySliderNames)
	cc.SliderColors = cc.sliderStrings(configKeySliderColors)

	cc.SliderAlignment = map[int]int{}
	for slider, value := range cc.sliderStrings(configKeySliderAlignment) {
		degrees, err := strconv.Atoi(value)
		if err != nil || !isValidAlignment(degrees) {
			cc.logger.Warnw("Ignoring invalid alignment, these should be from -180 to 180",
				"key", configKeySliderAlignment,
				"invalidValue", value)
			continue
		}

		cc.SliderAlignment[slider] = degrees
	}

	cc.logger.Debug("Populated config fields from vipers")

	return nil
}

func (cc *CanonicalConfig) sliderStrings(key string) map[int]string {
	values := map[int]string{}

	for sliderIdxString, value := range cc.userConfig.GetStringMapString(key) {
		if sliderIdx, ok := parseSliderIndex(sliderIdxString); ok && value != "" {
			values[sliderIdx] = value
		}
	}

	return values
}

func parseSliderIndex(value string) (int, bool) {
	sliderIdx, err := strconv.Atoi(value)

	return sliderIdx, err == nil && sliderIdx >= 0
}

func (cc *CanonicalConfig) onConfigReloaded() {
	cc.logger.Debug("Notifying consumers about configuration reload")

	for _, consumer := range cc.reloadConsumers {
		consumer <- true
	}
}
