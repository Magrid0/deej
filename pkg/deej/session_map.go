package deej

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/omriharel/deej/pkg/deej/util"
	"github.com/thoas/go-funk"
	"go.uber.org/zap"
)

// sessionMap keeps track of audio sessions and applies slider movements to them.
// Once initialized, everything in it belongs to the goroutine in run - other
// goroutines should only talk to it through its channels
type sessionMap struct {
	deej   *Deej
	logger *zap.SugaredLogger

	m       map[string][]Session // by session key
	aliases map[string][]Session // by normalized name, for sessions that have aliases

	sessionFinder SessionFinder

	lastSessionRefresh time.Time
	lastRefreshError   string // empty if the last refresh worked
	unmappedSessions   []Session

	// volumes that couldn't be applied yet, by target. an app only has a session
	// while it's playing something, so its slider can easily move before it does
	pendingVolumes map[string]*pendingVolume

	// the last volume that was set for each target, which its new streams get as well
	targetVolumes map[string]float32

	// streams that have been there since the last refresh or longer
	knownStreams map[levelSource]bool

	// where each slider was the last time it moved
	sliderPositions map[int]float32

	brightness *brightnessControl

	recentApps *recentApps

	refreshRequests  chan struct{}
	describeRequests chan struct{}
	stop             chan struct{}
	stopped          chan struct{}
}

type pendingVolume struct {
	volume float32

	// when to stop checking on this volume, zero until it's applied for the first time
	settledAt time.Time

	// if set, this is just for these streams of the target
	streams map[levelSource]bool
}

const (
	masterSessionName = "master" // master device volume
	systemSessionName = "system" // system sounds volume
	inputSessionName  = "mic"    // microphone input level

	// some targets need to be transformed before their correct audio sessions can be accessed.
	// this prefix identifies those targets to ensure they don't contradict with another similarly-named process
	specialTargetTransformPrefix = "deej."

	// targets the currently active window (Windows, and Linux under niri)
	specialTargetCurrentWindow = "current"

	// targets all currently unmapped sessions (experimental)
	specialTargetAllUnmapped = "unmapped"

	// targets the brightness of external monitors
	specialTargetBrightness = "brightness"

	// this threshold constant assumes that re-acquiring all sessions is a kind of expensive operation,
	// and needs to be limited in some manner. this value was previously user-configurable through a config
	// key "process_refresh_frequency", but exposing this type of implementation detail seems wrong now
	minTimeBetweenSessionRefreshes = time.Second * 5

	// determines whether the map should be refreshed when a slider moves.
	// this is a bit greedy but allows us to ensure sessions are always re-acquired, which is
	// especially important for process groups (because you can have one ongoing session
	// always preventing lookup of other processes bound to its slider, which forces the user
	// to manually refresh sessions). a cleaner way to do this down the line is by registering to notifications
	// whenever a new session is added, but that's too hard to justify for how easy this solution is
	maxTimeBetweenSessionRefreshes = time.Second * 45

	// how long to wait before trying again when sessions can't be acquired, e.g. while the audio server restarts
	sessionRefreshRetryDelay = time.Second

	// new sessions (at least on PipeWire) get their initial volume shortly after they appear, which can undo what
	// we've just set. so when applying a volume to one, keep checking on it for a while
	sessionSettleTime          = time.Second * 2
	sessionSettleCheckInterval = time.Millisecond * 100

	// volumes closer than this are the same, considering what they go through when converted by the OS
	volumeTolerance = 0.0005

	// when moving gradually, a slider that's this close to the actual volume has caught up with it
	caughtUpTolerance = 0.021
)

// this matches friendly device names (on Windows), e.g. "Headphones (Realtek Audio)"
var deviceSessionKeyPattern = regexp.MustCompile(`^.+ \(.+\)$`)

