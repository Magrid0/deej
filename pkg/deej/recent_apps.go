package deej

import (
	"encoding/json"
	"io/ioutil"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"

	"go.uber.org/zap"

	"github.com/omriharel/deej/pkg/deej/util"
)

// recentApps remembers which apps have played something lately, so that they can
// be put on a slider without having to play something at that moment
type recentApps struct {
	logger *zap.SugaredLogger
	path   string // empty if there's nowhere to store them

	lock sync.Mutex
	apps []recentApp // latest first

	saveLock sync.Mutex
}

type recentApp struct {
	Name   string `json:"name"`
	Target string `json:"target"`
}

const (
	maxRecentApps      = 20
	recentAppsFilename = "recent.json"
)

// getStateDirectory returns where to store what deej remembers by itself, or
// nothing if there's no such place
func getStateDirectory() string {
	if runtime.GOOS != "linux" {
		return ""
	}

	if directory := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(directory) {
		return filepath.Join(directory, "deej")
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}

	return filepath.Join(home, ".local", "state", "deej")
}

// loadRecentApps continues where the last deej stopped. Losing this file isn't
// worth more than a debug message
func loadRecentApps(logger *zap.SugaredLogger, directory string) *recentApps {
	r := &recentApps{logger: logger.Named("recent_apps")}
	if directory == "" {
		return r
	}
	r.path = filepath.Join(directory, recentAppsFilename)

	content, err := ioutil.ReadFile(r.path)
	if err != nil {
		r.logger.Debugw("Failed to read recent apps", "error", err)
		return r
	}

	apps := []recentApp{}
	if err := json.Unmarshal(content, &apps); err != nil {
		r.logger.Debugw("Failed to parse recent apps", "error", err)
		return r
	}
	r.apps = mergeRecentApps(nil, apps)

	return r
}

// update moves the apps that are playing to the front, and tells whether that changed anything
func (r *recentApps) update(playing []recentApp) bool {
	r.lock.Lock()
	defer r.lock.Unlock()

	isPlaying := map[string]bool{}
	for _, app := range playing {
		isPlaying[util.NormalizeName(app.Target)] = true
	}

	// those that were at the front already stay in the same order. if one stops,
	// that makes it the first one that isn't playing
	known, others := []recentApp{}, []recentApp{}
	knownTargets := map[string]bool{}
	for _, app := range r.apps {
		key := util.NormalizeName(app.Target)
		knownTargets[key] = true

		if isPlaying[key] {
			known = append(known, app)
		} else {
			others = append(others, app)
		}
	}

	started := []recentApp{}
	for _, app := range playing {
		if !knownTargets[util.NormalizeName(app.Target)] {
			started = append(started, app)
		}
	}

	apps := mergeRecentApps(started, known, others)
	changed := !reflect.DeepEqual(apps, r.apps) && len(apps)+len(r.apps) > 0
	r.apps = apps

	return changed
}

// mergeRecentApps joins lists, without duplicates, incomplete entries or more than there should be
func mergeRecentApps(lists ...[]recentApp) []recentApp {
	merged := []recentApp{}
	seen := map[string]bool{}

	for _, list := range lists {
		for _, app := range list {
			key := util.NormalizeName(app.Target)
			if key == "" || app.Name == "" || seen[key] || len(merged) == maxRecentApps {
				continue
			}

			seen[key] = true
			merged = append(merged, app)
		}
	}

	return merged
}

// save writes the latest list to disk. That can take a while, so it shouldn't
// hold up anything else
func (r *recentApps) save() {
	if r.path == "" {
		return
	}

	r.saveLock.Lock()
	defer r.saveLock.Unlock()

	r.lock.Lock()
	content, err := json.Marshal(r.apps)
	r.lock.Unlock()

	if err == nil {
		err = os.MkdirAll(filepath.Dir(r.path), 0700)
	}
	if err == nil {
		err = replaceFile(r.path, append(content, '\n'), 0600)
	}
	if err != nil {
		r.logger.Debugw("Failed to save recent apps", "error", err)
	}
}

// except returns the apps that aren't in a list of those that are playing
func (r *recentApps) except(playing []appInfo) []recentApp {
	r.lock.Lock()
	defer r.lock.Unlock()

	isPlaying := map[string]bool{}
	for _, app := range playing {
		isPlaying[util.NormalizeName(app.Target)] = true
	}

	apps := []recentApp{}
	for _, app := range r.apps {
		if !isPlaying[util.NormalizeName(app.Target)] {
			apps = append(apps, app)
		}
	}

	return apps
}
