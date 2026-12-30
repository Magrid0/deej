package deej

import (
	"reflect"
	"testing"

	"go.uber.org/zap"
)

// feeds lines to a SerialIO and returns the events caused by each of them
func handleTestLines(sio *SerialIO, lines ...string) [][]SliderMoveEvent {
	events := make([][]SliderMoveEvent, len(lines))

	for i, line := range lines {
		done := make(chan struct{})
		go func() {
			sio.handleLine(sio.logger, line+"\r\n")
			close(done)
		}()

		for waiting := true; waiting; {
			select {
			case event := <-sio.sliderMoveConsumers[0]:
				events[i] = append(events[i], event)
			case <-done:
				waiting = false
			}
		}
	}

	return events
}

func newTestSerialIO(t *testing.T) *SerialIO {
	config := &CanonicalConfig{SliderMapping: newSliderMap()}
	config.SliderMapping.set(4, []string{"spotify"})

	sio, err := NewSerialIO(&Deej{config: config}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}
	sio.SubscribeToSliderMoveEvents()

	return sio
}

func TestSliderValuesFlow(t *testing.T) {
	sio := newTestSerialIO(t)

	// fewer sliders than the config maps, which is fine
	got := handleTestLines(sio, "0|1023", "0|1023", "0|1023", "0|1023", "0|512")
	want := [][]SliderMoveEvent{
		nil, nil,
		{{SliderID: 0, PercentValue: 0, Initial: true}, {SliderID: 1, PercentValue: 1, Initial: true}},
		nil,
		{{SliderID: 1, PercentValue: 0.5}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %+v, want %+v", got, want)
	}

	// a config reload reports everything again, right on the next line
	sio.resetSliderState()
	got = handleTestLines(sio, "0|512")
	want = [][]SliderMoveEvent{
		{{SliderID: 0, PercentValue: 0, Initial: true}, {SliderID: 1, PercentValue: 0.5, Initial: true}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events after reload = %+v, want %+v", got, want)
	}
}

func TestCorruptedLinesAreIgnored(t *testing.T) {
	sio := newTestSerialIO(t)
	handleTestLines(sio, "0|1023", "0|1023", "0|1023")

	got := handleTestLines(sio, "0|9999", "4558|1023", "01023", "0|10|23", "0|1023", "0|10|23", "||", "", "0|1023")
	for i, events := range got {
		if len(events) != 0 {
			t.Errorf("line %d caused events: %+v", i, events)
		}
	}
}
