package service

import (
	"nexus-core/domain/service/internal/seatlock"
	"nexus-core/global"
	"nexus-core/monitor"

	"gorm.io/gorm"
)

// Runtime owns the state shared by the services of one running application.
// Construct it once per database and reuse it across all transports and workers.
// The caller owns the database connection pool. Never copy a running Runtime.
type Runtime struct {
	database    *gorm.DB
	config      *global.Config
	accessState accessState

	sharedSeats bool
	online      *monitor.OnlineStat
	expiry      *monitor.Monitor
	seatLocks   *seatlock.Coordinator

	controlEnabled bool
	controlHub     *ControlWebSocketHub
	publisher      MQTTPublisher
}

// RuntimeOption configures an instance before it is shared between workers.
type RuntimeOption func(*Runtime)

// WithMQTTPublisher supplies the command publisher for this instance only.
// It has no effect on device access subscriptions. Nil selects Paho.
func WithMQTTPublisher(p MQTTPublisher) RuntimeOption {
	return func(r *Runtime) { r.publisher = p }
}

func NewRuntime(db *gorm.DB, cfg *global.Config, options ...RuntimeOption) *Runtime {
	if db == nil {
		panic("service.NewRuntime: missing database")
	}
	if cfg == nil {
		panic("service.NewRuntime: missing configuration")
	}
	// Retain only the service settings. Database credentials and listener
	// configuration belong to the application bootstrap.
	online := monitor.NewOnlineStat()
	r := &Runtime{
		database:       db,
		controlEnabled: ControlEnabled(),
		config:         &global.Config{Control: cfg.Control, MQTT: cfg.MQTT},
		accessState:    newAccessState(),
		sharedSeats:    global.DatabaseSeatsEnabled(),
		online:         online,
		expiry:         monitor.NewMonitor(online),
		seatLocks:      seatlock.New(),
	}
	for _, apply := range options {
		apply(r)
	}
	r.controlHub = newControlWebSocketHub(r)
	return r
}

// StartSeatMonitor starts the in-memory expiry workers and returns their stop
// function. Database leases expire at read time and need no background worker.
func (r *Runtime) StartSeatMonitor() func() {
	if r.sharedSeats {
		return func() {}
	}
	r.expiry.Start()
	return r.expiry.Stop
}

// Only the legacy constructors use a nil runtime. They resolve the legacy
// globals at call time so existing embedders can still initialize them late.
// A constructed runtime never falls back to another application's state.
func (r *Runtime) db() *gorm.DB {
	if r == nil {
		return global.DB
	}
	return r.database
}

func (r *Runtime) configOrDefault() *global.Config {
	if r == nil {
		return global.GetConfig()
	}
	return r.config
}

func (r *Runtime) stat() *monitor.OnlineStat {
	if r == nil {
		return monitor.GlobalStat
	}
	return r.online
}

func (r *Runtime) monitor() *monitor.Monitor {
	if r == nil {
		return monitor.GlobalMonitor
	}
	return r.expiry
}

func (r *Runtime) databaseSeatsEnabled() bool {
	if r == nil {
		return global.DatabaseSeatsEnabled()
	}
	return r.sharedSeats
}

var legacySeatLocks = seatlock.New()

func (r *Runtime) locks() *seatlock.Coordinator {
	if r == nil {
		return legacySeatLocks
	}
	return r.seatLocks
}

// ControlEnabled returns the remote-control policy captured at startup.
func (r *Runtime) ControlEnabled() bool {
	if r == nil {
		return ControlEnabled()
	}
	return r.controlEnabled
}
