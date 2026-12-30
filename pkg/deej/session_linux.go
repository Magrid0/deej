package deej

import (
	"fmt"
	"math"
	"regexp"
	"strings"

	"go.uber.org/zap"

	"github.com/jfreymuth/pulse/proto"

	"github.com/omriharel/deej/pkg/deej/util"
)

// normal PulseAudio volume (100%)
const maxVolume = 0x10000

type paSession struct {
	baseSession

	processName string
	appName     string
	aliases     []string

	client *proto.Client

	sinkInputIndex    uint32
	sinkInputChannels byte

	isNotification bool

	// set when the sink input no longer exists, e.g. after the default output
	// changes. the session map refreshes and retries the adjustment when this
	// is observed.
	stale bool
}

type masterSession struct {
	baseSession

	client *proto.Client

	streamIndex    uint32
	streamChannels byte
	isOutput       bool

	// set when the default device's volume can't be read, so that the 0 returned
	// in its place isn't mistaken for the actual volume
	stale bool
}

func newPASession(
	logger *zap.SugaredLogger,
	client *proto.Client,
	sinkInputIndex uint32,
	sinkInputChannels byte,
	processName string,
	appName string,
	aliases []string,
) *paSession {

	s := &paSession{
		client:            client,
		sinkInputIndex:    sinkInputIndex,
		sinkInputChannels: sinkInputChannels,
	}

	s.processName = processName
	s.appName = appName
	s.aliases = aliases
	s.name = processName
	s.humanReadableDesc = processName

	// use a self-identifying session name e.g. deej.sessions.chrome
	s.logger = logger.Named(s.Key())
	s.logger.Debugw(sessionCreationLogMessage, "session", s)

	return s
}

func newMasterSession(
	logger *zap.SugaredLogger,
	client *proto.Client,
	streamIndex uint32,
	streamChannels byte,
	isOutput bool,
) *masterSession {

	s := &masterSession{
		client:         client,
		streamIndex:    streamIndex,
		streamChannels: streamChannels,
		isOutput:       isOutput,
	}

	var key string

	if isOutput {
		key = masterSessionName
	} else {
		key = inputSessionName
	}

	s.logger = logger.Named(key)
	s.master = true
	s.name = key
	s.humanReadableDesc = key

	s.logger.Debugw(sessionCreationLogMessage, "session", s)

	return s
}

func (s *paSession) GetVolume() float32 {
	request := proto.GetSinkInputInfo{
		SinkInputIndex: s.sinkInputIndex,
	}
	reply := proto.GetSinkInputInfoReply{}

	if err := s.client.Request(&request, &reply); err != nil {
		s.stale = true
		s.logger.Debugw("Failed to get session volume, marking session stale", "error", err)
		return 0
	}

	s.stale = false

	level := parseChannelVolumes(reply.ChannelVolumes)

	return level
}

func (s *paSession) SetVolume(v float32) error {
	volumes := createChannelVolumes(s.sinkInputChannels, v)
	request := proto.SetSinkInputVolume{
		SinkInputIndex: s.sinkInputIndex,
		ChannelVolumes: volumes,
	}

	if err := s.client.Request(&request, nil); err != nil {
		s.stale = true
		s.logger.Debugw("Failed to set session volume, marking session stale", "error", err)
		return fmt.Errorf("adjust session volume: %w", err)
	}

	s.stale = false
	s.logger.Debugw("Adjusting session volume", "to", fmt.Sprintf("%.2f", v))

	return nil
}

func (s *paSession) IsStale() bool {
	return s.stale
}

func (s *paSession) Aliases() []string {
	return s.aliases
}

func (s *paSession) IsNotification() bool {
	return s.isNotification
}

func (s *paSession) LevelSource() (levelSource, bool) {
	return levelSource{index: s.sinkInputIndex}, true
}

// LevelSource leaves out the microphone. It would have to be recorded, and that
// looks like someone's listening
func (s *masterSession) LevelSource() (levelSource, bool) {
	return levelSource{index: s.streamIndex, isOutput: true}, s.isOutput
}

