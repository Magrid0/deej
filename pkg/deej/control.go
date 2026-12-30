package deej

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/omriharel/deej/pkg/deej/util"
)

// controlServer lets local programs, such as deej's window and widget, see what
// deej is doing and change its settings. They connect to a unix socket and
// exchange JSON objects, one per line. See AGENTS.md for the messages.
//
// Everything here is nil-safe, since it's not available everywhere
type controlServer struct {
	deej   *Deej
	logger *zap.SugaredLogger

	path     string
	listener net.Listener
	stop     chan struct{}

	lock    sync.Mutex
	clients map[*controlClient]bool

	// the last message of every topic, for clients that start watching it
	latest map[string][]byte

	board     boardMessage
	positions positionsMessage

	// what to measure for each slider, and the volume that's applied to it afterwards
	levelSources map[int]map[levelSource]float32
}

type controlClient struct {
	conn   net.Conn
	topics map[string]bool

	// messages to be sent. a newer message replaces an older one with the same
	// topic, so clients that can't keep up just miss some, and never slow us down
	pending map[string][]byte
	replies [][]byte
	wake    chan struct{}
}

const (
	controlSocketName = "deej.sock"

	topicBoard     = "board"
	topicConfig    = "config"
	topicPositions = "positions"
	topicApps      = "apps"
	topicLevels    = "levels"
	topicDimming   = "dimming"

	// only while someone's watching
	appsUpdateInterval   = 100 * time.Millisecond
	levelsUpdateInterval = 33 * time.Millisecond

	// both ends of the meters. music is usually between -30 and -10 dB on average, and
	// a volume of 30% makes that 31 dB less
	minLevelDecibels    = -60
	maxLevelDecibels    = -6
	levelsRetryInterval = time.Second

	controlWriteTimeout = 5 * time.Second
	maxControlReplies   = 32
	maxControlRequest   = 64 * 1024
)

type boardMessage struct {
	Type      string           `json:"type"`
	Version   string           `json:"version"`
	Connected bool             `json:"connected"`
	Port      string           `json:"port"`
	Problem   string           `json:"problem"`
	Ports     []serialPortInfo `json:"ports"`
}

type serialPortInfo struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

type positionsMessage struct {
	Type   string    `json:"type"`
	Raw    []int     `json:"raw"`    // straight from the board
	Values []float32 `json:"values"` // the volumes resulting from them
}

type configMessage struct {
	Type           string                 `json:"type"`
	Sliders        map[int]sliderSettings `json:"sliders"`
	InvertSliders  bool                   `json:"invert_sliders"`
	NoiseReduction string                 `json:"noise_reduction"`
	COMPort        string                 `json:"com_port"`

	DimOtherMonitors bool `json:"dim_other_monitors"`
}

type sliderSettings struct {
	Targets []string `json:"targets"`
	Name    string   `json:"name"`
	Color   string   `json:"color"`

	// in degrees, see CanonicalConfig
	Alignment int `json:"alignment"`
}

type appsMessage struct {
	Type string `json:"type"`

	// everything that's playing at the moment
	Apps []appInfo `json:"apps"`

	// what has played something before, latest first
	Recent []recentApp `json:"recent"`

	// what each target from the config refers to at the moment
	Targets map[string][]appInfo `json:"targets"`

	// what's playing in the focused window, even if that has its own slider
	Focused []appInfo `json:"focused"`
}

type levelsMessage struct {
	Type string `json:"type"`

	// by slider: how loud the loudest app on it is, from 0 to 1 on the scale of a meter
	Levels []float32 `json:"levels"`
}

// dimmingMessage tells the desktop which monitors to make darker by itself (beta)
type dimmingMessage struct {
	Type       string         `json:"type"`
	Monitors   []otherMonitor `json:"monitors"`
	Brightness float32        `json:"brightness"` // of the monitors that can be controlled
}

type appInfo struct {
	Name   string  `json:"name"`
	Target string  `json:"target"` // what to put in the config for it
	Volume float32 `json:"volume"`
}

type controlRequest struct {
	Type     string         `json:"type"`
	ID       int            `json:"id"`
	Topics   []string       `json:"topics"`   // for "watch"
	Settings configSettings `json:"settings"` // for "set"
}

type resultMessage struct {
	Type  string `json:"type"`
	ID    int    `json:"id"`
	Error string `json:"error"`
}

