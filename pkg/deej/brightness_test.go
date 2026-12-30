package deej

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestMoveGradually(t *testing.T) {
	near := func(a float32, b float32) bool { return a-b < 0.001 && b-a < 0.001 }

	for _, test := range []struct{ volume, from, to, want float32 }{
		{1, 0.43, 0.4, 0.93},  // a bit quieter instead of jumping to 0.4
		{1, 0.43, 0.5, 1},     // can't get any louder
		{0.2, 0.8, 0.9, 0.6},  // half of the way that's left for the slider
		{0.2, 0.8, 0.4, 0.1},  // same, but down
		{0.5, 0.5, 0.7, 0.7},  // they're equal
		{0.51, 0.5, 0.7, 0.7}, // almost equal
		{0.6, 0.3, 0, 0},      // both ends can be reached
		{0.6, 0.3, 1, 1},      //
		{0.6, 0, 0.5, 0.8},    // leaving both ends
		{0.6, 1, 0.5, 0.3},    //
		{0.6, 0.3, 0.3, 0.6},  // didn't move
		{1.5, 0.5, 0.6, 1.5},  // above 100%, turning up must not make it quieter
		{1.5, 0.5, 0.4, 1.2},  // but it can be turned down
	} {
		if got := moveGradually(test.volume, test.from, test.to); !near(got, test.want) {
			t.Errorf("%+v: got %v", test, got)
		}
	}
}

func TestParseMonitors(t *testing.T) {
	got, others := parseMonitors(`Invalid display
   I2C bus:          /dev/i2c-8
   DRM connector:    card1-HDMI-A-1
   Monitor:          HWP:HP S2031:123

Display 1
   I2C bus:          /dev/i2c-11
   DRM connector:    card1-DP-3
   Monitor:          GSM:LG ULTRAGEAR:456

Invalid display
   I2C bus:          /dev/i2c-3
   DRM connector:    card1-eDP-1
   Monitor:          ABC::

Invalid display
   I2C bus:          /dev/i2c-4
`)

	if want := []monitor{{name: "LG ULTRAGEAR", bus: "11"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if want := []otherMonitor{{Name: "HP S2031", Connector: "HDMI-A-1"}}; !reflect.DeepEqual(others, want) {
		t.Errorf("got %+v, want %+v", others, want)
	}
}

type fakeDDCUtil struct {
	lock       sync.Mutex
	commands   []string
	brightness string
	broken     bool
}

func (f *fakeDDCUtil) run(args ...string) (string, error) {
	time.Sleep(20 * time.Millisecond)

	f.lock.Lock()
	defer f.lock.Unlock()
	f.commands = append(f.commands, args[0])

	switch {
	case f.broken:
		return "", errors.New("broken")
	case args[0] == "detect":
		return "Display 1\n   I2C bus:  /dev/i2c-4\n   Monitor:  A:B:C\n", nil
	case args[0] == "setvcp":
		f.brightness = args[2]
	}

	return "VCP 10 C " + f.brightness + " 100\n", nil
}

func (f *fakeDDCUtil) state() (string, string) {
	f.lock.Lock()
	defer f.lock.Unlock()

	return f.brightness, strings.Join(f.commands, " ")
}

func TestBrightness(t *testing.T) {
	fake := &fakeDDCUtil{brightness: "20"}
	b := newBrightnessControl(zap.NewNop().Sugar())
	b.run = fake.run
	go b.work()
	defer close(b.stop)

	// turn from the middle to the end and then back a bit, much faster than the monitor can follow
	position := float32(0.5)
	for i := 0; i < 50; i++ {
		b.turn(position, position+0.01)
		position += 0.01
	}
	time.Sleep(200 * time.Millisecond)

	brightness, commands := fake.state()
	if brightness != "100" {
		t.Errorf("got brightness %s, want 100", brightness)
	}
	if count := strings.Count(commands, "setvcp"); count > 3 {
		t.Errorf("slider moves weren't combined: %s", commands)
	}
	if !strings.HasPrefix(commands, "detect getvcp setvcp") {
		t.Errorf("expected to start with the actual brightness: %s", commands)
	}

	// an unplugged monitor is looked for again
	fake.lock.Lock()
	fake.broken = true
	fake.lock.Unlock()
	b.turn(1, 0.5)
	time.Sleep(100 * time.Millisecond)
	if monitors := b.describe(); len(monitors) != 0 {
		t.Errorf("unplugged monitor is still there: %v", monitors)
	}
}

func TestBrightnessIsLeftAloneOnStartup(t *testing.T) {
	config := &CanonicalConfig{SliderMapping: newSliderMap()}
	config.SliderMapping.set(0, []string{"deej.brightness"})

	fake := &fakeDDCUtil{brightness: "20"}
	m, _ := newSessionMap(&Deej{config: config}, zap.NewNop().Sugar(), &fakeSessionFinder{})
	m.lastSessionRefresh = time.Now()
	m.brightness.run = fake.run
	go m.brightness.work()
	defer close(m.brightness.stop)

	m.handleSliderMoveEvent(SliderMoveEvent{SliderID: 0, PercentValue: 1, Initial: true})
	time.Sleep(50 * time.Millisecond)
	if _, commands := fake.state(); commands != "" {
		t.Errorf("unexpected commands: %s", commands)
	}

	m.handleSliderMoveEvent(SliderMoveEvent{SliderID: 0, PercentValue: 0.5})
	time.Sleep(150 * time.Millisecond)
	if brightness, _ := fake.state(); brightness != "10" {
		t.Errorf("got brightness %s, want 10", brightness)
	}
}

func TestMonitorComesBack(t *testing.T) {
	broken := false
	b := newBrightnessControl(zap.NewNop().Sugar())
	b.run = func(args ...string) (string, error) {
		if args[0] == "detect" {
			return "Display 1\n   I2C bus:  /dev/i2c-1\nDisplay 2\n   I2C bus:  /dev/i2c-2\n", nil
		}
		if broken && strings.Contains(strings.Join(args, " "), "--bus 2") {
			return "", errors.New("it's off")
		}
		return "VCP 10 C 50 100\n", nil
	}

	expect := func(want int) {
		t.Helper()
		b.read()
		if len(b.monitors) != want {
			t.Errorf("got %d monitors, want %d", len(b.monitors), want)
		}
	}

	expect(2)
	broken = true
	expect(1)
	broken = false
	b.lastDetect = b.lastDetect.Add(-missingMonitorDetectInterval)
	expect(2)
}
