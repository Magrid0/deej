package deej

import (
	"fmt"
	"sync"

	"github.com/thoas/go-funk"
)

type sliderMap struct {
	m    map[int][]string
	lock sync.Locker
}

func newSliderMap() *sliderMap {
	return &sliderMap{
		m:    make(map[int][]string),
		lock: &sync.Mutex{},
	}
}

func sliderMapFromConfigs(userMapping map[string][]string, internalMapping map[string][]string) *sliderMap {
	resultMap := newSliderMap()

	// copy targets from user config, ignoring empty values
	for sliderIdxString, targets := range userMapping {
		sliderIdx, ok := parseSliderIndex(sliderIdxString)
		if !ok {
			continue
		}

		resultMap.set(sliderIdx, funk.FilterString(targets, func(s string) bool {
			return s != ""
		}))
	}

	// add targets from internal configs, ignoring duplicate or empty values
	for sliderIdxString, targets := range internalMapping {
		sliderIdx, ok := parseSliderIndex(sliderIdxString)
		if !ok {
			continue
		}

		existingTargets, ok := resultMap.get(sliderIdx)
		if !ok {
			existingTargets = []string{}
		}

		filteredTargets := funk.FilterString(targets, func(s string) bool {
			return (!funk.ContainsString(existingTargets, s)) && s != ""
		})

		existingTargets = append(existingTargets, filteredTargets...)
		resultMap.set(sliderIdx, existingTargets)
	}

	return resultMap
}

// iterate calls f for every slider. It works on a copy, so f can use the map as well
func (m *sliderMap) iterate(f func(int, []string)) {
	m.lock.Lock()
	entries := make(map[int][]string, len(m.m))
	for key, value := range m.m {
		entries[key] = value
	}
	m.lock.Unlock()

	for key, value := range entries {
		f(key, value)
	}
}

// length returns the number of sliders implied by the mapping, i.e. the
// highest slider index plus one.
func (m *sliderMap) length() int {
	m.lock.Lock()
	defer m.lock.Unlock()

	maxIndex := 0
	for index := range m.m {
		if index+1 > maxIndex {
			maxIndex = index + 1
		}
	}

	return maxIndex
}

func (m *sliderMap) get(key int) ([]string, bool) {
	m.lock.Lock()
	defer m.lock.Unlock()

	value, ok := m.m[key]
	return value, ok
}

func (m *sliderMap) set(key int, value []string) {
	m.lock.Lock()
	defer m.lock.Unlock()

	m.m[key] = value
}

func (m *sliderMap) String() string {
	m.lock.Lock()
	defer m.lock.Unlock()

	sliderCount := 0
	targetCount := 0

	for _, value := range m.m {
		sliderCount++
		targetCount += len(value)
	}

	return fmt.Sprintf("<%d sliders mapped to %d targets>", sliderCount, targetCount)
}
