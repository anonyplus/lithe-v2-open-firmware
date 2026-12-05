package control

import (
	"speakerplatform/internal/source"
	"time"
)

// SourceState describes observation, not source selection or exclusive ownership.
// No receiver or audio adapter is connected in the current executable.
type SourceState struct {
	Reported    string           `json:"reported"`
	Fresh       bool             `json:"fresh"`
	ObservedAt  *time.Time       `json:"observed_at"`
	Provenance  string           `json:"provenance"`
	Arbitration string           `json:"arbitration"`
	Policy      *source.Snapshot `json:"policy,omitempty"`
}

// ComponentHealth keeps local service health separate from physical round trips.
// A simulated readback cannot update MCU, receiver or audio health.
type ComponentHealth struct {
	Status              string     `json:"status"`
	Evidence            string     `json:"evidence"`
	LastSuccessAt       *time.Time `json:"last_success_at"`
	LastFailureAt       *time.Time `json:"last_failure_at"`
	ConsecutiveFailures uint64     `json:"consecutive_failures"`
}

type Health struct {
	Management       ComponentHealth `json:"management"`
	SimulatedControl ComponentHealth `json:"simulated_control"`
	HardwareLink     ComponentHealth `json:"hardware_link"`
	MCU              ComponentHealth `json:"mcu"`
	Receivers        ComponentHealth `json:"receivers"`
	Audio            ComponentHealth `json:"audio"`
}

func unknownComponent() ComponentHealth {
	return ComponentHealth{Status: "unknown", Evidence: "no_hardware_adapter"}
}

func (e *Engine) healthLocked(uartOpen bool) Health {
	management := ComponentHealth{Status: "ready", Evidence: "local_process_only"}
	if e.closed {
		management.Status = "stopped"
	}
	logical := ComponentHealth{Status: "unobserved", Evidence: "simulated_only", ConsecutiveFailures: e.controlFailures}
	// Return independent timestamps so callers cannot mutate internal state.
	if !e.lastControlSuccess.IsZero() {
		now := e.lastControlSuccess
		logical.LastSuccessAt = &now
		logical.Status = "responding"
	}
	if !e.lastControlFailure.IsZero() {
		now := e.lastControlFailure
		logical.LastFailureAt = &now
	}
	if e.controlFailures > 0 {
		logical.Status = "degraded"
	}
	health := Health{management, logical, unknownComponent(), unknownComponent(), unknownComponent(), unknownComponent()}
	if e.backend.Name() == "uart" {
		health.SimulatedControl = ComponentHealth{Status: "unknown", Evidence: "not_applicable"}
		if uartOpen {
			health.HardwareLink = ComponentHealth{Status: "ready", Evidence: "uart_open"}
		}
		health.MCU = logical
		health.MCU.Evidence = "awaiting_mcu_readback"
		if health.MCU.LastSuccessAt != nil {
			health.MCU.Evidence = "mcu_field_readback"
		} else if health.MCU.LastFailureAt != nil {
			health.MCU.Evidence = "no_mcu_reply"
		}
	}
	return health
}
