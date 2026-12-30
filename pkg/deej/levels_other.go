//go:build !linux

package deej

import (
	"errors"

	"go.uber.org/zap"
)

type levelMeter struct{}

func newLevelMeter(logger *zap.SugaredLogger) (*levelMeter, error) {
	return nil, errors.New("not supported on this platform")
}

func (l *levelMeter) watch(sources map[levelSource]bool) error { return nil }

func (l *levelMeter) bars(source levelSource) []float32 { return nil }

func (l *levelMeter) close() {}
