package secureaccess

import (
	"encoding/json"
	"testing"
	"time"
)

func TestGraceWindow(t *testing.T) {
	sent := time.Now()
	issued := sent.UTC()
	session := issued.Add(time.Hour)
	g := &Grace{IssuedAt: issued, Until: issued.Add(MaxGrace)}
	w := g.Window(sent, session, nil, 90*time.Second)
	// Neither a slow response nor the following retry starts a new allowance.
	for _, elapsed := range []time.Duration{0, 12 * time.Second, 89 * time.Second, 90 * time.Second, time.Hour} {
		if got := w.Remaining(sent.Add(elapsed)); got != max(0, 90*time.Second-elapsed) {
			t.Errorf("after %v remaining %v", elapsed, got)
		}
	}
	if w.Remaining(sent.Add(-time.Second)) != 0 {
		t.Fatal("clock rollback accepted")
	}
	// A server clock ahead of us must not enlarge the interval. A server
	// behind us shortens it by the clock offset.
	for _, offset := range []time.Duration{-5 * time.Second, 5 * time.Second} {
		other := Grace{issued.Add(offset), g.Until.Add(offset)}
		got := other.Window(sent, session, nil, MaxGrace)
		if got.Remaining(sent) != MaxGrace+min(0, offset) {
			t.Fatalf("unexpected result for offset %v", offset)
		}
	}
	// No portable state can be deserialized into a usable window.
	raw, err := json.Marshal(w)
	var restarted GraceWindow
	if err != nil || json.Unmarshal(raw, &restarted) != nil || restarted.Remaining(sent) != 0 {
		t.Fatal("window persisted across a restart")
	}
}

func TestGraceWindowRejectsInvalidOrDisabled(t *testing.T) {
	sent := time.Now()
	issued := sent.UTC()
	g := &Grace{issued, issued.Add(MaxGrace)}
	session := sent.Add(time.Hour)
	short := issued.Add(time.Second)
	for name, w := range map[string]GraceWindow{
		"disabled":       g.Window(sent, session, nil, 0),
		"local limit":    g.Window(sent, session, nil, MaxGrace+1),
		"missing":        (*Grace)(nil).Window(sent, session, nil, MaxGrace),
		"malformed":      (&Grace{}).Window(sent, session, nil, MaxGrace),
		"empty":          (&Grace{issued, issued}).Window(sent, session, nil, MaxGrace),
		"oversize":       (&Grace{issued, g.Until.Add(1)}).Window(sent, session, nil, MaxGrace),
		"future":         (&Grace{issued.Add(91 * time.Second), g.Until}).Window(sent, session, nil, MaxGrace),
		"past":           (&Grace{issued.Add(-91 * time.Second), short}).Window(sent, session, nil, MaxGrace),
		"session cutoff": g.Window(sent, short, nil, MaxGrace),
		"license cutoff": g.Window(sent, session, &short, MaxGrace),
	} {
		if w.Remaining(sent) != 0 {
			t.Fatalf("%s permitted offline use", name)
		}
	}
}
