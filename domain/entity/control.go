package entity

import "time"

type ServiceStatus int

const (
	ServiceStatusEnabled ServiceStatus = iota + 1
	ServiceStatusDisabled
)

type ControlCommandStatus int

const (
	ControlCommandPending ControlCommandStatus = iota
	ControlCommandSent
	ControlCommandRunning
	ControlCommandSucceeded
	ControlCommandFailed
	ControlCommandTimeout
	ControlCommandInvalidated
)

type ControlService struct {
	ID           uint
	ProductID    *uint
	Identifier   string
	Name         string
	Description  *string
	ServiceType  string
	InputSchema  string
	OutputSchema string
	Status       ServiceStatus
}

type NodeServiceCapability struct {
	ID                uint
	NodeID            uint
	ServiceIdentifier string
	Schema            string
	Protocol          string
	Endpoint          *string
	Status            ServiceStatus
}

type ControlCommand struct {
	ID                uint
	NodeID            uint
	ServiceIdentifier string
	Payload           string
	ConvertedPayload  string
	Status            ControlCommandStatus
	Result            string
	ErrorMessage      *string
	SentAt            *time.Time
	CompletedAt       *time.Time
}

type ControlCommandLog struct {
	ID        uint
	CommandID uint
	NodeID    uint
	Event     string
	Status    ControlCommandStatus
	Message   *string
	Data      string
}

type AuditLog struct {
	ID           uint
	ResourceType string
	ResourceID   uint
	Action       string
	Operator     string
	Data         string
}

// Valid reports whether this is a persisted capability or service state.
func (s ServiceStatus) Valid() bool {
	return s == ServiceStatusEnabled || s == ServiceStatusDisabled
}

// InFlightControlStatuses is shared by heartbeat summaries and invalidation.
// A completed command is additionally protected by its completion timestamp.
func InFlightControlStatuses() []ControlCommandStatus {
	return []ControlCommandStatus{ControlCommandPending, ControlCommandSent, ControlCommandRunning}
}

// ResultSources determines which persisted states a result may replace. A
// dispatch error must never overwrite a device's running or terminal receipt.
// Unknown states fail closed. Use these values in the write predicate so a
// receipt racing the dispatcher cannot be lost between a read and a write.
func (target ControlCommandStatus) ResultSources(dispatchFailure bool) []ControlCommandStatus {
	if dispatchFailure {
		if target == ControlCommandFailed {
			return []ControlCommandStatus{ControlCommandSent}
		}
		return nil
	}
	switch target {
	case ControlCommandRunning, ControlCommandSucceeded, ControlCommandFailed, ControlCommandTimeout:
		return []ControlCommandStatus{ControlCommandSent, ControlCommandRunning}
	default:
		return nil
	}
}
