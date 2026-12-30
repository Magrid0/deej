package deej

import (
	"testing"
	"time"

	"go.uber.org/zap"
)

type fakeSession struct {
	baseSession

	volume   float32
	stale    bool
	aliases  []string
	setCalls int
}

func (s *fakeSession) GetVolume() float32 {
	return s.volume
}

func (s *fakeSession) SetVolume(v float32) error {
	s.volume = v
	s.setCalls++
	return nil
}

func (s *fakeSession) IsStale() bool {
	return s.stale
}

func (s *fakeSession) Aliases() []string {
	return s.aliases
}

func (s *fakeSession) Release() {}

type fakeSessionFinder struct {
	sessions []Session
}

func (f *fakeSessionFinder) GetAllSessions() ([]Session, error) {
	return f.sessions, nil
}

func (f *fakeSessionFinder) Release() error {
	return nil
}

func TestSessionMapFindsSessionByNormalizedAlias(t *testing.T) {
	session := &fakeSession{
		baseSession: baseSession{name: "wine64-preloader"},
		aliases:     []string{"WatchDogs2"},
	}

	m := newTestSessionMap(&fakeSessionFinder{}, nil)

	m.add(session)

	matches := m.get("Watch_Dogs 2")
	if len(matches) == 0 {
		t.Fatal("expected to find session by normalized title")
	}

	if len(matches) != 1 || matches[0] != session {
		t.Fatalf("unexpected alias matches: %#v", matches)
	}

	exactMatches := m.get("wine64-preloader")
	if len(exactMatches) != 1 || exactMatches[0] != session {
		t.Fatalf("unexpected exact matches: %#v", exactMatches)
	}
}

func TestSessionMapFindsTauonByProcessAlias(t *testing.T) {
	session := &fakeSession{
		baseSession: baseSession{name: "tauon"},
		aliases:     []string{"tauon", "tauonmb"},
	}

	m := newTestSessionMap(&fakeSessionFinder{}, nil)

	m.add(session)

	matches := m.get("tauonmb")
	if len(matches) == 0 {
		t.Fatal("expected to find Tauon by its process name")
	}

	if len(matches) != 1 || matches[0] != session {
		t.Fatalf("unexpected alias matches: %#v", matches)
	}
}

func TestHandleSliderMoveEventAdjustsEveryTargetOnOneSlider(t *testing.T) {
	firefox := &fakeSession{baseSession: baseSession{name: "firefox"}}
	discord := &fakeSession{baseSession: baseSession{name: "discord"}}

	config := &CanonicalConfig{SliderMapping: newSliderMap()}
	config.SliderMapping.set(1, []string{"firefox", "discord"})

	m := &sessionMap{
		deej:   &Deej{config: config},
		logger: zap.NewNop().Sugar(),
		m: map[string][]Session{
			"firefox": {firefox},
			"discord": {discord},
		},
		targetVolumes:      map[string]float32{},
		sliderPositions:    map[int]float32{},
		sessionFinder:      &fakeSessionFinder{},
		pendingVolumes:     map[string]*pendingVolume{},
		lastSessionRefresh: time.Now(),
	}

	m.handleSliderMoveEvent(SliderMoveEvent{SliderID: 1, PercentValue: 0.42})

	for name, session := range map[string]*fakeSession{"firefox": firefox, "discord": discord} {
		if session.setCalls != 1 {
			t.Fatalf("%s session was adjusted %d time(s), want 1", name, session.setCalls)
		}

		if session.volume != 0.42 {
			t.Fatalf("%s session volume = %v, want 0.42", name, session.volume)
		}
	}
}

