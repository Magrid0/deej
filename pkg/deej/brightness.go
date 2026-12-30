package deej

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// brightnessControl changes the brightness of external monitors with ddcutil.
// That takes about 0.1 s each time, so it happens in its own goroutine. Slider
// moves that arrive in the meantime are combined.
type brightnessControl struct {
	logger *zap.SugaredLogger
	run    func(args ...string) (string, error)
	wake   chan struct{}
	stop   chan struct{}

	// called when the monitors or their brightness might have changed, without holding the lock
	onChange func()

	lock     sync.Mutex
	monitors []monitor
	others   []otherMonitor

	// whether the brightness has to be known even if nobody asks for it
	keepKnown bool

	// what's left to do
	refresh  bool
	turned   bool
	from, to float32

	lastTurn time.Time
	lastRead time.Time // zero if the brightness has to be read before changing it

	// only used by work
	lastDetect time.Time
	missing    bool // whether there are none, or one has stopped answering
	problem    string
}

type monitor struct {
	name       string
	bus        string
	max        int
	brightness float32 // 0 to 1
}

// otherMonitor is one whose brightness can't be controlled
type otherMonitor struct {
	Name      string `json:"name"`
	Connector string `json:"connector"` // e.g. HDMI-A-1, which is what the desktop calls it
}

const (
	ddcutilTimeout = 5 * time.Second

	// the monitor itself and other programs can change the brightness, too
	brightnessMaxAge = 5 * time.Second

	// how often to look for monitors, and how often if any of them is missing
	monitorDetectInterval        = 10 * time.Minute
	missingMonitorDetectInterval = 30 * time.Second
)

var (
	ddcBusPattern        = regexp.MustCompile(`^\s+I2C bus:\s+/dev/i2c-(\d+)`)
	ddcConnectorPattern  = regexp.MustCompile(`^\s+DRM connector:\s+card\d+-(\S+)`)
	ddcMonitorPattern    = regexp.MustCompile(`^\s+Monitor:\s+(.*)$`)
	ddcBrightnessPattern = regexp.MustCompile(`(?m)^VCP 10 C (\d+) (\d+)`)
)

// these are controlled in a different way than external monitors
var builtInConnectorPattern = regexp.MustCompile(`^(eDP|LVDS|DSI)-`)

func newBrightnessControl(logger *zap.SugaredLogger) *brightnessControl {
	return &brightnessControl{
		logger:   logger.Named("brightness"),
		run:      runDDCUtil,
		wake:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
		onChange: func() {},
	}
}

func runDDCUtil(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ddcutilTimeout)
	defer cancel()

	output, err := exec.CommandContext(ctx, "ddcutil", args...).Output()
	if err != nil {
		return "", fmt.Errorf("run ddcutil: %w", err)
	}

	return string(output), nil
}

// turn changes the brightness according to a slider that has moved between two positions
func (b *brightnessControl) turn(from float32, to float32) {
	b.lock.Lock()
	defer b.lock.Unlock()

	// after waiting for a while, start from the actual brightness
	if time.Since(b.lastTurn) > brightnessMaxAge {
		b.lastRead = time.Time{}
	}
	b.lastTurn = time.Now()

	if !b.turned {
		b.turned = true
		b.from = from
	}
	b.to = to
	b.notify()
}

// describe returns the monitors and their brightness as far as it's known, and
// takes care of updating that
func (b *brightnessControl) describe() []appInfo {
	b.lock.Lock()
	defer b.lock.Unlock()

	if time.Since(b.lastRead) > brightnessMaxAge {
		b.refresh = true
		b.notify()
	}

	monitors := []appInfo{}
	for _, monitor := range b.monitors {
		monitors = append(monitors, appInfo{
			Name:   monitor.name,
			Target: specialTargetTransformPrefix + specialTargetBrightness,
			Volume: monitor.brightness,
		})
	}

	return monitors
}

// setKeepKnown makes sure that the brightness is known before the slider moves for
// the first time
func (b *brightnessControl) setKeepKnown(keepKnown bool) {
	b.lock.Lock()
	defer b.lock.Unlock()

	b.keepKnown = keepKnown
	if keepKnown && time.Since(b.lastRead) > brightnessMaxAge {
		b.refresh = true
		b.notify()
	}
}

// getOthers returns the monitors that can't be controlled, and the brightness of
// those that can. If that isn't known, there are none
func (b *brightnessControl) getOthers() ([]otherMonitor, float32) {
	b.lock.Lock()
	defer b.lock.Unlock()

	if len(b.monitors) == 0 {
		return nil, 0
	}

	return b.others, b.monitors[0].brightness
}

func (b *brightnessControl) notify() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func (b *brightnessControl) work() {
	for {
		var retry <-chan time.Time

		b.lock.Lock()
		if b.keepKnown && len(b.monitors) == 0 {
			retry = time.After(missingMonitorDetectInterval)
		}
		b.lock.Unlock()

		select {
		case <-b.stop:
			return
		case <-b.wake:
			b.update()
		case <-retry:
			b.setKeepKnown(true)
		}
	}
}