func newControlServer(deej *Deej, logger *zap.SugaredLogger) *controlServer {
	return &controlServer{
		deej:    deej,
		logger:  logger.Named("control"),
		stop:    make(chan struct{}),
		clients: map[*controlClient]bool{},
		latest:  map[string][]byte{},
	}
}

// start begins listening for clients. deej works just fine without this, so
// problems only get logged
func (c *controlServer) start() {
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		c.logger.Debug("Not listening for clients, XDG_RUNTIME_DIR isn't set")
		return
	}

	path := filepath.Join(runtimeDir, controlSocketName)

	// a crash leaves the socket behind, but don't take it away from another running deej
	if conn, err := net.Dial("unix", path); err == nil {
		conn.Close()
		c.logger.Warnw("Another deej is already listening for clients", "path", path)
		return
	}
	os.Remove(path)

	listener, err := net.Listen("unix", path)
	if err != nil {
		c.logger.Warnw("Failed to listen for clients", "error", err)
		return
	}

	if err := os.Chmod(path, 0600); err != nil {
		c.logger.Warnw("Failed to restrict access to socket", "error", err)
		listener.Close()
		return
	}

	c.listener = listener
	c.configChanged()
	c.setBoard(false, "", "")

	go c.accept()
	go c.requestAppUpdates()
	go c.measureLevels()

	c.logger.Debugw("Listening for clients", "path", path)
}

func (c *controlServer) close() {
	if c == nil || c.listener == nil {
		return
	}

	close(c.stop)

	// this also removes the socket
	c.listener.Close()
}

func (c *controlServer) accept() {
	for {
		conn, err := c.listener.Accept()
		if err != nil {
			select {
			case <-c.stop:
				return
			case <-time.After(100 * time.Millisecond):
				continue
			}
		}

		client := &controlClient{
			conn:    conn,
			topics:  map[string]bool{},
			pending: map[string][]byte{},
			wake:    make(chan struct{}, 1),
		}

		c.lock.Lock()
		c.clients[client] = true
		c.lock.Unlock()

		done := make(chan struct{})
		go c.send(client, done)
		go func() {
			c.receive(client)

			c.lock.Lock()
			delete(c.clients, client)
			c.lock.Unlock()

			close(done)
			conn.Close()
		}()
	}
}

func (c *controlServer) send(client *controlClient, done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case <-client.wake:
		}

		c.lock.Lock()
		messages := client.replies
		for _, message := range client.pending {
			messages = append(messages, message)
		}
		client.replies = nil
		client.pending = map[string][]byte{}
		c.lock.Unlock()

		client.conn.SetWriteDeadline(time.Now().Add(controlWriteTimeout))
		if _, err := client.conn.Write(bytes.Join(messages, nil)); err != nil {

			// makes receive return as well
			client.conn.Close()
			return
		}
	}
}

func (c *controlServer) receive(client *controlClient) {
	scanner := bufio.NewScanner(client.conn)
	scanner.Buffer(nil, maxControlRequest)

	for scanner.Scan() {
		request := controlRequest{}
		result := resultMessage{Type: "result"}

		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			result.Error = fmt.Sprintf("invalid request: %v", err)
		} else {
			result.ID = request.ID

			if err := c.handle(client, request); err != nil {
				result.Error = err.Error()
			}
		}

		c.lock.Lock()
		if len(client.replies) < maxControlReplies {
			client.replies = append(client.replies, encodeMessage(result))
		}
		client.notify()
		c.lock.Unlock()
	}
}

func (c *controlServer) handle(client *controlClient, request controlRequest) error {
	switch request.Type {
	case "watch":
		c.refreshPorts()

		c.lock.Lock()
		defer c.lock.Unlock()

		client.topics = map[string]bool{}
		for _, topic := range request.Topics {
			client.topics[topic] = true

			if message, ok := c.latest[topic]; ok {
				client.pending[topic] = message
			}
		}

		return nil

	case "set":
		if err := c.deej.config.save(request.Settings); err != nil {
			c.logger.Warnw("Failed to save settings", "error", err)
			return err
		}

		return nil
	}

	return fmt.Errorf("unknown request type %q", request.Type)
}

// notify makes sure that pending messages get sent. The server's lock must be held
func (client *controlClient) notify() {
	select {
	case client.wake <- struct{}{}:
	default:
	}
}

func encodeMessage(message interface{}) []byte {
	encoded, err := json.Marshal(message)
	if err != nil {
		panic(fmt.Errorf("encode %T: %w", message, err)) // these are all our own types
	}

	return append(encoded, '\n')
}