func TestHandleSliderMoveEventRetriesStaleSession(t *testing.T) {
	oldSession := &fakeSession{
		baseSession: baseSession{name: "firefox"},
		stale:       true,
	}
	newSession := &fakeSession{
		baseSession: baseSession{name: "firefox"},
	}

	config := &CanonicalConfig{SliderMapping: newSliderMap()}
	config.SliderMapping.set(1, []string{"firefox"})

	m := &sessionMap{
		recentApps:         &recentApps{},
		deej:               &Deej{config: config},
		logger:             zap.NewNop().Sugar(),
		m:                  map[string][]Session{"firefox": {oldSession}},
		pendingVolumes:     map[string]*pendingVolume{},
		targetVolumes:      map[string]float32{},
		sliderPositions:    map[int]float32{},
		sessionFinder:      &fakeSessionFinder{sessions: []Session{newSession}},
		lastSessionRefresh: time.Now(),
	}

	m.handleSliderMoveEvent(SliderMoveEvent{SliderID: 1, PercentValue: 0.5})

	if oldSession.setCalls != 0 {
		t.Fatalf("stale session was adjusted %d time(s), want 0", oldSession.setCalls)
	}

	if newSession.setCalls != 1 {
		t.Fatalf("replacement session was adjusted %d time(s), want 1", newSession.setCalls)
	}

	if newSession.volume != 0.5 {
		t.Fatalf("replacement session volume = %v, want 0.5", newSession.volume)
	}
}

func newTestSessionMap(finder SessionFinder, mapping map[int][]string) *sessionMap {
	config := &CanonicalConfig{SliderMapping: newSliderMap()}
	for slider, targets := range mapping {
		config.SliderMapping.set(slider, targets)
	}

	m, err := newSessionMap(&Deej{config: config}, zap.NewNop().Sugar(), finder)
	if err != nil {
		panic(err)
	}

	return m
}

func TestVolumeIsAppliedOnceAppStartsPlaying(t *testing.T) {
	spotify := &fakeSession{baseSession: baseSession{name: "Spotify"}, volume: 1}
	tauon := &fakeSession{baseSession: baseSession{name: "tauon"}, volume: 1}

	finder := &fakeSessionFinder{sessions: []Session{spotify}}
	m := newTestSessionMap(finder, map[int][]string{4: {"Spotify", "Tauon"}})
	m.refreshSessions(true)

	m.handleSliderMoveEvent(SliderMoveEvent{SliderID: 4, PercentValue: 0.3})

	if spotify.volume != 0.3 {
		t.Fatalf("spotify volume = %v, want 0.3", spotify.volume)
	}

	finder.sessions = []Session{spotify, tauon}
	m.refreshSessions(true)

	if tauon.volume != 0.3 {
		t.Fatalf("tauon volume = %v, want 0.3 as soon as it appears", tauon.volume)
	}

	// new sessions may get their volume overwritten while they're being set up
	tauon.volume = 1
	m.applyPendingVolumes()

	if tauon.volume != 0.3 {
		t.Fatalf("tauon volume = %v, want it restored to 0.3", tauon.volume)
	}

	// but once that's over, don't fight with other volume controls
	m.pendingVolumes["tauon"].settledAt = time.Now().Add(-time.Second)
	m.applyPendingVolumes()
	tauon.volume = 0.8
	m.refreshSessions(true)

	if tauon.volume != 0.8 {
		t.Fatalf("tauon volume = %v, want it left alone at 0.8", tauon.volume)
	}
}

func TestInitialVolumeSetAfterSliderMoveIsUndone(t *testing.T) {
	game := &fakeSession{baseSession: baseSession{name: "game"}}

	config := &CanonicalConfig{SliderMapping: newSliderMap()}
	config.SliderMapping.set(0, []string{"game"})

	m := &sessionMap{
		deej:               &Deej{config: config},
		logger:             zap.NewNop().Sugar(),
		m:                  map[string][]Session{"game": {game}},
		targetVolumes:      map[string]float32{},
		sliderPositions:    map[int]float32{},
		sessionFinder:      &fakeSessionFinder{},
		pendingVolumes:     map[string]*pendingVolume{},
		lastSessionRefresh: time.Now(),
	}

	// the session is there already, but PipeWire is about to set its initial volume
	m.handleSliderMoveEvent(SliderMoveEvent{SliderID: 0, PercentValue: 0.3})
	game.volume = 1
	m.applyPendingVolumes()

	if game.volume != 0.3 {
		t.Fatalf("got volume %v, want 0.3", game.volume)
	}

	// later changes are made by someone else
	m.pendingVolumes["game"].settledAt = time.Now().Add(-time.Second)
	m.applyPendingVolumes()
	game.volume = 0.8
	m.applyPendingVolumes()

	if game.volume != 0.8 {
		t.Fatalf("got volume %v, want it to be left alone at 0.8", game.volume)
	}
}

