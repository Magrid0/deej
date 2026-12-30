package deej

import (
	"errors"
	"fmt"
	"net"
	"strconv"

	"github.com/jfreymuth/pulse/proto"
	"go.uber.org/zap"

	"github.com/omriharel/deej/pkg/deej/util"
)

// the name PulseAudio and PipeWire give to the sink they create when there's no actual one
const nullSinkName = "auto_null"

type paSessionFinder struct {
	logger        *zap.SugaredLogger
	sessionLogger *zap.SugaredLogger

	client *proto.Client
	conn   net.Conn

	changes chan struct{}
}

func newSessionFinder(logger *zap.SugaredLogger) (SessionFinder, error) {
	sf := &paSessionFinder{
		logger:        logger.Named("session_finder"),
		sessionLogger: logger.Named("sessions"),
		changes:       make(chan struct{}, 1),
	}

	if err := sf.connect(); err != nil {
		sf.logger.Warnw("Failed to establish PulseAudio connection", "error", err)
		return nil, err
	}

	sf.logger.Debug("Created PA session finder instance")

	return sf, nil
}

func (sf *paSessionFinder) connect() error {
	client, conn, err := proto.Connect("")
	if err != nil {
		return fmt.Errorf("establish PulseAudio connection: %w", err)
	}

	// this runs on the client's read loop, so it must never block or make a request
	client.Callback = func(message interface{}) {
		switch message := message.(type) {
		case *proto.SubscribeEvent:
			if !isSessionChange(message.Event) {
				return
			}
		case *proto.ConnectionClosed:
		default:
			return
		}

		select {
		case sf.changes <- struct{}{}:
		default:
		}
	}

	setName := proto.SetClientName{
		Props: proto.PropList{
			"application.name": proto.PropListString("deej"),
		},
	}
	if err := client.Request(&setName, &proto.SetClientNameReply{}); err != nil {
		conn.Close()
		return fmt.Errorf("set PulseAudio client name: %w", err)
	}

	subscribe := proto.Subscribe{
		Mask: proto.SubscriptionMaskSink |
			proto.SubscriptionMaskSource |
			proto.SubscriptionMaskSinkInput |
			proto.SubscriptionMaskServer,
	}
	if err := client.Request(&subscribe, nil); err != nil {
		conn.Close()
		return fmt.Errorf("subscribe to PulseAudio events: %w", err)
	}

	sf.client = client
	sf.conn = conn

	return nil
}

// isSessionChange tells whether an event could mean that there are different
// sessions now. Most events are just about something's volume (including the
// ones we change).
func isSessionChange(event proto.SubscriptionEventType) bool {
	if event.GetType() == proto.EventChange {

		// the server changes when there's a new default sink or source
		return event.GetFacility() == proto.EventServer
	}

	return true
}

// ensureConnected reconnects if the audio server has gone away, for example
// because it was restarted
func (sf *paSessionFinder) ensureConnected() error {
	err := sf.client.Request(&proto.GetServerInfo{}, &proto.GetServerInfoReply{})
	if err == nil {
		return nil
	}

	sf.logger.Debugw("Lost PulseAudio connection, reconnecting", "error", err)
	sf.conn.Close()

	if err := sf.connect(); err != nil {
		return err
	}

	sf.logger.Info("Reconnected to PulseAudio")

	return nil
}

// SessionChanges receives a value whenever sessions may have been added or removed
func (sf *paSessionFinder) SessionChanges() <-chan struct{} {
	return sf.changes
}

func (sf *paSessionFinder) GetAllSessions() ([]Session, error) {
	sessions := []Session{}

	if err := sf.ensureConnected(); err != nil {
		return nil, err
	}

	// get the master sink session
	masterSink, err := sf.getMasterSinkSession()
	if err == nil {
		sessions = append(sessions, masterSink)
	} else {
		sf.logger.Debugw("No master audio sink session", "error", err)
	}

	// get the master source session
	masterSource, err := sf.getMasterSourceSession()
	if err == nil {
		sessions = append(sessions, masterSource)
	} else {
		sf.logger.Debugw("No master audio source session", "error", err)
	}

	// enumerate sink inputs and add sessions along the way
	if err := sf.enumerateAndAddSessions(&sessions); err != nil {
		return nil, fmt.Errorf("enumerate audio sessions: %w", err)
	}

	return sessions, nil
}

func (sf *paSessionFinder) Release() error {
	if err := sf.conn.Close(); err != nil {
		sf.logger.Warnw("Failed to close PulseAudio connection", "error", err)
		return fmt.Errorf("close PulseAudio connection: %w", err)
	}

	sf.logger.Debug("Released PA session finder instance")

	return nil
}

func (sf *paSessionFinder) getMasterSinkSession() (Session, error) {
	request := proto.GetSinkInfo{
		SinkIndex: proto.Undefined,
	}
	reply := proto.GetSinkInfoReply{}

	if err := sf.client.Request(&request, &reply); err != nil {
		return nil, fmt.Errorf("get master sink info: %w", err)
	}

	// this is a stand-in for when there's no output device (yet), such as while logging in
	if reply.SinkName == nullSinkName {
		return nil, errors.New("there are no output devices")
	}

	// create the master sink session
	sink := newMasterSession(sf.sessionLogger, sf.client, reply.SinkIndex, reply.Channels, true)

	return sink, nil
}

