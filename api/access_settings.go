package api

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"nexus-core/domain/service"
	"nexus-core/secureaccess"
)

// Parse the whole admission policy before attaching any handlers.
type accessSettings struct {
	concurrency, queueSize int
	wait, grace            time.Duration
	timing                 bool
}

func readAccessSettings() (accessSettings, error) {
	var s accessSettings
	var err error
	setting := func(name string, fallback, minValue, maxValue int) int {
		if err != nil {
			return 0
		}
		raw, ok := os.LookupEnv(name)
		if !ok {
			return fallback
		}
		n, parseErr := strconv.Atoi(raw)
		if parseErr != nil || n < minValue || n > maxValue {
			err = fmt.Errorf("%s must be an integer between %d and %d", name, minValue, maxValue)
			return 0
		}
		return n
	}
	s.concurrency = setting("NEXUS_ACCESS_CONCURRENCY", 4, 1, 65536)
	s.queueSize = setting("NEXUS_ACCESS_QUEUE_SIZE", 1024, 0, 65536)
	s.wait = time.Duration(setting("NEXUS_ACCESS_QUEUE_TIMEOUT_MS", 8000, 1, 60000)) * time.Millisecond
	s.timing = setting("NEXUS_ACCESS_TIMING", 0, 0, 1) == 1
	if err != nil {
		return accessSettings{}, err
	}
	if raw, ok := os.LookupEnv("NEXUS_OFFLINE_GRACE_SECONDS"); ok {
		seconds, parseErr := strconv.ParseUint(raw, 10, 16)
		if parseErr != nil || time.Duration(seconds)*time.Second > secureaccess.MaxGrace {
			return accessSettings{}, fmt.Errorf("NEXUS_OFFLINE_GRACE_SECONDS must be an integer between 0 and %d", int(secureaccess.MaxGrace/time.Second))
		}
		s.grace = time.Duration(seconds) * time.Second
	}
	return s, nil
}

func (s accessSettings) gate(rt *service.Runtime) *accessGate {
	g := &accessGate{
		active:  make(chan struct{}, s.concurrency),
		waiting: make(chan struct{}, s.queueSize),
		wait:    s.wait,
	}
	if s.timing {
		g.timing = newAccessTiming(rt)
	}
	return g
}