// publish sends a message to everyone who's watching its topic, unless nothing
// changed. The lock must be held
func (c *controlServer) publish(topic string, message interface{}) {
	encoded := encodeMessage(message)
	if bytes.Equal(encoded, c.latest[topic]) {
		return
	}

	c.latest[topic] = encoded

	for client := range c.clients {
		if client.topics[topic] {
			client.pending[topic] = encoded
			client.notify()
		}
	}
}

func (c *controlServer) isWatched(topic string) bool {
	for client := range c.clients {
		if client.topics[topic] {
			return true
		}
	}

	return false
}

// setBoard reports whether the board is connected, and if it isn't, why
func (c *controlServer) setBoard(connected bool, port string, problem string) {
	if c == nil {
		return
	}

	ports := listSerialPorts()

	c.lock.Lock()
	defer c.lock.Unlock()

	c.board = boardMessage{
		Type:      topicBoard,
		Version:   c.deej.version,
		Connected: connected,
		Port:      port,
		Problem:   problem,
		Ports:     ports,
	}
	c.publish(topicBoard, c.board)
}

func (c *controlServer) refreshPorts() {
	ports := listSerialPorts()

	c.lock.Lock()
	defer c.lock.Unlock()

	c.board.Ports = ports
	c.publish(topicBoard, c.board)
}

// setPositions reports what the board has sent. This is called for every single
// line, so it needs to be quick
func (c *controlServer) setPositions(raw []int, values []float32) {
	if c == nil {
		return
	}

	c.lock.Lock()
	defer c.lock.Unlock()

	if reflect.DeepEqual(raw, c.positions.Raw) && reflect.DeepEqual(values, c.positions.Values) {
		return
	}

	c.positions = positionsMessage{
		Type:   topicPositions,
		Raw:    raw,
		Values: append([]float32{}, values...),
	}
	c.publish(topicPositions, c.positions)
}

func (c *controlServer) configChanged() {
	if c == nil {
		return
	}

	message := c.deej.config.describe()

	c.lock.Lock()
	defer c.lock.Unlock()

	c.publish(topicConfig, message)
	c.publishDimming()

	// this gets the brightness if necessary, which publishes it as well
	c.deej.sessions.brightness.setKeepKnown(message.DimOtherMonitors)
}

// brightnessChanged reports the brightness of all monitors
func (c *controlServer) brightnessChanged() {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.publishDimming()
}

// publishDimming must be called with the lock held. This gets the current values
// itself, so that an outdated message can't end up being the last one
func (c *controlServer) publishDimming() {
	message := dimmingMessage{Type: topicDimming, Monitors: []otherMonitor{}}

	if c.deej.config.dimOtherMonitors() {
		if monitors, brightness := c.deej.sessions.brightness.getOthers(); len(monitors) > 0 {
			message.Monitors = monitors
			message.Brightness = brightness
		}
	}

	c.publish(topicDimming, message)
}

func (c *controlServer) setApps(message appsMessage, levelSources map[int]map[levelSource]float32) {
	if c == nil {
		return
	}

	c.lock.Lock()
	defer c.lock.Unlock()

	c.levelSources = levelSources
	c.publish(topicApps, message)
}

// requestAppUpdates keeps the list of apps up to date while someone's watching
// it. Volumes change for many reasons, and so does the focused window, so this
// just asks for them regularly
func (c *controlServer) requestAppUpdates() {
	ticker := time.NewTicker(appsUpdateInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.stop:
			return
		case <-ticker.C:
			c.lock.Lock()
			watched := c.isWatched(topicApps) || c.isWatched(topicLevels)
			c.lock.Unlock()

			if watched {
				c.deej.sessions.requestDescription()
			}
		}
	}
}

