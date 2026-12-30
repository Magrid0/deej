package deej

import (
	"io/ioutil"
	"net"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestSavingSettingsKeepsTheRestOfTheConfig(t *testing.T) {
	original, err := ioutil.ReadFile("../../config.yaml")
	if err != nil {
		t.Fatal(err)
	}

	inverted := true
	updated, err := updateConfig(append(original, []byte("something_else: [1, 2] # mine\n")...), configSettings{
		SliderMapping:   map[int][]string{0: {"mic"}, 1: {"firefox", "My Game: Part 2"}, 3: nil, 7: {"true"}},
		SliderNames:     map[int]string{2: "Current", 3: ""},
		SliderAlignment: map[int]int{1: -12, 2: 0},
		InvertSliders:   &inverted,
	})
	if err != nil {
		t.Fatal(err)
	}

	// all other lines have to be exactly the same, which includes comments and empty lines
	want := string(original) + "something_else: [1, 2] # mine\nslider_names:\n  2: Current\nslider_alignment:\n  1: -12\n"
	want = strings.Replace(want, "  0: master\n", "  0: mic\n", 1)
	want = strings.Replace(want, "  1: firefox\n", "  1: [firefox, 'My Game: Part 2']\n", 1)
	want = strings.Replace(want, "  3: discord\n", "", 1)
	want = strings.Replace(want, "  4: spotify\n", "  4: spotify\n  7: \"true\"\n", 1)
	want = strings.Replace(want, "invert_sliders: false\n", "invert_sliders: true\n", 1)

	if string(updated) != want {
		t.Errorf("got:\n%s\nwant:\n%s", updated, want)
	}
}

func TestSavedTextIsReadTheSame(t *testing.T) {
	names := map[int]string{0: "yes", 1: "On", 2: "y", 3: "007", 4: "1:30", 5: "null", 6: "~", 7: "a # b", 8: "7 Days: to Die", 9: "-.5", 10: "#1"}

	directory, _ := os.Getwd()
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(directory)

	mapping := map[int][]string{20: {"no", "2048"}}
	for slider, name := range names {
		mapping[slider] = []string{name}
	}
	content, err := updateConfig(nil, configSettings{SliderNames: names, SliderMapping: mapping})
	if err != nil {
		t.Fatal(err)
	}
	if err := ioutil.WriteFile(userConfigFilepath, content, 0600); err != nil {
		t.Fatal(err)
	}

	config, err := NewConfig(zap.NewNop().Sugar(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Load(); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(config.SliderNames, names) {
		t.Errorf("got names %q, want %q", config.SliderNames, names)
	}
	if !reflect.DeepEqual(config.SliderMapping.m, mapping) {
		t.Errorf("got targets %q, want %q", config.SliderMapping.m, mapping)
	}
}

func TestRestoredSliderGoesBackInOrder(t *testing.T) {
	original := "slider_mapping:\n  0: master # all\n  1: firefox\n  2: mpv\n"

	removed, err := updateConfig([]byte(original), configSettings{SliderMapping: map[int][]string{1: nil}})
	if err != nil || strings.Contains(string(removed), "firefox") {
		t.Fatalf("got %q, %v", removed, err)
	}

	restored, err := updateConfig(removed, configSettings{SliderMapping: map[int][]string{1: {"firefox"}}})
	if err != nil || string(restored) != original {
		t.Errorf("got %q, %v, want %q", restored, err, original)
	}
}

func TestUnsavableSettings(t *testing.T) {
	long, control, color := strings.Repeat("a", 201), "a\nb", "red"

	for name, settings := range map[string]configSettings{
		"negative slider": {SliderMapping: map[int][]string{-1: {"a"}}},
		"empty target":    {SliderMapping: map[int][]string{1: {" "}}},
		"long target":     {SliderMapping: map[int][]string{1: {long}}},
		"line break":      {SliderNames: map[int]string{1: control}},
		"color":           {SliderColors: map[int]string{1: color}},
		"alignment":       {SliderAlignment: map[int]int{1: 181}},
		"noise reduction": {NoiseReduction: &color},
	} {
		if settings.validate() == nil {
			t.Errorf("%s: expected an error", name)
		}
	}

	// don't replace a file that's in the middle of being edited
	for _, content := range []string{"slider_mapping: [", "- a\n", "slider_mapping: 5\n"} {
		if _, err := updateConfig([]byte(content), configSettings{SliderMapping: map[int][]string{0: {"a"}}}); err == nil {
			t.Errorf("config %q: expected an error", content)
		}
	}

	for _, content := range []string{"", "# just a comment\n", "slider_mapping:\n"} {
		updated, err := updateConfig([]byte(content), configSettings{SliderMapping: map[int][]string{0: {"a"}}})
		if err != nil || !strings.Contains(string(updated), "slider_mapping:\n  0: a\n") {
			t.Errorf("config %q: got %q, %v", content, updated, err)
		}
	}
}

func TestStuckClientDoesNotBlock(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	logger := zap.NewNop().Sugar()
	deej := &Deej{config: &CanonicalConfig{SliderMapping: newSliderMap()}}
	deej.sessions, _ = newSessionMap(deej, logger, &fakeSessionFinder{})
	control := newControlServer(deej, logger)
	control.start()
	defer control.close()

	path := os.Getenv("XDG_RUNTIME_DIR") + "/" + controlSocketName
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("socket: %v, %v", info, err)
	}

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// this never reads anything
	conn.Write([]byte(`{"type": "watch", "topics": ["positions"]}` + "\n"))
	time.Sleep(50 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		for i := 0; i < 50000; i++ {
			control.setPositions([]int{i, 1, 2, 3, 4}, []float32{0, 0, 0, 0, 0})
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("a client that doesn't read blocks deej")
	}
}

func TestToMeterLevel(t *testing.T) {
	for _, test := range []struct {
		amplitude float64
		volume    float32
		want      float32
	}{
		{0, 1, 0},
		{0.5, 0, 0},
		{0.001, 1, 0},
		{1, 1, 1},
		{0.0224, 1, 0.5},       // -33 dB
		{0.0224 * 8, 0.5, 0.5}, // 8 times the amplitude, but half the volume
	} {
		if got := toMeterLevel(test.amplitude, test.volume); got != test.want {
			t.Errorf("%+v: got %v", test, got)
		}
	}
}
