package deej

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"sync"
	"time"

	"github.com/jfreymuth/pulse/proto"
	"go.uber.org/zap"
)

// levelMeter measures how loud streams and outputs are at the moment, after
// applying their volume. It records them with a very low sample rate, where each
// sample is the peak since the previous one.
//
// This has its own connection, so that it can't get in the way of controlling
// volumes, and closing it gets rid of all recordings.
type levelMeter struct {
	logger *zap.SugaredLogger
	client *proto.Client
	conn   net.Conn

	// streams that record each source. only used by the goroutine that calls watch
	streams map[levelSource]uint32

	lock   sync.Mutex
	closed bool
	peaks  map[uint32]*streamPeak
}

type streamPeak struct {
	value    float32
	read     bool // whether the value was returned already, so that the next one replaces it
	received time.Time
}

const (
	peaksPerSecond = 25

	// suspended outputs stop sending anything
	peakMaxAge = 250 * time.Millisecond
)

func newLevelMeter(logger *zap.SugaredLogger) (*levelMeter, error) {
	client, conn, err := proto.Connect("")
	if err != nil {
		return nil, fmt.Errorf("establish PulseAudio connection: %w", err)
	}

	l := &levelMeter{
		logger:  logger.Named("levels"),
		client:  client,
		conn:    conn,
		streams: map[levelSource]uint32{},
		peaks:   map[uint32]*streamPeak{},
	}
	client.Callback = l.receive

	setName := proto.SetClientName{Props: proto.PropList{"application.name": proto.PropListString("deej")}}
	if err := client.Request(&setName, &proto.SetClientNameReply{}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("set PulseAudio client name: %w", err)
	}

	return l, nil
}

// receive runs on the client's read loop, so it must never block or make a request
func (l *levelMeter) receive(message interface{}) {
	l.lock.Lock()
	defer l.lock.Unlock()

	switch message := message.(type) {
	case *proto.ConnectionClosed:
		l.closed = true

	case *proto.DataPacket:
		peak, ok := l.peaks[message.StreamIndex]
		if !ok {
			peak = &streamPeak{}
			l.peaks[message.StreamIndex] = peak
		}

		for i := 0; i+4 <= len(message.Data); i += 4 {
			sample := math.Float32frombits(binary.LittleEndian.Uint32(message.Data[i:]))
			value := float32(math.Abs(float64(sample)))

			if peak.read || value > peak.value {
				peak.value = value
				peak.read = false
			}
		}
		peak.received = time.Now()
	}
}

// watch changes what's being measured
func (l *levelMeter) watch(sources map[levelSource]bool) error {
	l.lock.Lock()
	closed := l.closed
	l.lock.Unlock()

	if closed {
		return errors.New("connection to PulseAudio closed")
	}

	for source, stream := range l.streams {
		if sources[source] {
			continue
		}

		// this fails if what it's recording is gone, since the recording is gone then, too
		l.client.Request(&proto.DeleteRecordStream{StreamIndex: stream}, nil)
		delete(l.streams, source)

		l.lock.Lock()
		delete(l.peaks, stream)
		l.lock.Unlock()
	}

	for source := range sources {
		if _, ok := l.streams[source]; ok {
			continue
		}

		stream, err := l.record(source)
		if err != nil {

			// it can disappear at any time
			l.logger.Debugw("Failed to measure level", "source", source, "error", err)
			continue
		}
		l.streams[source] = stream
	}

	return nil
}

func (l *levelMeter) record(source levelSource) (uint32, error) {
	sinkIndex, sinkInputIndex := source.index, uint32(proto.Undefined)

	if !source.isOutput {
		sinkInput := proto.GetSinkInputInfoReply{}
		if err := l.client.Request(&proto.GetSinkInputInfo{SinkInputIndex: source.index}, &sinkInput); err != nil {
			return 0, fmt.Errorf("get sink input: %w", err)
		}
		sinkIndex, sinkInputIndex = sinkInput.SinkIndex, source.index
	}

	sink := proto.GetSinkInfoReply{}
	if err := l.client.Request(&proto.GetSinkInfo{SinkIndex: sinkIndex}, &sink); err != nil {
		return 0, fmt.Errorf("get sink: %w", err)
	}

	request := proto.CreateRecordStream{
		SampleSpec:             proto.SampleSpec{Format: proto.FormatFloat32LE, Channels: 1, Rate: peaksPerSecond},
		ChannelMap:             proto.ChannelMap{proto.ChannelMono},
		ChannelVolumes:         proto.ChannelVolumes{maxVolume},
		SourceIndex:            sink.MonitorSourceIndex,
		BufferMaxLength:        proto.Undefined,
		BufferFragSize:         4,
		PeakDetect:             true,
		AdjustLatency:          true,
		DirectOnInputIndex:     sinkInputIndex,
		NoMove:                 true,
		DontInhibitAutoSuspend: true,

		// desktops recognize "monitor" as something that doesn't record the microphone
		Properties: proto.PropList{"media.name": proto.PropListString("deej level monitor")},
	}

	reply := proto.CreateRecordStreamReply{}
	if err := l.client.Request(&request, &reply); err != nil {
		return 0, fmt.Errorf("create record stream: %w", err)
	}

	return reply.StreamIndex, nil
}

// peak returns the highest amplitude since the last call, usually between 0 and 1
func (l *levelMeter) peak(source levelSource) float32 {
	stream, ok := l.streams[source]
	if !ok {
		return 0
	}

	l.lock.Lock()
	defer l.lock.Unlock()

	peak, ok := l.peaks[stream]
	if !ok || time.Since(peak.received) > peakMaxAge {
		return 0
	}
	peak.read = true

	return peak.value
}

func (l *levelMeter) close() {
	l.conn.Close()
}