func (sf *paSessionFinder) getMasterSourceSession() (Session, error) {
	request := proto.GetSourceInfo{
		SourceIndex: proto.Undefined,
	}
	reply := proto.GetSourceInfoReply{}

	if err := sf.client.Request(&request, &reply); err != nil {
		return nil, fmt.Errorf("get master source info: %w", err)
	}

	// create the master source session
	source := newMasterSession(sf.sessionLogger, sf.client, reply.SourceIndex, reply.Channels, false)

	return source, nil
}

func (sf *paSessionFinder) enumerateAndAddSessions(sessions *[]Session) error {
	request := proto.GetSinkInputInfoList{}
	reply := proto.GetSinkInputInfoListReply{}

	if err := sf.client.Request(&request, &reply); err != nil {
		sf.logger.Warnw("Failed to get sink input list", "error", err)
		return fmt.Errorf("get sink input list: %w", err)
	}

	for _, info := range reply {
		binaryNameString := propString(info.Properties, "application.process.binary")
		appNameString := propString(info.Properties, "application.name")

		// Some native PipeWire clients (notably Flatpak apps like Spotify)
		// don't set application.process.binary, only application.name.
		// Fall back to the name so those sessions aren't silently dropped.
		// (Adapted from omriharel/deej PR #172.)
		//
		// Other clients (Tauon via BASS is one) set neither property on the
		// sink input. The owning PipeWire client still has the real identity,
		// so ask it for the application name, binary, and PID.
		var pidAliases []string
		pid := propPID(info.Properties)

		if binaryNameString == "" || appNameString == "" {
			clientAppName, clientBinaryName, clientPID := sf.getClientIdentity(info.ClientIndex)

			if binaryNameString == "" {
				binaryNameString = clientBinaryName
			}

			if appNameString == "" {
				appNameString = clientAppName
			}

			pidAliases = util.ProcessNames(clientPID)

			if pid == 0 {
				pid = clientPID
			}
		}

		// Proton games also go by what their windows are called
		pidAliases = append(pidAliases, util.SteamWindowNames(pid)...)

		processName, aliases := sinkInputSessionNames(
			binaryNameString,
			appNameString,
			info.MediaName,
			propString(info.Properties, "node.name"),
			pidAliases,
		)

		if processName == "" {
			sf.logger.Warnw("Failed to get sink input's process name",
				"sinkInputIndex", info.SinkInputIndex)

			continue
		}

		// create the deej session object. Keep the application name and PID
		// aliases: Wine/Proton games often expose "wine64-preloader" as the
		// binary while the useful name is the window/application name, and
		// clients like Tauon expose "tauon" to PipeWire but run as "tauonmb" (which is
		// also what niri calls them).
		newSession := newPASession(
			sf.sessionLogger,
			sf.client,
			info.SinkInputIndex,
			info.Channels,
			processName,
			appNameString,
			aliases)
		newSession.isNotification = propString(info.Properties, "media.role") == "event"

		// add it to our slice
		*sessions = append(*sessions, newSession)

	}

	return nil
}

// getClientIdentity asks PipeWire/PulseAudio for the client that owns a sink
// input. Some clients only set media.name/node.name on the stream, while the
// owning client carries application.name, application.process.binary, and the
// process ID.
func (sf *paSessionFinder) getClientIdentity(clientIndex uint32) (appName string, binaryName string, pid int) {
	if clientIndex == proto.Undefined {
		return "", "", 0
	}

	request := proto.GetClientInfo{ClientIndex: clientIndex}
	reply := proto.GetClientInfoReply{}

	if err := sf.client.Request(&request, &reply); err != nil {
		sf.logger.Debugw("Failed to get sink input client info",
			"clientIndex", clientIndex,
			"error", err)

		return "", "", 0
	}

	appName = propString(reply.Properties, "application.name")
	binaryName = propString(reply.Properties, "application.process.binary")

	return appName, binaryName, propPID(reply.Properties)
}

// propPID returns the process ID from a stream's or client's properties, or 0 if there's none
func propPID(props proto.PropList) int {
	pid, err := strconv.Atoi(propString(props, "application.process.id"))
	if err != nil {
		return 0
	}

	return pid
}

func propString(props proto.PropList, key string) string {
	value, ok := props[key]
	if !ok {
		return ""
	}

	return value.String()
}

// sinkInputSessionNames picks the name deej uses for a sink input and the
// aliases it can be addressed by. Stream-level properties come first, then
// media.name/node.name as a last resort for clients that expose nothing else.
func sinkInputSessionNames(binaryName string, appName string, mediaName string, nodeName string, extraAliases []string) (string, []string) {
	processName := binaryName
	if processName == "" {
		processName = appName
	}
	if processName == "" {
		processName = mediaName
	}
	if processName == "" {
		processName = nodeName
	}

	aliases := []string{processName, appName}
	aliases = append(aliases, extraAliases...)

	return processName, aliases
}
