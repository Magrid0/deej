package deej

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"go.uber.org/zap"
)

func TestSliderMappingAcceptsYAMLList(t *testing.T) {
	config := viper.New()
	config.SetConfigType(configType)

	const rawConfig = `
slider_mapping:
  0: master
  1: [firefox, discord]
  2:
    - deej.current
    - mpv
`

	if err := config.ReadConfig(strings.NewReader(rawConfig)); err != nil {
		t.Fatalf("parse config: %v", err)
	}

	m := sliderMapFromConfigs(config.GetStringMapStringSlice(configKeySliderMapping), nil)

	tests := map[int][]string{
		0: {"master"},
		1: {"firefox", "discord"},
		2: {"deej.current", "mpv"},
	}

	for slider, want := range tests {
		got, ok := m.get(slider)
		if !ok {
			t.Fatalf("slider %d is not mapped", slider)
		}

		if len(got) != len(want) {
			t.Fatalf("slider %d targets = %#v, want %#v", slider, got, want)
		}

		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("slider %d targets = %#v, want %#v", slider, got, want)
			}
		}
	}
}

type fakeNotifier struct{}

func (fakeNotifier) Notify(title string, message string) {}

func TestConfigReloadsHoweverItIsSaved(t *testing.T) {
	dir, target := t.TempDir(), filepath.Join(t.TempDir(), "actual.yaml")

	previousDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(previousDir)

	write := func(path string, slider0 string) {
		if err := ioutil.WriteFile(path, []byte("slider_mapping:\n  0: "+slider0+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	write(userConfigFilepath, "initial")

	config, err := NewConfig(zap.NewNop().Sugar(), fakeNotifier{})
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}

	reloads := config.SubscribeToChanges()
	stopped := make(chan struct{})
	go func() {
		config.WatchConfigFileChanges()
		close(stopped)
	}()
	time.Sleep(100 * time.Millisecond)

	steps := []struct {
		name string
		save func()
	}{
		{"in-place", func() { write(userConfigFilepath, "in-place") }},
		{"replaced", func() { write("new", "replaced"); os.Rename("new", userConfigFilepath) }},
		{"recreated", func() { os.Remove(userConfigFilepath); write(userConfigFilepath, "recreated") }},
		{"symlink", func() {
			write(target, "symlink")
			os.Remove(userConfigFilepath)
			os.Symlink(target, userConfigFilepath)
		}},
		{"symlink-target", func() { write(target, "symlink-target") }},
	}

	for _, step := range steps {
		step.save()

		select {
		case <-reloads:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: config wasn't reloaded", step.name)
		}

		if targets, _ := config.sliderMapping().get(0); len(targets) != 1 || targets[0] != step.name {
			t.Fatalf("%s: slider 0 targets = %v", step.name, targets)
		}
	}

	config.StopWatchingConfigFile()
	<-stopped
}
