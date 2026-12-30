package deej

import (
	"context"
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

// levelMeter shows what streams and outputs sound like at the moment, by recording
// them. That's after their volume was applied, so there's nothing if they're muted.
//
// This has its own connection, so that it can't get in the way of controlling
// volumes, and closing it gets rid of all recordings.
type levelMeter struct {
	logger *zap.SugaredLogger
	client *proto.Client
	conn   net.Conn

	// streams that record each source. only used by the goroutine that calls watch
	streams map[levelSource]uint32

	// sources that can't be recorded at the moment, and when to try again
	retryAt map[levelSource]time.Time

	lock       sync.Mutex
	closed     bool
	recordings map[uint32]*recording
}

type recording struct {
	samples  []float32 // the latest ones
	received time.Time
	spectrum *spectrum
}

const (
	bytesPerSample = 4

	// suspended outputs stop sending anything
	recordingMaxAge = 250 * time.Millisecond

	// apps that stop sending anything are probably paused
	recordingRestartAge = 500 * time.Millisecond

	recordingRetryInterval   = 250 * time.Millisecond
	recordingTimeoutInterval = 30 * time.Second
)

// newLevelMeter connects to PulseAudio. retryAt belongs to the meter, but should be
// the same map for the next one, so that it doesn't run into the same problem again
func newLevelMeter(logger *zap.SugaredLogger, retryAt map[levelSource]time.Time) (*levelMeter, error) {
	client, conn, err := proto.Connect("")
	if err != nil {
		return nil, fmt.Errorf("establish PulseAudio connection: %w", err)
	}

	l := &levelMeter{
		logger:     logger.Named("levels"),
		client:     client,
		conn:       conn,
		streams:    map[levelSource]uint32{},
		retryAt:    retryAt,
		recordings: map[uint32]*recording{},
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
		stream := l.recording(message.StreamIndex)

		for i := 0; i+bytesPerSample <= len(message.Data); i += bytesPerSample {
			stream.samples = append(stream.samples, math.Float32frombits(binary.LittleEndian.Uint32(message.Data[i:])))
		}
		stream.samples = append([]float32{}, stream.samples[len(stream.samples)-spectrumSize:]...)
		stream.received = time.Now()
	}
}

// recording must be called with the lock held
func (l *levelMeter) recording(index uint32) *recording {
	stream, ok := l.recordings[index]
	if !ok {
		stream = &recording{
			samples:  make([]float32, spectrumSize),
			received: time.Now(),
			spectrum: newSpectrum(),
		}
		l.recordings[index] = stream
	}

	return stream
}

// watch changes what's being measured. After an error, the meter must be closed
func (l *levelMeter) watch(sources map[levelSource]bool) error {
	l.lock.Lock()
	closed := l.closed
	l.lock.Unlock()

	if closed {
		return errors.New("connection to PulseAudio closed")
	}

	for source, stream := range l.streams {
		l.lock.Lock()
		silence := time.Since(l.recording(stream).received)
		l.lock.Unlock()

		// recordings of paused apps don't continue when these do
		if sources[source] && (source.isOutput || silence < recordingRestartAge) {
			continue
		}

		// this fails if what it's recording is gone, since the recording is gone then, too
		l.client.Request(&proto.DeleteRecordStream{StreamIndex: stream}, nil)
		delete(l.streams, source)

		l.lock.Lock()
		delete(l.recordings, stream)
		l.lock.Unlock()
	}

	for source := range l.retryAt {
		if !sources[source] {
			delete(l.retryAt, source)
		}
	}

	for source := range sources {
		if _, ok := l.streams[source]; ok || time.Now().Before(l.retryAt[source]) {
			continue
		}

		stream, err := l.record(source)
		if errors.Is(err, context.DeadlineExceeded) {

			// the recording might still get created, and only closing the connection gets rid of it.
			// waiting for this again and again would also hold up all other sources
			l.retryAt[source] = time.Now().Add(recordingTimeoutInterval)
			return fmt.Errorf("record %v: %w", source, err)
		}
		if err != nil {

			// it can disappear at any time
			l.retryAt[source] = time.Now().Add(recordingRetryInterval)
			l.logger.Debugw("Failed to measure level", "source", source, "error", err)
			continue
		}
		delete(l.retryAt, source)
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

		// PipeWire wouldn't answer until it continues
		if sinkInput.Corked {
			return 0, errors.New("paused")
		}
		sinkIndex, sinkInputIndex = sinkInput.SinkIndex, source.index
	}

	sink := proto.GetSinkInfoReply{}
	if err := l.client.Request(&proto.GetSinkInfo{SinkIndex: sinkIndex}, &sink); err != nil {
		return 0, fmt.Errorf("get sink: %w", err)
	}

	request := proto.CreateRecordStream{
		SampleSpec:             proto.SampleSpec{Format: proto.FormatFloat32LE, Channels: 1, Rate: spectrumRate},
		ChannelMap:             proto.ChannelMap{proto.ChannelMono},
		ChannelVolumes:         proto.ChannelVolumes{maxVolume},
		SourceIndex:            sink.MonitorSourceIndex,
		BufferMaxLength:        proto.Undefined,
		BufferFragSize:         uint32(spectrumRate * levelsUpdateInterval / time.Second * bytesPerSample),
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

// bars returns the current spectrum of a source, or nil if there's no sound
func (l *levelMeter) bars(source levelSource) []float32 {
	index, ok := l.streams[source]
	if !ok {
		return nil
	}

	l.lock.Lock()
	defer l.lock.Unlock()

	stream, ok := l.recordings[index]
	if !ok || time.Since(stream.received) > recordingMaxAge {
		return nil
	}

	return stream.spectrum.update(stream.samples)
}

func (l *levelMeter) close() {
	l.conn.Close()
}