func newSessionMap(deej *Deej, logger *zap.SugaredLogger, sessionFinder SessionFinder) (*sessionMap, error) {
	logger = logger.Named("sessions")

	m := &sessionMap{
		deej:             deej,
		logger:           logger,
		m:                make(map[string][]Session),
		aliases:          make(map[string][]Session),
		sessionFinder:    sessionFinder,
		pendingVolumes:   make(map[string]*pendingVolume),
		sliderPositions:  make(map[int]float32),
		targetVolumes:    make(map[string]float32),
		brightness:       newBrightnessControl(logger),
		recentApps:       &recentApps{logger: logger},
		refreshRequests:  make(chan struct{}, 1),
		describeRequests: make(chan struct{}, 1),
		stop:             make(chan struct{}),
		stopped:          make(chan struct{}),
	}

	logger.Debug("Created session map instance")

	return m, nil
}

func (m *sessionMap) initialize() error {
	m.recentApps = loadRecentApps(m.logger, getStateDirectory())

	if err := m.getAndAddSessions(); err != nil {
		m.logger.Warnw("Failed to get all sessions during session map initialization", "error", err)
		return fmt.Errorf("get all sessions during init: %w", err)
	}

	// what's playing already isn't new, so its volume is left alone until the slider moves
	m.addVolumesForNewStreams()

	// subscribe before returning, so that nothing is missed
	go m.brightness.work()
	go m.run(m.deej.config.SubscribeToChanges(), m.deej.serial.SubscribeToSliderMoveEvents())

	return nil
}

func (m *sessionMap) run(configReloads <-chan bool, sliderMoves <-chan SliderMoveEvent) {
	defer close(m.stopped)

	// if this isn't supported, the channel stays nil and never receives anything
	var sessionChanges <-chan struct{}
	if notifier, ok := m.sessionFinder.(sessionChangeNotifier); ok {
		sessionChanges = notifier.SessionChanges()
	}

	var retry, settle <-chan time.Time

	// performance: forcing a refresh is okay for all of these. session changes that happen during a refresh only
	// cause a single additional one, and users can't edit their config or click a menu item at a meaningful rate
	for {
		if settle == nil && m.hasSettlingVolumes() {
			settle = time.After(sessionSettleCheckInterval)
		}

		if m.lastRefreshError == "" {
			retry = nil
		} else if retry == nil {
			retry = time.After(sessionRefreshRetryDelay)
		}

		select {
		case <-m.stop:
			return

		case event := <-sliderMoves:
			m.handleSliderMoveEvent(event)

		case <-settle:
			settle = nil
			m.applyPendingVolumes()

		case <-configReloads:
			m.logger.Info("Detected config reload, re-acquiring all audio sessions")

			// these might not be mapped anymore. every slider is about to report its value again anyway
			m.pendingVolumes = make(map[string]*pendingVolume)
			m.targetVolumes = make(map[string]float32)
			m.refreshSessions(true)

		case <-sessionChanges:
			m.refreshSessions(true)

		case <-m.refreshRequests:
			m.refreshSessions(true)

		case <-m.describeRequests:
			m.deej.control.setApps(m.describe())

		case <-retry:
			retry = nil
			m.refreshSessions(true)
		}
	}
}

// requestRefresh asks for all sessions to be re-acquired soon. It can be called from any goroutine
func (m *sessionMap) requestRefresh() {
	select {
	case m.refreshRequests <- struct{}{}:
	default:
	}
}

// requestDescription asks to report all sessions to the control server soon. It can be called from any goroutine
func (m *sessionMap) requestDescription() {
	select {
	case m.describeRequests <- struct{}{}:
	default:
	}
}

// release stops the session map and its session finder. It should only be called once, after initialize
func (m *sessionMap) release() error {
	close(m.stop)
	close(m.brightness.stop)
	<-m.stopped

	if err := m.sessionFinder.Release(); err != nil {
		m.logger.Warnw("Failed to release session finder during session map release", "error", err)
		return fmt.Errorf("release session finder during release: %w", err)
	}

	return nil
}

