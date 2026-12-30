package deej

import (
	"math"
	"testing"
)

func sine(frequency float64, amplitude float64) []float32 {
	samples := make([]float32, spectrumSize)
	for i := range samples {
		samples[i] = float32(amplitude * math.Sin(2*math.Pi*frequency*float64(i)/spectrumRate))
	}

	return samples
}

func TestSpectrum(t *testing.T) {
	highest := func(bars []float32) int {
		result := 0
		for bar, value := range bars {
			if value > bars[result] {
				result = bar
			}
		}

		return result
	}

	// bars are evenly spaced between 45 and 7000 Hz on a logarithmic scale
	for frequency, want := range map[float64]int{50: 0, 560: 7, 6000: 14} {
		for _, amplitude := range []float64{0.8, 0.01} {
			bars := newSpectrum().update(sine(frequency, amplitude))
			if got := highest(bars); got != want || bars[got] != 1 {
				t.Errorf("%v Hz at %v: got %v", frequency, amplitude, bars)
			}
		}
	}

	// after something loud, quieter sounds are lower at first, but get higher again
	s := newSpectrum()
	s.update(sine(560, 0.8))
	quiet := s.update(sine(560, 0.2))[7]
	for i := 0; i < 100; i++ {
		s.update(sine(560, 0.2))
	}
	if later := s.update(sine(560, 0.2))[7]; quiet > 0.7 || later != 1 {
		t.Errorf("got %v and later %v", quiet, later)
	}

	for _, value := range newSpectrum().update(make([]float32, spectrumSize)) {
		if value != 0 {
			t.Error("expected no bars for silence")
		}
	}
}
