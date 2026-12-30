package deej

import (
	"bufio"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/omriharel/deej/pkg/deej/util"
)

// SerialIO provides a deej-aware abstraction layer to managing serial I/O
type SerialIO struct {
	deej   *Deej
	logger *zap.SugaredLogger

	stopOnce  sync.Once
	stop      chan struct{}
	reconnect chan struct{} // skips the remaining retry delay

	mu   sync.Mutex
	conn io.ReadWriteCloser

	// the settings behind the current connection (or connection attempt), so
	// config reloads only reconnect when one of them actually changed
	connectionInfo connectionInfo

	stateMu                    sync.Mutex
	lastKnownNumSliders        int
	currentSliderPercentValues []float32

	// a slider count that differs from the known one, and how many lines in a
	// row have had it. see acceptSliderCount
	candidateNumSliders int
	candidateLines      int

	sliderMoveConsumers []chan SliderMoveEvent
}

// SliderMoveEvent represents a single slider move captured by deej
type SliderMoveEvent struct {
	SliderID     int
	PercentValue float32

	// Initial is set when deej is only reporting where the slider already is
	// (on startup or after a config reload), rather than someone moving it
	Initial bool
}

const (
	minReconnectDelay = time.Second
	maxReconnectDelay = 3 * time.Second

	// highest value of the arduino's 10-bit ADC
	maxSliderValue = 1023

	// how many lines in a row must agree on a new slider count before it's
	// trusted. a line that lost or gained a separator in transit would otherwise
	// shift values onto the wrong sliders
	linesToAcceptSliderCount = 3

	// an impossible value, for sliders that should report on the next line
	unknownSliderValue = -1.0
)

var expectedLinePattern = regexp.MustCompile(`^\d{1,4}(\|\d{1,4})*\r\n$`)

// NewSerialIO creates a SerialIO instance that uses the provided deej
// instance's connection info to establish communications with the arduino chip
func NewSerialIO(deej *Deej, logger *zap.SugaredLogger) (*SerialIO, error) {
	logger = logger.Named("serial")

	sio := &SerialIO{
		deej:                deej,
		logger:              logger,
		stop:                make(chan struct{}),
		reconnect:           make(chan struct{}, 1),
		sliderMoveConsumers: []chan SliderMoveEvent{},
	}

	logger.Debug("Created serial i/o instance")

	// respond to config changes
	sio.setupOnConfigReload()

	return sio, nil
}

// Start launches the serial supervisor in the background. It keeps trying to
// discover and open the board, and reconnects if the device disappears. It
// should only be called once.
func (sio *SerialIO) Start() {
	go sio.run()
}

func (sio *SerialIO) run() {
	delay := minReconnectDelay
	lastProblem := ""

	for {
		port, conn, err := sio.connect()

		if err != nil {
			// an unplugged board fails the same way every few seconds, so only
			// bring it up when there's something new to say
			if problem := err.Error(); problem != lastProblem {
				sio.logger.Warnw("Can't connect to the board, will keep trying", "error", err)
				lastProblem = problem
			}

			sio.deej.control.setBoard(false, "", err.Error())
		} else {
			sio.logger.Infow("Connected", "comPort", port)
			sio.deej.control.setBoard(true, port, "")
			lastProblem = ""
			delay = minReconnectDelay

			err := sio.readLines(conn)
			sio.closeConnection()

			if !sio.isStopping() {
				sio.logger.Warnw("Serial connection lost, will retry", "comPort", port, "error", err)
				sio.deej.control.setBoard(false, "", err.Error())
			}
		}

		select {
		case <-sio.stop:
			return
		case <-sio.reconnect:
			delay = minReconnectDelay
		case <-time.After(delay):
			if delay *= 2; delay > maxReconnectDelay {
				delay = maxReconnectDelay
			}
		}
	}
}

func (sio *SerialIO) connect() (string, io.ReadWriteCloser, error) {
	info := sio.deej.config.connection()

	sio.mu.Lock()
	sio.connectionInfo = info
	sio.mu.Unlock()

	port, err := resolveSerialPort(info.COMPort, info.USBVID, info.USBPID)
	if err != nil {
		return "", nil, err
	}

	sio.logger.Debugw("Attempting serial connection", "comPort", port, "baudRate", info.BaudRate)

	conn, err := openSerialPort(port, info.BaudRate)
	if err != nil {
		return "", nil, err
	}

	sio.mu.Lock()
	sio.conn = conn
	sio.mu.Unlock()

	return port, conn, nil
}

// readLines handles lines from the board until the connection fails or closes
func (sio *SerialIO) readLines(conn io.Reader) error {
	connReader := bufio.NewReader(conn)

	for {
		line, err := connReader.ReadString('\n')
		if err != nil {
			return err
		}

		if sio.deej.Verbose() {
			sio.logger.Debugw("Read new line", "line", line)
		}

		sio.handleLine(sio.logger, line)
	}
}

func (sio *SerialIO) closeConnection() {
	sio.mu.Lock()
	defer sio.mu.Unlock()

	if sio.conn != nil {
		sio.conn.Close()
		sio.conn = nil
	}
}

func (sio *SerialIO) isStopping() bool {
	select {
	case <-sio.stop:
		return true
	default:
		return false
	}
}

// Stop signals us to shut down our serial connection, if one is active
func (sio *SerialIO) Stop() {
	sio.stopOnce.Do(func() {
		sio.logger.Debug("Shutting down serial connection")
		close(sio.stop)
		sio.closeConnection()
	})
}

// Reload drops the current connection (or retry delay) so that the supervisor
// connects again right away, using the current settings
func (sio *SerialIO) Reload() {
	select {
	case sio.reconnect <- struct{}{}:
	default:
	}

	sio.closeConnection()
}