func TestUnmappedTargetLeavesMappedSessionsWithSharedAliasAlone(t *testing.T) {
	mapped := &fakeSession{baseSession: baseSession{name: "game"}, aliases: []string{"wine64-preloader"}}
	unmapped := &fakeSession{baseSession: baseSession{name: "wine64-preloader"}}

	m := newTestSessionMap(&fakeSessionFinder{sessions: []Session{mapped, unmapped}},
		map[int][]string{0: {"game"}, 1: {"deej.unmapped"}})
	m.refreshSessions(true)

	m.handleSliderMoveEvent(SliderMoveEvent{SliderID: 1, PercentValue: 0.5})

	if mapped.setCalls != 0 || unmapped.volume != 0.5 {
		t.Fatalf("mapped was adjusted %d time(s), want 0; unmapped volume = %v, want 0.5", mapped.setCalls, unmapped.volume)
	}
}

func TestSpecialTargetsIgnoreCase(t *testing.T) {
	session := &fakeSession{baseSession: baseSession{name: "game"}}

	// this used to panic
	m := newTestSessionMap(&fakeSessionFinder{sessions: []Session{session}}, map[int][]string{0: {"Deej.Unmapped"}})
	m.refreshSessions(true)
	m.handleSliderMoveEvent(SliderMoveEvent{SliderID: 0, PercentValue: 0.5})

	if session.volume != 0.5 {
		t.Fatalf("volume = %v, want 0.5", session.volume)
	}
}

func TestSessionIsFoundByItsOwnNameWithDifferentPunctuation(t *testing.T) {
	session := &fakeSession{baseSession: baseSession{name: "Path of Exile"}}

	m := newTestSessionMap(&fakeSessionFinder{}, nil)
	m.add(session)

	if matches := m.get("path-of-exile"); len(matches) != 1 {
		t.Fatalf("got %d matches, want 1", len(matches))
	}
}

func TestSliderMapCanBeUsedWhileIterating(t *testing.T) {
	config := &CanonicalConfig{SliderMapping: newSliderMap()}
	config.SliderMapping.set(0, []string{"deej.current", "firefox"})

	done := make(chan struct{})
	go func() {
		config.SliderMapping.iterate(func(int, []string) {
			config.SliderMapping.iterate(func(int, []string) {})
			config.SliderMapping.get(0)
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("using the slider map while iterating over it blocks")
	}
}

func TestGradualChangeIsNotRepeated(t *testing.T) {
	working := &fakeSession{baseSession: baseSession{name: "a"}, volume: 0.8}
	gone := &fakeSession{baseSession: baseSession{name: "b"}, stale: true}

	m := newTestSessionMap(&fakeSessionFinder{}, nil)
	m.unmappedSessions = []Session{gone, working, gone}

	if found, err := m.adjustTargetVolumeGradually("deej.unmapped", 0.5, 0.25); !found || err != nil {
		t.Errorf("got %v, %v, which causes another try", found, err)
	}
	if working.volume != 0.4 {
		t.Errorf("got volume %v, want 0.4", working.volume)
	}

	m.unmappedSessions = []Session{gone}
	if _, err := m.adjustTargetVolumeGradually("deej.unmapped", 0.5, 0.25); err == nil {
		t.Error("expected an error if nothing could be adjusted")
	}
}
