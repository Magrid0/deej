//go:build !linux

package deej

import (
	"errors"
	"time"

	"go.uber.org/zap"
)

type levelMeter struct{}

func newLevelMeter(logger *zap.SugaredLogger, retryAt map[levelSource]time.Time) (*levelMeter, error) {
	return nil, errors.New("not supported on this platform")
}

func (l *levelMeter) watch(sources map[levelSource]bool) error { return nil }

func (l *levelMeter) amplitude(source levelSource) float64 { return 0 }

func (l *levelMeter) close() {}
