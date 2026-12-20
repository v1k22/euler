package ultra

import (
	"context"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	liveMaxBytes         = 32 * 1024
	liveMaxActivityBytes = 200
)

type liveThinkingCtxKey struct{}

// withLiveThinkingCallback attaches an optional per-call reasoning delta hook
// without changing the Planner interface signature.
func withLiveThinkingCallback(ctx context.Context, fn func(string)) context.Context {
	if ctx == nil || fn == nil {
		return ctx
	}
	return context.WithValue(ctx, liveThinkingCtxKey{}, fn)
}

func liveThinkingCallbackFromContext(ctx context.Context) func(string) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(liveThinkingCtxKey{}).(func(string))
	return fn
}

type liveEntry struct {
	gen          uint64
	text         string
	activity     string
	thinkingTail string
}

// livePreview tracks ephemeral, in-memory streamed answer previews and compact
// current activity (thinking / running tool) per agent under a dedicated mutex
// isolated from engine scheduling and DB persistence.
// Agent.Live stores only streamed public answer deltas (never private reasoning);
// Agent.LiveActivity holds a short status snippet for the live minimalistic spinner.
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
	ent.activity = ""
	l.entries[id] = ent
	l.mu.Unlock()
}

func (l *livePreview) appendThinking(id string, gen uint64, delta string) {
	if l == nil || id == "" || delta == "" {
		return
	}
	l.mu.Lock()
	ent, ok := l.entries[id]
	if !ok || ent.gen != gen {
		l.mu.Unlock()
		return
	}
	combined := ent.thinkingTail + delta
	if len(combined) > liveMaxActivityBytes {
		combined = liveTrimTailUTF8(combined, liveMaxActivityBytes)
	}
	ent.thinkingTail = combined
	snippet := strings.Join(strings.Fields(strings.TrimSpace(combined)), " ")
	if snippet != "" {
		ent.activity = "Thinking: (" + snippet + ")"
	} else {
		ent.activity = "Thinking..."
	}
	l.entries[id] = ent
	l.mu.Unlock()
}

func (l *livePreview) setActivity(id string, gen uint64, activity string) {
	if l == nil || id == "" {
		return
	}
	l.mu.Lock()
	ent, ok := l.entries[id]
	if !ok || ent.gen != gen {
		l.mu.Unlock()
		return
	}
	clean := strings.Join(strings.Fields(strings.TrimSpace(activity)), " ")
	if len(clean) > liveMaxActivityBytes {
		clean = liveTrimTailUTF8(clean, liveMaxActivityBytes)
	}
	ent.activity = clean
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

// splice populates Agent.Live and Agent.LiveActivity on a status Snapshot for
// currently running agents without touching persisted storage.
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
			snap.Agents[i].LiveActivity = ""
			continue
		}
		if ent, ok := l.entries[snap.Agents[i].ID]; ok {
			if ent.text != "" {
				snap.Agents[i].Live = ent.text
			}
			if ent.activity != "" {
				snap.Agents[i].LiveActivity = ent.activity
			}
		}
	}
	l.mu.RUnlock()
}

func liveTrimTailUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
