// Package healthquery validates the single simulated command used by both demo nodes.
package healthquery

import "encoding/json"

const Service = "read_health"
const MaxBytes = 4096

type Command struct {
	ID      uint           `json:"command_id"`
	NodeID  uint           `json:"node_id"`
	Service string         `json:"service_identifier"`
	Payload map[string]int `json:"payload"`
}

// Parse accepts the converted payload, never an arbitrary operation or shell command.
func Parse(data []byte, nodeID uint) (Command, bool) {
	var c Command
	if len(data) > MaxBytes || json.Unmarshal(data, &c) != nil {
		return Command{}, false
	}
	count := c.Payload["samples"]
	return c, c.ID > 0 && nodeID > 0 && c.NodeID == nodeID && c.Service == Service &&
		len(c.Payload) == 1 && count >= 1 && count <= 10
}