// these run all kinds of apps, so their name says nothing about which one it is
var genericProcessPattern = regexp.MustCompile(`^(wine(64)?(-preloader)?|electron\d*|python[\d.]*|java|gjs|mono)$`)

func (s *paSession) Describe() (string, string) {
	if s.appName != "" && genericProcessPattern.MatchString(s.Key()) {
		return strings.TrimSuffix(s.appName, ".exe"), s.appName
	}

	// usually the same name but nicer, e.g. "Firefox" instead of "firefox". it can
	// also be something else though, such as "WEBRTC VoiceEngine" for Discord
	if util.NormalizeName(s.appName) == util.NormalizeName(s.processName) {
		return s.appName, s.Key()
	}

	return s.processName, s.Key()
}

func (s *paSession) Release() {
	s.logger.Debug("Releasing audio session")
}

func (s *paSession) String() string {
	return fmt.Sprintf(sessionStringFormat, s.humanReadableDesc, s.GetVolume())
}

func (s *masterSession) GetVolume() float32 {
	volumes, err := s.refreshDefault()
	s.stale = err != nil

	if err != nil {
		s.logger.Debugw("Failed to get session volume", "error", err)
		return 0
	}

	return parseChannelVolumes(volumes)
}

func (s *masterSession) SetVolume(v float32) error {
	var request proto.RequestArgs

	if _, err := s.refreshDefault(); err != nil {
		return fmt.Errorf("get default device: %w", err)
	}

	volumes := createChannelVolumes(s.streamChannels, v)

	if s.isOutput {
		request = &proto.SetSinkVolume{
			SinkIndex:      s.streamIndex,
			ChannelVolumes: volumes,
		}
	} else {
		request = &proto.SetSourceVolume{
			SourceIndex:    s.streamIndex,
			ChannelVolumes: volumes,
		}
	}

	if err := s.client.Request(request, nil); err != nil {
		return fmt.Errorf("adjust session volume: %w", err)
	}

	s.logger.Debugw("Adjusting session volume", "to", fmt.Sprintf("%.2f", v))

	return nil
}

// refreshDefault makes this session refer to the current default device, which
// can change when the user plugs in headphones or switches outputs. It returns
// the device's current volume.
func (s *masterSession) refreshDefault() (proto.ChannelVolumes, error) {
	var index uint32
	var channels byte
	var volumes proto.ChannelVolumes

	if s.isOutput {
		reply := proto.GetSinkInfoReply{}
		if err := s.client.Request(&proto.GetSinkInfo{SinkIndex: proto.Undefined}, &reply); err != nil {
			return nil, fmt.Errorf("get default sink info: %w", err)
		}

		index, channels, volumes = reply.SinkIndex, reply.Channels, reply.ChannelVolumes
	} else {
		reply := proto.GetSourceInfoReply{}
		if err := s.client.Request(&proto.GetSourceInfo{SourceIndex: proto.Undefined}, &reply); err != nil {
			return nil, fmt.Errorf("get default source info: %w", err)
		}

		index, channels, volumes = reply.SourceIndex, reply.Channels, reply.ChannelVolumes
	}

	if s.streamIndex != index {
		s.logger.Debugw("Default device changed", "oldIndex", s.streamIndex, "newIndex", index)
	}

	s.streamIndex = index
	s.streamChannels = channels

	return volumes, nil
}

func (s *masterSession) IsStale() bool {
	return s.stale
}

func (s *masterSession) Release() {
	s.logger.Debug("Releasing audio session")
}

func (s *masterSession) String() string {
	return fmt.Sprintf(sessionStringFormat, s.humanReadableDesc, s.GetVolume())
}

func createChannelVolumes(channels byte, volume float32) proto.ChannelVolumes {
	volumes := make(proto.ChannelVolumes, channels)

	// never amplify beyond 100%, no matter what we're asked to do
	level := math.Max(0, math.Min(1, float64(volume)))

	for i := range volumes {
		volumes[i] = proto.Volume(math.Round(level * maxVolume))
	}

	return volumes
}

func parseChannelVolumes(volumes proto.ChannelVolumes) float32 {
	if len(volumes) == 0 {
		return 0
	}

	return float32(volumes.Avg()) / maxVolume
}
