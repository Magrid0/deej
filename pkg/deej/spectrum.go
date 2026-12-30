package deej

import (
	"math"
	"math/cmplx"
)

// spectrum turns sound into bars that are nice to look at, from low to high
// frequencies. It isn't meant for measuring anything: the bars are relative to how
// loud it has been recently, so that quiet music moves as much as loud music.
type spectrum struct {
	window [spectrumSize]float64

	// how loud the loudest bar has been recently, in decibels
	reference float64
}

const (
	spectrumRate = 16000 // samples per second
	spectrumSize = 1024  // samples, a power of 2
	spectrumBars = 15

	spectrumMinFrequency = 45
	spectrumMaxFrequency = 7000

	// music has less energy at high frequencies. this is what that's compensated with, per octave
	spectrumTiltDecibels = 3.5

	// the difference between an empty and a full bar
	spectrumRangeDecibels = 28

	// anything below is silence
	spectrumSilenceDecibels = -75

	// how quickly the bars grow again after something loud
	spectrumRecoveryDecibels = 0.25 // per update
)

func newSpectrum() *spectrum {
	s := &spectrum{reference: spectrumSilenceDecibels}
	for i := range s.window {
		s.window[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/(spectrumSize-1))
	}

	return s
}

// update returns the bars for the latest samples, each from 0 to 1
func (s *spectrum) update(samples []float32) []float32 {
	bars := make([]float32, spectrumBars)
	if len(samples) != spectrumSize {
		return bars
	}

	values := make([]complex128, spectrumSize)
	for i, sample := range samples {
		values[i] = complex(float64(sample)*s.window[i], 0)
	}
	fourierTransform(values)

	decibels := make([]float64, spectrumBars)
	loudest := math.Inf(-1)
	octaves := math.Log2(spectrumMaxFrequency / spectrumMinFrequency)

	for bar := range decibels {
		from := spectrumMinFrequency * math.Exp2(octaves*float64(bar)/spectrumBars)
		to := spectrumMinFrequency * math.Exp2(octaves*float64(bar+1)/spectrumBars)

		// the lowest bars are narrower than the resolution, so they need at least one value
		first := int(math.Round(from * spectrumSize / spectrumRate))
		last := int(math.Round(to*spectrumSize/spectrumRate)) - 1
		if last < first {
			last = first
		}

		power := 0.0
		for i := first; i <= last; i++ {
			amplitude := cmplx.Abs(values[i]) * 4 / spectrumSize // the window halves it
			power += amplitude * amplitude
		}

		decibels[bar] = 10*math.Log10(power+1e-12) + spectrumTiltDecibels*octaves*float64(bar)/spectrumBars
		loudest = math.Max(loudest, decibels[bar])
	}

	s.reference = math.Max(loudest, s.reference-spectrumRecoveryDecibels)
	if s.reference < spectrumSilenceDecibels {
		s.reference = spectrumSilenceDecibels
	}

	for bar, value := range decibels {
		if value <= spectrumSilenceDecibels {
			continue
		}

		height := 1 + (value-s.reference)/spectrumRangeDecibels
		bars[bar] = float32(math.Round(math.Max(0, math.Min(1, height))*100) / 100)
	}

	return bars
}

// fourierTransform is an in-place FFT. The number of values must be a power of 2
func fourierTransform(values []complex128) {
	n := len(values)

	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit

		if i < j {
			values[i], values[j] = values[j], values[i]
		}
	}

	for size := 2; size <= n; size <<= 1 {
		step := cmplx.Rect(1, -2*math.Pi/float64(size))

		for start := 0; start < n; start += size {
			factor := complex(1, 0)
			for i := start; i < start+size/2; i++ {
				even, odd := values[i], values[i+size/2]*factor
				values[i], values[i+size/2] = even+odd, even-odd
				factor *= step
			}
		}
	}
}