// SubscribeToSliderMoveEvents returns an unbuffered channel that receives
// a sliderMoveEvent struct every time a slider moves
func (sio *SerialIO) SubscribeToSliderMoveEvents() chan SliderMoveEvent {
	ch := make(chan SliderMoveEvent)
	sio.sliderMoveConsumers = append(sio.sliderMoveConsumers, ch)

	return ch
}

func (sio *SerialIO) setupOnConfigReload() {
	configReloadedChannel := sio.deej.config.SubscribeToChanges()

	const stopDelay = 50 * time.Millisecond

	go func() {
		for range configReloadedChannel {
			// Make any config reload forget our slider values to ensure process
			// volumes are re-set: the next read line will emit events for all
			// sliders. Delay this until the session map has re-acquired sessions.
			go func() {
				<-time.After(stopDelay)
				sio.resetSliderState()
			}()

			if sio.connectionSettingsChanged() {
				sio.logger.Info("Detected change in connection parameters, reconnecting")
				sio.Reload()
			}
		}
	}()
}

func (sio *SerialIO) connectionSettingsChanged() bool {
	sio.mu.Lock()
	defer sio.mu.Unlock()

	return sio.deej.config.connection() != sio.connectionInfo
}

func (sio *SerialIO) resetSliderState() {
	sio.stateMu.Lock()
	defer sio.stateMu.Unlock()

	// keep the slider count, it's a property of the board and not of the config
	for idx := range sio.currentSliderPercentValues {
		sio.currentSliderPercentValues[idx] = unknownSliderValue
	}
}

// acceptSliderCount decides whether a line with this many sliders can be used,
// adopting it as the new slider count once enough lines agree on it. The caller
// must hold stateMu.
func (sio *SerialIO) acceptSliderCount(logger *zap.SugaredLogger, numSliders int) bool {
	if numSliders == sio.lastKnownNumSliders {
		sio.candidateLines = 0
		return true
	}

	if numSliders != sio.candidateNumSliders {
		sio.candidateNumSliders = numSliders
		sio.candidateLines = 0
	}

	sio.candidateLines++
	if sio.candidateLines < linesToAcceptSliderCount {
		return false
	}

	logger.Infow("Detected sliders", "amount", numSliders)

	if mapped := sio.deej.config.sliderMapping().length(); mapped > numSliders {
		logger.Warnw("The config maps more sliders than the board has, the extra ones won't do anything",
			"sliders", numSliders,
			"highestMappedSlider", mapped-1)
	}

	sio.lastKnownNumSliders = numSliders
	sio.candidateLines = 0

	// start with an impossible value to force a slider move event for all of them
	sio.currentSliderPercentValues = make([]float32, numSliders)
	for idx := range sio.currentSliderPercentValues {
		sio.currentSliderPercentValues[idx] = unknownSliderValue
	}

	return true
}

func (sio *SerialIO) handleLine(logger *zap.SugaredLogger, line string) {
	// this function receives an unsanitized line which is guaranteed to end with LF,
	// but most lines will end with CRLF. it may also have garbage instead of
	// deej-formatted values, so we must check for that! just ignore bad ones
	if !expectedLinePattern.MatchString(line) {
		return
	}

	// trim the suffix
	line = strings.TrimSuffix(line, "\r\n")

	// split on pipe (|), this gives a slice of numerical strings between "0" and "1023"
	splitLine := strings.Split(line, "|")
	numSliders := len(splitLine)

	// convert string values to integers ("1023" -> 1023). lines can come out dirty (i.e. "4558|925|41|643|220"),
	// and a value beyond the maximum would turn into a volume far above 100%
	values := make([]int, numSliders)
	for sliderIdx, stringValue := range splitLine {
		number, err := strconv.Atoi(stringValue)
		if err != nil || number > maxSliderValue {
			logger.Debugw("Got malformed line from serial, ignoring", "line", line)
			return
		}

		values[sliderIdx] = number
	}

	invertSliders, noiseReductionLevel := sio.deej.config.sliderBehavior()

	sio.stateMu.Lock()

	if !sio.acceptSliderCount(logger, numSliders) {
		sio.stateMu.Unlock()
		return
	}

	// for each slider:
	moveEvents := []SliderMoveEvent{}
	for sliderIdx, number := range values {

		// map the value from raw to a "dirty" float between 0 and 1 (e.g. 0.15451...)
		dirtyFloat := float32(number) / maxSliderValue

		// normalize it to an actual volume scalar between 0.0 and 1.0 with 2 points of precision
		normalizedScalar := util.NormalizeScalar(dirtyFloat)

		// if sliders are inverted, take the complement of 1.0
		if invertSliders {
			normalizedScalar = 1 - normalizedScalar
		}

		previousValue := sio.currentSliderPercentValues[sliderIdx]

		// check if it changes the desired state (could just be a jumpy raw slider value)
		if util.SignificantlyDifferent(previousValue, normalizedScalar, noiseReductionLevel) {
			// if it does, update the saved value and create a move event
			sio.currentSliderPercentValues[sliderIdx] = normalizedScalar

			moveEvents = append(moveEvents, SliderMoveEvent{
				SliderID:     sliderIdx,
				PercentValue: normalizedScalar,
				Initial:      previousValue == unknownSliderValue,
			})

			if sio.deej.Verbose() {
				logger.Debugw("Slider moved", "event", moveEvents[len(moveEvents)-1])
			}
		}
	}

	sio.deej.control.setPositions(values, sio.currentSliderPercentValues)
	sio.stateMu.Unlock()

	// deliver move events if there are any, towards all potential consumers
	if len(moveEvents) > 0 {
		for _, consumer := range sio.sliderMoveConsumers {
			for _, moveEvent := range moveEvents {
				consumer <- moveEvent
			}
		}
	}
}