// update does what's been asked for. Only this changes the list of monitors, so
// it can use that without the lock
func (b *brightnessControl) update() {
	b.lock.Lock()
	needsRead := b.refresh || b.lastRead.IsZero()
	b.refresh = false
	b.lock.Unlock()

	if needsRead {
		b.read()
		b.onChange()
	}

	// after reading, since the slider can move on while that's happening
	b.lock.Lock()
	turned, from, to := b.turned, b.from, b.to
	b.turned = false
	b.lock.Unlock()

	if !turned {
		return
	}

	for i, monitor := range b.monitors {
		brightness := moveGradually(monitor.brightness, from, to)
		level := toLevel(brightness, monitor.max)

		if level != toLevel(monitor.brightness, monitor.max) {
			if _, err := b.run("setvcp", "10", strconv.Itoa(level), "--bus", monitor.bus, "--noverify"); err != nil {
				b.report(fmt.Sprintf("set brightness of %s: %v", monitor.name, err))

				// it might have been unplugged
				b.lock.Lock()
				b.monitors = nil
				b.lastRead = time.Time{}
				b.lastDetect = time.Time{}
				b.lock.Unlock()
				b.onChange()
				return
			}
		}

		b.lock.Lock()
		b.monitors[i].brightness = brightness
		b.lastRead = time.Now()
		b.lock.Unlock()
		b.onChange()
	}
}

func toLevel(brightness float32, max int) int {
	return int(brightness*float32(max) + 0.5)
}

// read gets the current brightness of all monitors, and regularly looks for new ones first
func (b *brightnessControl) read() {
	monitors := append([]monitor{}, b.monitors...)

	interval := monitorDetectInterval
	if b.missing || len(monitors) == 0 {
		interval = missingMonitorDetectInterval
	}

	if time.Since(b.lastDetect) >= interval {
		b.lastDetect = time.Now()

		output, err := b.run("detect", "--terse")
		if err != nil {
			b.report(err.Error())
			return
		}

		detected, others := parseMonitors(output)
		b.lock.Lock()
		b.others = others
		b.lock.Unlock()

		for i := range detected {
			for _, known := range monitors {
				if known.bus == detected[i].bus && known.name == detected[i].name {
					detected[i] = known
				}
			}
		}
		b.missing = len(detected) < len(monitors)
		monitors = detected
	} else if len(monitors) == 0 {
		return
	}

	available := []monitor{}
	for _, monitor := range monitors {
		output, err := b.run("getvcp", "10", "--bus", monitor.bus, "--terse")
		if err != nil {
			continue
		}

		match := ddcBrightnessPattern.FindStringSubmatch(output)
		if match == nil {
			continue
		}

		current, _ := strconv.Atoi(match[1])
		monitor.max, _ = strconv.Atoi(match[2])
		if monitor.max <= 0 {
			continue
		}

		// what we've set is more precise than what the monitor stores
		if toLevel(monitor.brightness, monitor.max) != current {
			monitor.brightness = float32(current) / float32(monitor.max)
		}
		available = append(available, monitor)
	}

	if len(available) < len(monitors) {
		b.missing = true
	}

	if len(available) == 0 {
		b.report("no monitor supports it")
	} else {
		b.report("")
	}

	b.lock.Lock()
	b.monitors = available
	b.lastRead = time.Now()
	b.lock.Unlock()
}

// report logs problems, but every one of them only once
func (b *brightnessControl) report(problem string) {
	if problem != b.problem && problem != "" {
		b.logger.Warnw("Can't control the brightness", "reason", problem)
	}
	b.problem = problem
}

// parseMonitors reads the output of "ddcutil detect". It lists external monitors
// that can't be controlled as "Invalid display"
func parseMonitors(output string) ([]monitor, []otherMonitor) {
	monitors, others := []monitor{}, []otherMonitor{}

	// what's known about the monitor that the current line belongs to
	var kind, bus, connector, name string
	finish := func() {
		if name == "" {
			name = "Monitor"
		}

		switch {
		case kind == "Display" && bus != "":
			monitors = append(monitors, monitor{name: name, bus: bus})
		case kind == "Invalid" && connector != "" && !builtInConnectorPattern.MatchString(connector):
			others = append(others, otherMonitor{Name: name, Connector: connector})
		}
		kind, bus, connector, name = "", "", "", ""
	}

	for _, line := range strings.Split(output, "\n") {
		if line != "" && line[0] != ' ' {
			finish()
			kind = strings.Fields(line)[0]
			continue
		}

		if match := ddcBusPattern.FindStringSubmatch(line); match != nil {
			bus = match[1]
		} else if match := ddcConnectorPattern.FindStringSubmatch(line); match != nil {
			connector = match[1]
		} else if match := ddcMonitorPattern.FindStringSubmatch(line); match != nil {

			// manufacturer:model:serial number
			if parts := strings.Split(match[1], ":"); len(parts) > 1 {
				name = parts[1]
			}
		}
	}
	finish()

	return monitors, others
}