// assumes the session map is clean!
// only call on a new session map or as part of refreshSessions which calls reset
func (m *sessionMap) getAndAddSessions() error {

	// mark that we're refreshing before anything else
	m.lastSessionRefresh = time.Now()
	m.unmappedSessions = nil

	sessions, err := m.sessionFinder.GetAllSessions()
	if err != nil {
		return fmt.Errorf("get sessions from SessionFinder: %w", err)
	}

	for _, session := range sessions {
		m.add(session)

		if !m.sessionMapped(session) {
			m.logger.Debugw("Tracking unmapped session", "session", session)
			m.unmappedSessions = append(m.unmappedSessions, session)
		}
	}

	if m.recentApps.update(m.playingApps()) {
		go m.recentApps.save()
	}

	m.logger.Debugw("Got all audio sessions successfully", "sessionMap", m)

	return nil
}

// playingApps returns every app that has a session for something else than a notification
func (m *sessionMap) playingApps() []recentApp {
	apps := []recentApp{}

	for _, sessions := range m.m {
		for _, session := range sessions {
			describer, ok := session.(sessionDescriber)
			if !ok {
				continue
			}

			if notifier, ok := session.(notificationAwareSession); ok && notifier.IsNotification() {
				continue
			}

			name, target := describer.Describe()
			apps = append(apps, recentApp{Name: name, Target: target})
		}
	}

	return apps
}

// performance: explain why force == true at every such use to avoid unintended forced refresh spams
func (m *sessionMap) refreshSessions(force bool) {

	// make sure enough time passed since the last refresh, unless force is true in which case always clear
	if !force && m.lastSessionRefresh.Add(minTimeBetweenSessionRefreshes).After(time.Now()) {
		return
	}

	// clear and release sessions first
	m.clear()

	if err := m.getAndAddSessions(); err != nil {

		// this keeps getting retried, so don't repeat ourselves
		if m.lastRefreshError != err.Error() {
			m.logger.Warnw("Failed to re-acquire all audio sessions, will keep trying", "error", err)
			m.lastRefreshError = err.Error()
		}

		// after a restart, the audio server uses the same numbers for different streams
		m.knownStreams = nil

		return
	}

	m.lastRefreshError = ""
	m.logger.Debug("Re-acquired sessions successfully")
	m.addVolumesForNewStreams()
	m.applyPendingVolumes()
}

// addVolumesForNewStreams makes new streams start with the volume of their app.
// Apps often have several, and otherwise e.g. notification sounds would have an
// entirely different volume. Existing streams keep theirs, since it could have
// been changed by something else.
func (m *sessionMap) addVolumesForNewStreams() {
	streams := map[levelSource]bool{}

	for _, sessions := range m.m {
		for _, session := range sessions {
			provider, ok := session.(levelSourceProvider)
			if !ok {
				continue
			}

			stream, _ := provider.LevelSource()
			if stream.isOutput {
				continue
			}

			streams[stream] = true
			if m.knownStreams[stream] {
				continue
			}

			for target, volume := range m.targetVolumes {
				if !m.sessionMatchesKey(session, target) {
					continue
				}

				pending, ok := m.pendingVolumes[target]
				if !ok {
					pending = &pendingVolume{volume: volume, streams: map[levelSource]bool{}}
					m.pendingVolumes[target] = pending
				}

				// or else it's for all of them already
				if pending.streams != nil {
					pending.streams[stream] = true
					pending.settledAt = time.Now().Add(sessionSettleTime)
				}
			}
		}
	}

	m.knownStreams = streams
}

// returns true if a session is not currently mapped to any slider, false otherwise
// special sessions (master, system, mic) and device-specific sessions always count as mapped,
// even when absent from the config. this makes sense for every current feature that uses "unmapped sessions"
func (m *sessionMap) sessionMapped(session Session) bool {

	// count master/system/mic as mapped
	if funk.ContainsString([]string{masterSessionName, systemSessionName, inputSessionName}, session.Key()) {
		return true
	}

	// count device sessions as mapped
	if deviceSessionKeyPattern.MatchString(session.Key()) {
		return true
	}

	matchFound := false

	// look through the actual mappings
	m.deej.config.sliderMapping().iterate(func(sliderIdx int, targets []string) {
		for _, target := range targets {

			// ignore special transforms
			if targetHasSpecialTransform(target) {
				continue
			}

			if m.sessionMatchesKey(session, strings.ToLower(target)) {
				matchFound = true
				return
			}
		}
	})

	return matchFound
}

