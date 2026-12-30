package deej

import (
	"fmt"
	"io/ioutil"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func recentAppsNamed(names ...string) []recentApp {
	apps := []recentApp{}
	for _, name := range names {
		apps = append(apps, recentApp{Name: name, Target: strings.ToLower(name)})
	}

	return apps
}

func (r *recentApps) names() string {
	names := []string{}
	for _, app := range r.apps {
		names = append(names, app.Name)
	}

	return strings.Join(names, " ")
}

func TestRecentAppsOrder(t *testing.T) {
	r := loadRecentApps(zap.NewNop().Sugar(), "")

	for _, step := range []struct {
		playing string
		changes bool
		want    string
	}{
		{"", false, ""},
		{"Spotify Game", true, "Spotify Game"},
		{"Game Spotify", false, "Spotify Game"}, // the audio server's order means nothing
		{"Game", true, "Game Spotify"},
		{"Game Firefox", true, "Firefox Game Spotify"},
		{"", false, "Firefox Game Spotify"},
		{"Spotify", true, "Spotify Firefox Game"},
	} {
		if changed := r.update(recentAppsNamed(strings.Fields(step.playing)...)); changed != step.changes {
			t.Errorf("playing %q: changed = %v", step.playing, changed)
		}
		if r.names() != step.want {
			t.Errorf("playing %q: got %q, want %q", step.playing, r.names(), step.want)
		}
	}

	if left := r.except([]appInfo{{Name: "Fire fox", Target: "Fire-Fox"}}); len(left) != 2 || left[0].Name != "Spotify" {
		t.Errorf("got %v, want everything except for Firefox", left)
	}

	for i := 0; i < 50; i++ {
		r.update(recentAppsNamed(fmt.Sprint("App", i)))
	}
	if len(r.apps) != maxRecentApps || r.apps[0].Name != "App49" {
		t.Errorf("got %q", r.names())
	}
}

func TestRecentAppsAreStored(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "state", "deej")
	logger := zap.NewNop().Sugar()

	r := loadRecentApps(logger, directory)
	r.update(recentAppsNamed("Spotify", "Game"))
	r.save()

	if r = loadRecentApps(logger, directory); r.names() != "Spotify Game" {
		t.Errorf("got %q", r.names())
	}

	for _, content := range []string{"", "{", `{"name": 1}`, `[{"name": ""}, {"target": "a"}, null]`} {
		if err := ioutil.WriteFile(r.path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if r := loadRecentApps(logger, directory); len(r.apps) != 0 {
			t.Errorf("content %q: got %q", content, r.names())
		}
	}
}
