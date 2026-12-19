package healthquery

import (
	"strings"
	"testing"
)

func TestReadHealthEnvelope(t *testing.T) {
	const valid = `{"command_id":41,"node_id":7,"service_identifier":"read_health","payload":{"samples":3}}`
	for _, test := range []struct {
		name, body string
		want       bool
	}{
		{"normal", valid, true},
		{"min", strings.Replace(valid, ":3", ":1", 1), true},
		{"max", strings.Replace(valid, ":3", ":10", 1), true},
		{"wrong-node", strings.Replace(valid, ":7", ":8", 1), false},
		{"zero-command", strings.Replace(valid, ":41", ":0", 1), false},
		{"other-service", strings.Replace(valid, Service, "other", 1), false},
		{"out-of-range", strings.Replace(valid, ":3", ":11", 1), false},
		{"missing-samples", strings.Replace(valid, "samples", "count", 1), false},
		{"extra-input", strings.Replace(valid, ":3", `:3,"extra":1`, 1), false},
		{"wrong-type", strings.Replace(valid, ":3", `:"3"`, 1), false},
		{"oversize", valid + strings.Repeat(" ", MaxBytes), false},
		{"truncated", valid[:len(valid)-1], false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, ok := Parse([]byte(test.body), 7)
			if ok != test.want || ok && c.ID != 41 {
				t.Fatalf("got command %d, accepted=%v", c.ID, ok)
			}
		})
	}
}