func (m *sessionMap) sessionMatchesKey(session Session, key string) bool {
	if key == session.Key() {
		return true
	}

	aliasProvider, ok := session.(sessionAliasProvider)
	if !ok {
		return false
	}

	normalizedKey := util.NormalizeName(key)
	if normalizedKey == "" {
		return false
	}

	// the key itself counts as well, so that e.g. "some app" can be written as "some-app"
	for _, alias := range append([]string{session.Key()}, aliasProvider.Aliases()...) {
		if util.NormalizeName(alias) == normalizedKey {
			return true
		}
	}

	return false
}

func (m *sessionMap) handleSliderMoveEvent(event SliderMoveEvent) {
	previousPosition, ok := m.sliderPositions[event.SliderID]
	if !ok {
		previousPosition = event.PercentValue
	}
	m.sliderPositions[event.SliderID] = event.PercentValue

	// first of all, ensure our session map isn't moldy
	if m.lastSessionRefresh.Add(maxTimeBetweenSessionRefreshes).Before(time.Now()) {
		m.logger.Debug("Stale session map detected on slider move, refreshing")
		m.refreshSessions(true)
	}

	// get the targets mapped to this slider from the config
	targets, ok := m.deej.config.sliderMapping().get(event.SliderID)

	// if slider not found in config, silently ignore
	if !ok {
		return
	}

	// targets that need another look, because they weren't found or couldn't be adjusted
	retryTargets := []string{}
	adjustmentFailed := false

	for _, target := range targets {

		// nobody touched this slider, so don't mess with whichever app happens to be focused right now
		if event.Initial && movesGradually(target) {
			continue
		}

		if isSpecialTarget(target, specialTargetBrightness) {
			m.brightness.turn(previousPosition, event.PercentValue)
			continue
		}

		found, err := m.moveTargetVolume(target, previousPosition, event.PercentValue)
		if err != nil {
			m.logger.Debugw("Volume adjustment failed, refreshing sessions and retrying", "target", target, "error", err)
			adjustmentFailed = true
		}

		if !found || err != nil {
			retryTargets = append(retryTargets, target)
		}
	}

	if len(retryTargets) == 0 {
		return
	}

	// if a target wasn't found, its process could've opened since the last refresh. if it hasn't, the cooldown
	// will take care to not spam it up. if a target couldn't be adjusted, its session has probably been replaced
	// (e.g. because the default output changed) or the audio server restarted, so force a refresh
	m.refreshSessions(adjustmentFailed)

	for _, target := range retryTargets {
		if _, err := m.moveTargetVolume(target, previousPosition, event.PercentValue); err != nil {
			m.logger.Warnw("Failed to set target session volume after refresh", "target", target, "error", err)
		}
	}
}

// adjustTargetVolume applies the requested volume to every session matching the
// given target, or if there are any streams given, just to those. It reports
// whether there were any and, if an adjustment failed, the last error encountered.
func (m *sessionMap) adjustTargetVolume(target string, volume float32, streams map[levelSource]bool) (bool, error) {
	sessions := m.sessionsForTarget(target)

	var lastError error

	for _, session := range sessions {
		if provider, ok := session.(levelSourceProvider); ok && streams != nil {
			if stream, _ := provider.LevelSource(); !streams[stream] {
				continue
			}
		}

		if err := setSessionVolume(session, volume); err != nil {
			lastError = fmt.Errorf("adjust session %q: %w", session.Key(), err)
		}
	}

	return len(sessions) > 0, lastError
}