// measureLevels reports how loud each slider's apps are while someone's watching that
func (c *controlServer) measureLevels() {
	ticker := time.NewTicker(levelsUpdateInterval)
	defer ticker.Stop()

	var meter *levelMeter
	var lastAttempt time.Time
	retryAt := map[levelSource]time.Time{}

	stopMeter := func() {
		if meter != nil {
			meter.close()
			meter = nil
		}
	}
	defer stopMeter()

	for {
		select {
		case <-c.stop:
			return
		case <-ticker.C:
		}

		c.lock.Lock()
		watched := c.isWatched(topicLevels)
		sliderSources := c.levelSources
		sliderCount := len(c.positions.Raw)
		c.lock.Unlock()

		if !watched {
			stopMeter()

			// or else the next one to watch would start with an outdated level
			c.lock.Lock()
			delete(c.latest, topicLevels)
			c.lock.Unlock()
			continue
		}

		if meter == nil {
			if time.Since(lastAttempt) < levelsRetryInterval {
				continue
			}
			lastAttempt = time.Now()

			var err error
			if meter, err = newLevelMeter(c.logger, retryAt); err != nil {
				c.logger.Debugw("Failed to start measuring levels", "error", err)
				meter = nil
				continue
			}
		}

		sources := map[levelSource]bool{}
		for _, volumes := range sliderSources {
			for source := range volumes {
				sources[source] = true
			}
		}

		if err := meter.watch(sources); err != nil {
			c.logger.Debugw("Failed to measure levels", "error", err)
			stopMeter()
			continue
		}

		message := levelsMessage{Type: topicLevels, Levels: make([]float32, sliderCount)}
		for slider := range message.Levels {
			for source, volume := range sliderSources[slider] {
				if level := toMeterLevel(meter.amplitude(source), volume); level > message.Levels[slider] {
					message.Levels[slider] = level
				}
			}
		}

		c.lock.Lock()
		c.publish(topicLevels, message)
		c.lock.Unlock()
	}
}

// toMeterLevel turns an amplitude into a level from 0 to 1 on a decibel scale, after
// applying a volume to it
func toMeterLevel(amplitude float64, volume float32) float32 {
	if amplitude <= 0 || volume <= 0 {
		return 0
	}

	// PulseAudio's volumes are cubic
	decibels := 20*math.Log10(amplitude) + 60*math.Log10(float64(volume))
	level := (decibels - minLevelDecibels) / (maxLevelDecibels - minLevelDecibels)

	return float32(math.Round(math.Max(0, math.Min(1, level))*100) / 100)
}

// describe lists what's playing, and what the targets from the config refer to
func (m *sessionMap) describe() (appsMessage, map[int]map[levelSource]float32) {
	message := appsMessage{
		Type:    topicApps,
		Apps:    []appInfo{},
		Targets: map[string][]appInfo{},
	}

	allSessions := []Session{}
	for _, sessions := range m.m {
		for _, session := range sessions {
			if _, ok := session.(sessionDescriber); ok {
				allSessions = append(allSessions, session)
			}
		}
	}
	message.Apps = describeSessions(allSessions)
	message.Recent = m.recentApps.except(message.Apps)

	message.Focused = describeSessions(m.focusedSessions())

	levelSources := map[int]map[levelSource]float32{}
	addLevelSource := func(slider int, session Session, volume float32) {
		if provider, ok := session.(levelSourceProvider); ok {
			if source, ok := provider.LevelSource(); ok && !source.isOutput {
				if levelSources[slider] == nil {
					levelSources[slider] = map[levelSource]float32{}
				}
				levelSources[slider][source] = volume
			}
		}
	}

	m.deej.config.sliderMapping().iterate(func(sliderIdx int, targets []string) {
		for _, target := range targets {
			if isSpecialTarget(target, specialTargetBrightness) {
				message.Targets[target] = m.brightness.describe()
				continue
			}

			sessions := m.sessionsForTarget(target)
			message.Targets[target] = describeSessions(sessions)

			for _, session := range sessions {
				addLevelSource(sliderIdx, session, 1)

				// whether recording an output includes its volume depends on the device,
				// so this uses the loudest app instead
				if session.Key() == masterSessionName {
					volume := session.GetVolume()
					for _, app := range allSessions {
						addLevelSource(sliderIdx, app, volume)
					}
				}
			}
		}
	})

	return message, levelSources
}

func describeSessions(sessions []Session) []appInfo {
	apps := []appInfo{}
	seen := map[string]bool{}

	for _, session := range sessions {
		app := appInfo{Name: session.Key(), Target: session.Key()}
		if describer, ok := session.(sessionDescriber); ok {
			app.Name, app.Target = describer.Describe()
		}

		// apps often have several streams, but deej treats them as one
		if key := util.NormalizeName(app.Target); !seen[key] {
			seen[key] = true
			app.Volume = session.GetVolume()
			apps = append(apps, app)
		}
	}

	sort.Slice(apps, func(i, j int) bool {
		return strings.ToLower(apps[i].Name) < strings.ToLower(apps[j].Name)
	})

	return apps
}
