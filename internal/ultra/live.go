package ultra

import (
	"sync"
	"unicode/utf8"
)

const liveMaxBytes = 32 * 1024

type liveEntry struct {
	gen  uint64
	text string
}

// livePreview tracks ephemeral, in-memory streamed answer previews per agent
// under a dedicated mutex isolated from engine scheduling and DB persistence.
// It stores only streamed public answer deltas (never private model reasoning)
// and never performs DB writes.
type livePreview struct {
	mu      sync.RWMutex
	nextGen uint64
	entries map[string]liveEntry
}

func (l *livePreview) begin(id string) uint64 {
	if l == nil || id == "" {
		return 0
	}
	l.mu.Lock()
	l.nextGen++
	gen := l.nextGen
	if l.entries == nil {
		l.entries = make(map[string]liveEntry)
	}
	l.entries[id] = liveEntry{gen: gen}
	l.mu.Unlock()
	return gen
}

func (l *livePreview) append(id string, gen uint64, delta string) {
	if l == nil || id == "" || delta == "" {
		return
	}
	l.mu.Lock()
	ent, ok := l.entries[id]
	if !ok || ent.gen != gen {
		l.mu.Unlock()
		return
	}
	combined := ent.text + delta
	if len(combined) > liveMaxBytes {
		combined = liveTrimTailUTF8(combined, liveMaxBytes)
	}
	ent.text = combined
	l.entries[id] = ent
	l.mu.Unlock()
}

func (l *livePreview) clear(id string) {
	if l == nil || id == "" {
		return
	}
	l.mu.Lock()
	delete(l.entries, id)
	l.mu.Unlock()
}

func (l *livePreview) clearIfGen(id string, gen uint64) {
	if l == nil || id == "" {
		return
	}
	l.mu.Lock()
	if ent, ok := l.entries[id]; ok && ent.gen == gen {
		delete(l.entries, id)
	}
	l.mu.Unlock()
}

func (l *livePreview) clearAll() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.entries = nil
	l.mu.Unlock()
}

func (l *livePreview) get(id string) string {
	if l == nil || id == "" {
		return ""
	}
	l.mu.RLock()
	text := l.entries[id].text
	l.mu.RUnlock()
	return text
}

// splice populates Agent.Live on a status Snapshot for currently running agents
// without touching persisted storage.
func (l *livePreview) splice(snap *Snapshot) {
	if l == nil || snap == nil || len(snap.Agents) == 0 {
		return
	}
	l.mu.RLock()
	if len(l.entries) == 0 {
		l.mu.RUnlock()
		return
	}
	for i := range snap.Agents {
		if snap.Agents[i].Status != "running" {
			snap.Agents[i].Live = ""
			continue
		}
		if ent, ok := l.entries[snap.Agents[i].ID]; ok && ent.text != "" {
			snap.Agents[i].Live = ent.text
		}
	}
	l.mu.RUnlock()
}

func liveTrimTailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