// moveTargetVolume is adjustTargetVolume for when a slider moves: if the target
// isn't available right now, the volume is applied once it is.
func (m *sessionMap) moveTargetVolume(target string, previousPosition float32, volume float32) (bool, error) {
	if movesGradually(target) {
		return m.adjustTargetVolumeGradually(target, previousPosition, volume)
	}

	found, err := m.adjustTargetVolume(target, volume, nil)

	// special targets aren't worth waiting for, by then they'd refer to something else
	if targetHasSpecialTransform(target) {
		return found, err
	}

	target = strings.ToLower(target)
	pending := &pendingVolume{volume: volume}

	// this session could be so new that its initial volume is yet to be set, which would undo this
	if found && err == nil {
		pending.settledAt = time.Now().Add(sessionSettleTime)
	}

	m.pendingVolumes[target] = pending
	m.targetVolumes[target] = volume

	return found, err
}

// applyPendingVolumes applies slider values that were waiting for their session
// to appear, and makes sure that they stick
func (m *sessionMap) applyPendingVolumes() {
	for target, pending := range m.pendingVolumes {
		found, err := m.adjustTargetVolume(target, pending.volume, pending.streams)

		switch {
		case !found || err != nil:
			pending.settledAt = time.Time{}

		case pending.settledAt.IsZero():
			m.logger.Debugw("Applied slider value to new session", "target", target, "to", pending.volume)
			pending.settledAt = time.Now().Add(sessionSettleTime)

		case time.Now().After(pending.settledAt):
			delete(m.pendingVolumes, target)
		}
	}
}

func (m *sessionMap) hasSettlingVolumes() bool {
	for _, pending := range m.pendingVolumes {
		if !pending.settledAt.IsZero() {
			return true
		}
	}

	return false
}

// adjustTargetVolumeGradually changes every session starting from its own volume.
// It only fails if that didn't work for any of them, since trying again would
// change the others twice
func (m *sessionMap) adjustTargetVolumeGradually(target string, from float32, to float32) (bool, error) {
	sessions := m.sessionsForTarget(target)

	var lastError error
	adjusted := false

	for _, session := range sessions {
		volume := session.GetVolume()

		if stale, ok := session.(staleAwareSession); ok && stale.IsStale() {
			lastError = fmt.Errorf("adjust session %q: session is stale", session.Key())
			continue
		}

		// even tiny changes count here, since they add up
		if err := session.SetVolume(moveGradually(volume, from, to)); err != nil {
			lastError = fmt.Errorf("adjust session %q: %w", session.Key(), err)
			continue
		}
		adjusted = true
	}

	if adjusted {
		return true, nil
	}

	return len(sessions) > 0, lastError
}

// moveGradually returns the new volume for when a slider moves between two
// positions, but isn't necessarily where the volume is, because what it controls
// has changed in the meantime. The volume moves in the same direction without
// jumping, and they meet at the end of the slider at the latest.
func moveGradually(volume float32, from float32, to float32) float32 {
	switch {
	case math.Abs(float64(volume-from)) < caughtUpTolerance:
		return to
	case to < from:
		return volume * to / from
	case to > from && volume >= 1:
		return volume // apps can be above 100%, and the formula would make those quieter
	case to > from:
		return 1 - (1-volume)*(1-to)/(1-from)
	}

	return volume
}

func setSessionVolume(session Session, volume float32) error {
	currentVolume := session.GetVolume()

	if stale, ok := session.(staleAwareSession); ok && stale.IsStale() {
		return errors.New("session is stale")
	}

	if math.Abs(float64(currentVolume-volume)) < volumeTolerance {
		return nil
	}

	return session.SetVolume(volume)
}

func targetHasSpecialTransform(target string) bool {
	return strings.HasPrefix(strings.ToLower(target), specialTargetTransformPrefix)
}

func isSpecialTarget(target string, name string) bool {
	return strings.ToLower(target) == specialTargetTransformPrefix+name
}

// movesGradually tells whether something can have an entirely different volume than its slider's
// position. The slider then changes it from there, instead of making it jump
func movesGradually(target string) bool {
	return isSpecialTarget(target, specialTargetCurrentWindow) || isSpecialTarget(target, specialTargetBrightness)
}

// sessionsForTarget returns all sessions a target from the config refers to at the moment
func (m *sessionMap) sessionsForTarget(target string) []Session {

	// start by ignoring the case
	target = strings.ToLower(target)

	if !targetHasSpecialTransform(target) {
		return m.get(target)
	}

	// select the transformation based on its name
	switch strings.TrimPrefix(target, specialTargetTransformPrefix) {

	// get current active window
	case specialTargetCurrentWindow:
		if sessions := m.withoutOwnSlider(m.focusedSessions()); len(sessions) > 0 {
			return sessions
		}

		// there's nothing to control in this window, so stay with the one from before
		return m.recentlyFocusedSessions()

	// get currently unmapped sessions
	case specialTargetAllUnmapped:
		return m.unmappedSessions
	}

	return nil
}

// withoutOwnSlider leaves out apps that have their own slider
func (m *sessionMap) withoutOwnSlider(sessions []Session) []Session {
	unmapped := []Session{}
	for _, session := range sessions {
		if !m.sessionMapped(session) {
			unmapped = append(unmapped, session)
		}
	}

	return unmapped
}

// recentlyFocusedSessions returns the sessions of the last active window that has
// any, apart from apps with their own slider
func (m *sessionMap) recentlyFocusedSessions() []Session {
	if len(m.unmappedSessions) == 0 {
		return nil
	}

	windows, err := util.GetRecentWindowNames()
	if err != nil {
		return nil // see focusedSessions
	}

	for _, nameGroups := range windows {
		if sessions := m.withoutOwnSlider(m.firstMatch(nameGroups)); len(sessions) > 0 {
			return sessions
		}
	}

	return nil
}

// focusedSessions returns the sessions of the currently active window
func (m *sessionMap) focusedSessions() []Session {
	nameGroups, err := util.GetCurrentWindowNames()

	// silently ignore errors here, as this is on deej's "hot path" (and
	// the active window may be unavailable, or niri may not be running)
	if err != nil {
		return nil
	}

	return m.firstMatch(nameGroups)
}

// firstMatch returns the sessions for the first group of names that has any
func (m *sessionMap) firstMatch(nameGroups [][]string) []Session {
	for _, names := range nameGroups {
		if sessions := m.get(names...); len(sessions) > 0 {
			return sessions
		}
	}

	return nil
}

func (m *sessionMap) add(value Session) {
	key := value.Key()
	m.m[key] = append(m.m[key], value)

	aliasProvider, ok := value.(sessionAliasProvider)
	if !ok {
		return
	}

	if m.aliases == nil {
		m.aliases = make(map[string][]Session)
	}

	for _, alias := range append([]string{key}, aliasProvider.Aliases()...) {
		if alias = util.NormalizeName(alias); alias != "" {
			m.aliases[alias] = append(m.aliases[alias], value)
		}
	}
}

// get returns every session that goes by any of the given names, without duplicates
func (m *sessionMap) get(names ...string) []Session {
	sessions := []Session{}
	seen := map[Session]bool{}

	for _, name := range names {
		name = strings.ToLower(name)

		matches := append([]Session{}, m.m[name]...)
		if normalizedName := util.NormalizeName(name); normalizedName != "" {
			matches = append(matches, m.aliases[normalizedName]...)
		}

		for _, session := range matches {
			if !seen[session] {
				seen[session] = true
				sessions = append(sessions, session)
			}
		}
	}

	return sessions
}

func (m *sessionMap) clear() {
	m.logger.Debug("Releasing and clearing all audio sessions")

	for key, sessions := range m.m {
		for _, session := range sessions {
			session.Release()
		}

		delete(m.m, key)
	}

	m.aliases = make(map[string][]Session)

	m.logger.Debug("Session map cleared")
}

func (m *sessionMap) String() string {
	sessionCount := 0

	for _, value := range m.m {
		sessionCount += len(value)
	}

	return fmt.Sprintf("<%d audio sessions>", sessionCount)
}
