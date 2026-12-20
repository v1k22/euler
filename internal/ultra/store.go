package ultra

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"euler/internal/llm"
	"go.etcd.io/bbolt"
)

const (
	storeDBFileName  = "ultra.db"
	storeOpenTimeout = 5 * time.Second
)

var (
	storeBucketMeta      = []byte("meta")
	storeBucketAgents    = []byte("agents")
	storeBucketHistories = []byte("histories")
	storeBucketTasks     = []byte("tasks")
	storeBucketQuestions = []byte("questions")
	storeBucketLeases    = []byte("leases")

	storeMetaKeyProject   = []byte("project")
	storeMetaKeyMessages  = []byte("messages")
	storeMetaKeyKnowledge = []byte("knowledge")

	errStoreClosed = errors.New("ultra store: closed")
	storeIDSeq     atomic.Uint64
)

// Store provides ACID bbolt persistence for Euler Ultra state with per-agent
// keyed metadata and differentially persisted LLM histories.
type Store struct {
	mu            sync.RWMutex
	db            *bbolt.DB
	closed        bool
	historyWrites atomic.Int64 // internal metric for verifying untouched histories are not rewritten
}

// storeAgentMeta persists all Agent fields except History, which is stored in
// its own bucket so snapshots skip histories and updates avoid rewriting
// untouched histories.
type storeAgentMeta struct {
	ID                 string     `json:"id"`
	Name               string     `json:"name"`
	Role               string     `json:"role"`
	Parent             string     `json:"parent"`
	TaskID             string     `json:"task_id"`
	Status             string     `json:"status"`
	Summary            string     `json:"summary"`
	Project            string     `json:"project"`
	Path               string     `json:"path"`
	Branch             string     `json:"branch"`
	Host               string     `json:"host"`
	Model              string     `json:"model"`
	Effort             string     `json:"effort,omitempty"`
	CostUSD            float64    `json:"cost_usd,omitempty"`
	LastPromptTokens   int        `json:"last_prompt_tokens,omitempty"`
	LastCacheHitTokens int        `json:"last_cache_hit_tokens,omitempty"`
	ContextTokens      int        `json:"context_tokens,omitempty"`
	ContextWindow      int        `json:"context_window,omitempty"`
	TotalInputTokens   int        `json:"total_input_tokens,omitempty"`
	TotalOutputTokens  int        `json:"total_output_tokens,omitempty"`
	TotalCachedTokens  int        `json:"total_cached_tokens,omitempty"`
	LLMCalls           int        `json:"llm_calls,omitempty"`
	ToolCalls          int        `json:"tool_calls,omitempty"`
	InferenceMS        int64      `json:"inference_ms,omitempty"`
	ToolMS             int64      `json:"tool_ms,omitempty"`
	LeaseWaitMS        int64      `json:"lease_wait_ms,omitempty"`
	Updated            int64      `json:"updated"`
	Transcript         []Line     `json:"transcript,omitempty"`
	Inbox              []Envelope `json:"inbox,omitempty"`
	Pending            *Envelope  `json:"pending,omitempty"`
}

func (m storeAgentMeta) toAgent(history []llm.Message) *Agent {
	return &Agent{
		ID:                 m.ID,
		Name:               m.Name,
		Role:               m.Role,
		Parent:             m.Parent,
		TaskID:             m.TaskID,
		Status:             m.Status,
		Summary:            m.Summary,
		Project:            m.Project,
		Path:               m.Path,
		Branch:             m.Branch,
		Host:               m.Host,
		Model:              m.Model,
		Effort:             m.Effort,
		CostUSD:            m.CostUSD,
		LastPromptTokens:   m.LastPromptTokens,
		LastCacheHitTokens: m.LastCacheHitTokens,
		ContextTokens:      m.ContextTokens,
		ContextWindow:      m.ContextWindow,
		TotalInputTokens:   m.TotalInputTokens,
		TotalOutputTokens:  m.TotalOutputTokens,
		TotalCachedTokens:  m.TotalCachedTokens,
		LLMCalls:           m.LLMCalls,
		ToolCalls:          m.ToolCalls,
		InferenceMS:        m.InferenceMS,
		ToolMS:             m.ToolMS,
		LeaseWaitMS:        m.LeaseWaitMS,
		Updated:            m.Updated,
		History:            history,
		Transcript:         m.Transcript,
		Inbox:              m.Inbox,
		Pending:            m.Pending,
	}
}

func (m storeAgentMeta) toPublicAgent() Agent {
	var transcript []Line
	if len(m.Transcript) > 0 {
		transcript = make([]Line, len(m.Transcript))
		copy(transcript, m.Transcript)
	}
	return Agent{
		ID:                 m.ID,
		Name:               m.Name,
		Role:               m.Role,
		Parent:             m.Parent,
		TaskID:             m.TaskID,
		Status:             m.Status,
		Summary:            m.Summary,
		Project:            m.Project,
		Path:               m.Path,
		Branch:             m.Branch,
		Host:               m.Host,
		Model:              m.Model,
		Effort:             m.Effort,
		CostUSD:            m.CostUSD,
		LastPromptTokens:   m.LastPromptTokens,
		LastCacheHitTokens: m.LastCacheHitTokens,
		ContextTokens:      m.ContextTokens,
		ContextWindow:      m.ContextWindow,
		TotalInputTokens:   m.TotalInputTokens,
		TotalOutputTokens:  m.TotalOutputTokens,
		TotalCachedTokens:  m.TotalCachedTokens,
		LLMCalls:           m.LLMCalls,
		ToolCalls:          m.ToolCalls,
		InferenceMS:        m.InferenceMS,
		ToolMS:             m.ToolMS,
		LeaseWaitMS:        m.LeaseWaitMS,
		Updated:            m.Updated,
		Transcript:         transcript,
	}
}

func storeMetaFromAgent(key string, a *Agent) storeAgentMeta {
	id := a.ID
	if id == "" {
		id = key
	}
	return storeAgentMeta{
		ID:                 id,
		Name:               a.Name,
		Role:               a.Role,
		Parent:             a.Parent,
		TaskID:             a.TaskID,
		Status:             a.Status,
		Summary:            a.Summary,
		Project:            a.Project,
		Path:               a.Path,
		Branch:             a.Branch,
		Host:               a.Host,
		Model:              a.Model,
		Effort:             a.Effort,
		CostUSD:            a.CostUSD,
		LastPromptTokens:   a.LastPromptTokens,
		LastCacheHitTokens: a.LastCacheHitTokens,
		ContextTokens:      a.ContextTokens,
		ContextWindow:      a.ContextWindow,
		TotalInputTokens:   a.TotalInputTokens,
		TotalOutputTokens:  a.TotalOutputTokens,
		TotalCachedTokens:  a.TotalCachedTokens,
		LLMCalls:           a.LLMCalls,
		ToolCalls:          a.ToolCalls,
		InferenceMS:        a.InferenceMS,
		ToolMS:             a.ToolMS,
		LeaseWaitMS:        a.LeaseWaitMS,
		Updated:            a.Updated,
		Transcript:         a.Transcript,
		Inbox:              a.Inbox,
		Pending:            a.Pending,
	}
}

// now returns the current Unix timestamp in milliseconds.
func now() int64 {
	return time.Now().UnixMilli()
}

// newID generates a stable, collision-resistant unique identifier.
func newID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		binary.BigEndian.PutUint64(buf[:], uint64(time.Now().UnixNano())^storeIDSeq.Add(1))
	}
	return hex.EncodeToString(buf[:])
}

// OpenStore opens or creates the bbolt database under dir, initializes required
// buckets, and ensures the initial leader agent record exists (leaving its
// initial project and path for the engine to assign).
func OpenStore(dir string) (*Store, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("ultra store: directory path is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("ultra store: create dir %s: %w", dir, err)
	}

	dbPath := filepath.Join(dir, storeDBFileName)
	db, err := bbolt.Open(dbPath, 0o600, &bbolt.Options{Timeout: storeOpenTimeout})
	if err != nil {
		return nil, fmt.Errorf("ultra store: open %s: %w", dbPath, err)
	}

	err = db.Update(func(tx *bbolt.Tx) error {
		for _, name := range [][]byte{
			storeBucketMeta,
			storeBucketAgents,
			storeBucketHistories,
			storeBucketTasks,
			storeBucketQuestions,
			storeBucketLeases,
		} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return fmt.Errorf("create bucket %q: %w", string(name), err)
			}
		}

		agents := tx.Bucket(storeBucketAgents)
		if agents.Get([]byte(Leader)) == nil {
			leaderMeta := storeAgentMeta{
				ID:      Leader,
				Name:    Leader,
				Role:    "leader",
				Status:  "idle",
				Updated: now(),
			}
			raw, err := json.Marshal(leaderMeta)
			if err != nil {
				return fmt.Errorf("marshal initial leader: %w", err)
			}
			if err := agents.Put([]byte(Leader), raw); err != nil {
				return fmt.Errorf("put initial leader: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ultra store: init %s: %w", dbPath, err)
	}

	return &Store{db: db}, nil
}

// Close closes the underlying bbolt database. Calling Close more than once is a no-op.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		s.closed = true
		return nil
	}
	s.closed = true
	return s.db.Close()
}

// View executes fn against a fresh isolated State inside a read-only transaction.
// Nested View/Update calls from inside fn are not permitted.
func (s *Store) View(fn func(*State) error) error {
	if s == nil {
		return errStoreClosed
	}
	if fn == nil {
		return errors.New("ultra store: nil View callback")
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.db == nil {
		return errStoreClosed
	}

	return s.db.View(func(tx *bbolt.Tx) error {
		st, _, err := storeLoadState(tx, false)
		if err != nil {
			return err
		}
		return fn(st)
	})
}

// Update executes fn against a fresh isolated State inside a read-write
// transaction. If fn returns an error, all mutations are rolled back atomically.
// Only modified records and modified agent histories are rewritten.
// Nested View/Update calls from inside fn are not permitted.
func (s *Store) Update(fn func(*State) error) error {
	if s == nil {
		return errStoreClosed
	}
	if fn == nil {
		return errors.New("ultra store: nil Update callback")
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.db == nil {
		return errStoreClosed
	}

	var histWrites int64
	err := s.db.Update(func(tx *bbolt.Tx) error {
		st, base, err := storeLoadState(tx, true)
		if err != nil {
			return err
		}
		if err := fn(st); err != nil {
			return err
		}
		var n int64
		n, err = storePersistDiff(tx, st, base)
		if err != nil {
			return err
		}
		histWrites = n
		return nil
	})
	if err == nil && histWrites > 0 {
		s.historyWrites.Add(histWrites)
	}
	return err
}

// Snapshot returns a consistently ordered, read-only public snapshot of the store.
// Private fields (Agent.History, Agent.Inbox, Agent.Pending) are omitted,
// Agent.Transcript is preserved, and Questions contains only unanswered questions.
func (s *Store) Snapshot() (Snapshot, error) {
	if s == nil {
		return Snapshot{}, errStoreClosed
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.db == nil {
		return Snapshot{}, errStoreClosed
	}

	var snap Snapshot
	err := s.db.View(func(tx *bbolt.Tx) error {
		meta := tx.Bucket(storeBucketMeta)
		if meta != nil {
			if raw := meta.Get(storeMetaKeyProject); raw != nil {
				snap.Project = string(raw)
			}
		}

		// Agents (skip histories bucket completely for Snapshot performance and privacy).
		agentsBkt := tx.Bucket(storeBucketAgents)
		snap.Agents = make([]Agent, 0)
		if agentsBkt != nil {
			if err := agentsBkt.ForEach(func(k, v []byte) error {
				var m storeAgentMeta
				if err := json.Unmarshal(v, &m); err != nil {
					return fmt.Errorf("unmarshal agent %q: %w", string(k), err)
				}
				if m.ID == "" {
					m.ID = string(k)
				}
				snap.Agents = append(snap.Agents, m.toPublicAgent())
				return nil
			}); err != nil {
				return err
			}
		}
		sort.Slice(snap.Agents, func(i, j int) bool {
			ri, rj := storeRoleRank(snap.Agents[i]), storeRoleRank(snap.Agents[j])
			if ri != rj {
				return ri < rj
			}
			return snap.Agents[i].ID < snap.Agents[j].ID
		})

		// Tasks.
		tasksBkt := tx.Bucket(storeBucketTasks)
		snap.Tasks = make([]Task, 0)
		if tasksBkt != nil {
			if err := tasksBkt.ForEach(func(k, v []byte) error {
				var t Task
				if err := json.Unmarshal(v, &t); err != nil {
					return fmt.Errorf("unmarshal task %q: %w", string(k), err)
				}
				if t.ID == "" {
					t.ID = string(k)
				}
				snap.Tasks = append(snap.Tasks, storeCloneTask(t))
				return nil
			}); err != nil {
				return err
			}
		}
		sort.Slice(snap.Tasks, func(i, j int) bool {
			if snap.Tasks[i].Started != snap.Tasks[j].Started {
				return snap.Tasks[i].Started < snap.Tasks[j].Started
			}
			return snap.Tasks[i].ID < snap.Tasks[j].ID
		})

		// Questions (unanswered only).
		questionsBkt := tx.Bucket(storeBucketQuestions)
		snap.Questions = make([]Question, 0)
		if questionsBkt != nil {
			if err := questionsBkt.ForEach(func(k, v []byte) error {
				var q Question
				if err := json.Unmarshal(v, &q); err != nil {
					return fmt.Errorf("unmarshal question %q: %w", string(k), err)
				}
				if strings.TrimSpace(q.Answer) != "" {
					return nil
				}
				if q.ID == "" {
					q.ID = string(k)
				}
				snap.Questions = append(snap.Questions, storeCloneQuestion(q))
				return nil
			}); err != nil {
				return err
			}
		}
		sort.Slice(snap.Questions, func(i, j int) bool {
			if snap.Questions[i].At != snap.Questions[j].At {
				return snap.Questions[i].At < snap.Questions[j].At
			}
			return snap.Questions[i].ID < snap.Questions[j].ID
		})

		// Leases.
		leasesBkt := tx.Bucket(storeBucketLeases)
		snap.Leases = make([]Lease, 0)
		if leasesBkt != nil {
			if err := leasesBkt.ForEach(func(k, v []byte) error {
				var l Lease
				if err := json.Unmarshal(v, &l); err != nil {
					return fmt.Errorf("unmarshal lease %q: %w", string(k), err)
				}
				snap.Leases = append(snap.Leases, l)
				return nil
			}); err != nil {
				return err
			}
		}
		sort.Slice(snap.Leases, func(i, j int) bool {
			li, lj := snap.Leases[i], snap.Leases[j]
			if li.Host != lj.Host {
				return li.Host < lj.Host
			}
			if li.Path != lj.Path {
				return li.Path < lj.Path
			}
			if li.Owner != lj.Owner {
				return li.Owner < lj.Owner
			}
			if li.Job != lj.Job {
				return li.Job < lj.Job
			}
			return li.Updated < lj.Updated
		})

		return nil
	})
	if err != nil {
		return Snapshot{}, err
	}
	snap.DaemonVersion = BuildFingerprint()
	snap.DaemonPID = os.Getpid()
	return snap, nil
}

// Evict performs safe LRU eviction of finished junior sessions until total
// stored agents is <= max or no eligible junior sessions remain.
// It never evicts non-junior agents, non-terminal juniors, or juniors linked to
// unresolved tasks, active leases, unresolved inbox/pending envelopes, waiters,
// unanswered questions, or active task groups. Task handoffs, boards, reports,
// shared memory, and historical messages are preserved even after eviction.
func (s *Store) Evict(max int) error {
	if max <= 0 {
		return nil
	}
	return s.Update(func(st *State) error {
		if len(st.Agents) <= max {
			return nil
		}

		lastSent := storeBuildLastSentIndex(st.Messages)
		candidates := make([]*Agent, 0)
		for k, a := range st.Agents {
			if a == nil {
				continue
			}
			if a.ID == "" {
				a.ID = k
			}
			if storeCanEvictAgent(st, a, lastSent) {
				candidates = append(candidates, a)
			}
		}
		if len(candidates) == 0 {
			return nil
		}

		// Least recently updated first; tie-break by ID for deterministic eviction.
		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].Updated != candidates[j].Updated {
				return candidates[i].Updated < candidates[j].Updated
			}
			return candidates[i].ID < candidates[j].ID
		})

		excess := len(st.Agents) - max
		for i := 0; i < len(candidates) && excess > 0; i++ {
			delete(st.Agents, candidates[i].ID)
			excess--
		}
		return nil
	})
}

type storeBaseline struct {
	project        string
	messagesRaw    []byte
	knowledgeRaw   []byte
	agentsRaw      map[string][]byte
	historyPresent map[string]bool
	historyHashes  map[string][32]byte
	historyOrphans []string
	tasksRaw       map[string][]byte
	questionsRaw   map[string][]byte
	leasesRaw      map[string][]byte
}

func storeLoadState(tx *bbolt.Tx, trackBaseline bool) (*State, *storeBaseline, error) {
	st := &State{
		Agents:    make(map[string]*Agent),
		Tasks:     make(map[string]*Task),
		Questions: make(map[string]*Question),
		Leases:    make(map[string]*Lease),
	}

	var base *storeBaseline
	if trackBaseline {
		base = &storeBaseline{
			agentsRaw:      make(map[string][]byte),
			historyPresent: make(map[string]bool),
			historyHashes:  make(map[string][32]byte),
			tasksRaw:       make(map[string][]byte),
			questionsRaw:   make(map[string][]byte),
			leasesRaw:      make(map[string][]byte),
		}
	}

	if meta := tx.Bucket(storeBucketMeta); meta != nil {
		if raw := meta.Get(storeMetaKeyProject); raw != nil {
			st.Project = string(raw)
			if base != nil {
				base.project = st.Project
			}
		}
		if raw := meta.Get(storeMetaKeyMessages); len(raw) > 0 {
			if base != nil {
				base.messagesRaw = bytes.Clone(raw)
			}
			if err := json.Unmarshal(raw, &st.Messages); err != nil {
				return nil, nil, fmt.Errorf("ultra store: unmarshal messages: %w", err)
			}
		}
		if raw := meta.Get(storeMetaKeyKnowledge); len(raw) > 0 {
			if base != nil {
				base.knowledgeRaw = bytes.Clone(raw)
			}
			if err := json.Unmarshal(raw, &st.Knowledge); err != nil {
				return nil, nil, fmt.Errorf("ultra store: unmarshal knowledge: %w", err)
			}
		}
	}

	if agentsBkt := tx.Bucket(storeBucketAgents); agentsBkt != nil {
		if err := agentsBkt.ForEach(func(k, v []byte) error {
			key := string(k)
			if base != nil {
				base.agentsRaw[key] = bytes.Clone(v)
			}
			var m storeAgentMeta
			if err := json.Unmarshal(v, &m); err != nil {
				return fmt.Errorf("ultra store: unmarshal agent %q: %w", key, err)
			}
			if m.ID == "" {
				m.ID = key
			}
			st.Agents[key] = m.toAgent(nil)
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}

	if histBkt := tx.Bucket(storeBucketHistories); histBkt != nil {
		if err := histBkt.ForEach(func(k, v []byte) error {
			key := string(k)
			a, ok := st.Agents[key]
			if !ok {
				if base != nil {
					base.historyOrphans = append(base.historyOrphans, key)
				}
				return nil
			}
			var h []llm.Message
			if len(v) > 0 {
				if err := json.Unmarshal(v, &h); err != nil {
					return fmt.Errorf("ultra store: unmarshal history %q: %w", key, err)
				}
			}
			a.History = h
			if base != nil {
				base.historyPresent[key] = true
				base.historyHashes[key] = storeHashHistory(h)
			}
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}

	if tasksBkt := tx.Bucket(storeBucketTasks); tasksBkt != nil {
		if err := tasksBkt.ForEach(func(k, v []byte) error {
			key := string(k)
			if base != nil {
				base.tasksRaw[key] = bytes.Clone(v)
			}
			var t Task
			if err := json.Unmarshal(v, &t); err != nil {
				return fmt.Errorf("ultra store: unmarshal task %q: %w", key, err)
			}
			if t.ID == "" {
				t.ID = key
			}
			if t.Handoffs == nil {
				t.Handoffs = make(map[string]string)
			}
			st.Tasks[key] = &t
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}

	if questionsBkt := tx.Bucket(storeBucketQuestions); questionsBkt != nil {
		if err := questionsBkt.ForEach(func(k, v []byte) error {
			key := string(k)
			if base != nil {
				base.questionsRaw[key] = bytes.Clone(v)
			}
			var q Question
			if err := json.Unmarshal(v, &q); err != nil {
				return fmt.Errorf("ultra store: unmarshal question %q: %w", key, err)
			}
			if q.ID == "" {
				q.ID = key
			}
			st.Questions[key] = &q
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}

	if leasesBkt := tx.Bucket(storeBucketLeases); leasesBkt != nil {
		if err := leasesBkt.ForEach(func(k, v []byte) error {
			key := string(k)
			if base != nil {
				base.leasesRaw[key] = bytes.Clone(v)
			}
			var l Lease
			if err := json.Unmarshal(v, &l); err != nil {
				return fmt.Errorf("ultra store: unmarshal lease %q: %w", key, err)
			}
			st.Leases[key] = &l
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}

	return st, base, nil
}

func storePersistDiff(tx *bbolt.Tx, st *State, base *storeBaseline) (int64, error) {
	var histWrites int64
	meta := tx.Bucket(storeBucketMeta)
	if st.Project != base.project {
		if err := meta.Put(storeMetaKeyProject, []byte(st.Project)); err != nil {
			return 0, fmt.Errorf("ultra store: put project: %w", err)
		}
	}

	if err := storePutMetaSlice(meta, storeMetaKeyMessages, st.Messages, base.messagesRaw); err != nil {
		return 0, fmt.Errorf("ultra store: put messages: %w", err)
	}
	if err := storePutMetaSlice(meta, storeMetaKeyKnowledge, st.Knowledge, base.knowledgeRaw); err != nil {
		return 0, fmt.Errorf("ultra store: put knowledge: %w", err)
	}

	// Agents and Histories.
	agentsBkt := tx.Bucket(storeBucketAgents)
	histBkt := tx.Bucket(storeBucketHistories)
	for _, orphan := range base.historyOrphans {
		if err := histBkt.Delete([]byte(orphan)); err != nil {
			return 0, fmt.Errorf("ultra store: delete orphan history %q: %w", orphan, err)
		}
	}
	for oldKey := range base.agentsRaw {
		if st.Agents == nil || st.Agents[oldKey] == nil {
			if err := agentsBkt.Delete([]byte(oldKey)); err != nil {
				return 0, fmt.Errorf("ultra store: delete agent %q: %w", oldKey, err)
			}
			if base.historyPresent[oldKey] {
				if err := histBkt.Delete([]byte(oldKey)); err != nil {
					return 0, fmt.Errorf("ultra store: delete history %q: %w", oldKey, err)
				}
			}
		}
	}
	agentKeys := storeSortedMapKeys(st.Agents)
	for _, k := range agentKeys {
		a := st.Agents[k]
		if a == nil {
			continue
		}
		if k == "" {
			return 0, errors.New("ultra store: empty agent key")
		}
		encodedMeta, err := json.Marshal(storeMetaFromAgent(k, a))
		if err != nil {
			return 0, fmt.Errorf("ultra store: marshal agent %q: %w", k, err)
		}
		if prev, ok := base.agentsRaw[k]; !ok || !bytes.Equal(encodedMeta, prev) {
			if err := agentsBkt.Put([]byte(k), encodedMeta); err != nil {
				return 0, fmt.Errorf("ultra store: put agent %q: %w", k, err)
			}
		}

		if len(a.History) == 0 {
			if base.historyPresent[k] {
				if err := histBkt.Delete([]byte(k)); err != nil {
					return 0, fmt.Errorf("ultra store: delete empty history %q: %w", k, err)
				}
			}
		} else {
			curHash := storeHashHistory(a.History)
			if !base.historyPresent[k] || curHash != base.historyHashes[k] {
				encodedHist, err := json.Marshal(a.History)
				if err != nil {
					return 0, fmt.Errorf("ultra store: marshal history %q: %w", k, err)
				}
				if err := histBkt.Put([]byte(k), encodedHist); err != nil {
					return 0, fmt.Errorf("ultra store: put history %q: %w", k, err)
				}
				histWrites++
			}
		}
	}

	// Tasks.
	tasksBkt := tx.Bucket(storeBucketTasks)
	for oldKey := range base.tasksRaw {
		if st.Tasks == nil || st.Tasks[oldKey] == nil {
			if err := tasksBkt.Delete([]byte(oldKey)); err != nil {
				return 0, fmt.Errorf("ultra store: delete task %q: %w", oldKey, err)
			}
		}
	}
	for _, k := range storeSortedMapKeys(st.Tasks) {
		t := st.Tasks[k]
		if t == nil {
			continue
		}
		if k == "" {
			return 0, errors.New("ultra store: empty task key")
		}
		cp := *t
		if cp.ID == "" {
			cp.ID = k
		}
		if cp.Handoffs == nil {
			cp.Handoffs = make(map[string]string)
		}
		encoded, err := json.Marshal(cp)
		if err != nil {
			return 0, fmt.Errorf("ultra store: marshal task %q: %w", k, err)
		}
		if prev, ok := base.tasksRaw[k]; !ok || !bytes.Equal(encoded, prev) {
			if err := tasksBkt.Put([]byte(k), encoded); err != nil {
				return 0, fmt.Errorf("ultra store: put task %q: %w", k, err)
			}
		}
	}

	// Questions.
	questionsBkt := tx.Bucket(storeBucketQuestions)
	for oldKey := range base.questionsRaw {
		if st.Questions == nil || st.Questions[oldKey] == nil {
			if err := questionsBkt.Delete([]byte(oldKey)); err != nil {
				return 0, fmt.Errorf("ultra store: delete question %q: %w", oldKey, err)
			}
		}
	}
	for _, k := range storeSortedMapKeys(st.Questions) {
		q := st.Questions[k]
		if q == nil {
			continue
		}
		if k == "" {
			return 0, errors.New("ultra store: empty question key")
		}
		cp := *q
		if cp.ID == "" {
			cp.ID = k
		}
		encoded, err := json.Marshal(cp)
		if err != nil {
			return 0, fmt.Errorf("ultra store: marshal question %q: %w", k, err)
		}
		if prev, ok := base.questionsRaw[k]; !ok || !bytes.Equal(encoded, prev) {
			if err := questionsBkt.Put([]byte(k), encoded); err != nil {
				return 0, fmt.Errorf("ultra store: put question %q: %w", k, err)
			}
		}
	}

	// Leases.
	leasesBkt := tx.Bucket(storeBucketLeases)
	for oldKey := range base.leasesRaw {
		if st.Leases == nil || st.Leases[oldKey] == nil {
			if err := leasesBkt.Delete([]byte(oldKey)); err != nil {
				return 0, fmt.Errorf("ultra store: delete lease %q: %w", oldKey, err)
			}
		}
	}
	for _, k := range storeSortedMapKeys(st.Leases) {
		l := st.Leases[k]
		if l == nil {
			continue
		}
		if k == "" {
			return 0, errors.New("ultra store: empty lease key")
		}
		encoded, err := json.Marshal(*l)
		if err != nil {
			return 0, fmt.Errorf("ultra store: marshal lease %q: %w", k, err)
		}
		if prev, ok := base.leasesRaw[k]; !ok || !bytes.Equal(encoded, prev) {
			if err := leasesBkt.Put([]byte(k), encoded); err != nil {
				return 0, fmt.Errorf("ultra store: put lease %q: %w", k, err)
			}
		}
	}

	return histWrites, nil
}

func storePutMetaSlice[T any](bkt *bbolt.Bucket, key []byte, slice []T, prev []byte) error {
	if len(slice) == 0 {
		if len(prev) == 0 {
			return nil
		}
		return bkt.Delete(key)
	}
	encoded, err := json.Marshal(slice)
	if err != nil {
		return err
	}
	if bytes.Equal(encoded, prev) {
		return nil
	}
	return bkt.Put(key, encoded)
}

func storeSortedMapKeys[V any](m map[string]V) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func storeHashHistory(history []llm.Message) [32]byte {
	h := sha256.New()
	var lenBuf [8]byte
	writeLen := func(n int) {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(n))
		_, _ = h.Write(lenBuf[:])
	}
	writeStr := func(s string) {
		writeLen(len(s))
		_, _ = h.Write([]byte(s))
	}

	writeLen(len(history))
	for i := range history {
		m := &history[i]
		writeStr(m.Role)
		writeStr(m.Content)
		writeStr(m.ReasoningContent)
		writeStr(m.ReasoningSignature)
		writeStr(m.ToolCallID)
		writeStr(m.Name)
		writeLen(len(m.ToolCalls))
		for j := range m.ToolCalls {
			tc := &m.ToolCalls[j]
			writeStr(tc.ID)
			writeStr(tc.Type)
			writeStr(tc.ThoughtSignature)
			writeStr(tc.Function.Name)
			writeStr(tc.Function.Arguments)
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func storeRoleRank(a Agent) int {
	if a.ID == Leader || a.Role == "leader" {
		return 0
	}
	switch a.Role {
	case "senior":
		return 1
	case "junior":
		return 2
	default:
		return 3
	}
}

func storeCloneTask(t Task) Task {
	cp := t
	if len(t.Members) > 0 {
		cp.Members = make([]string, len(t.Members))
		copy(cp.Members, t.Members)
	}
	cp.Handoffs = make(map[string]string, len(t.Handoffs))
	for k, v := range t.Handoffs {
		cp.Handoffs[k] = v
	}
	if len(t.Board) > 0 {
		cp.Board = make([]Entry, len(t.Board))
		copy(cp.Board, t.Board)
	}
	return cp
}

func storeCloneQuestion(q Question) Question {
	cp := q
	if len(q.Options) > 0 {
		cp.Options = make([]string, len(q.Options))
		copy(cp.Options, q.Options)
	}
	return cp
}

func storeIsTerminalStatus(status string) bool {
	switch status {
	case "completed", "failed", "cancelled":
		return true
	default:
		return false
	}
}

func storeBuildLastSentIndex(msgs []Envelope) map[string]map[string]int {
	if len(msgs) == 0 {
		return nil
	}
	idx := make(map[string]map[string]int)
	for i, env := range msgs {
		if env.From == "" || env.To == "" {
			continue
		}
		dst := idx[env.From]
		if dst == nil {
			dst = make(map[string]int)
			idx[env.From] = dst
		}
		dst[env.To] = i
	}
	return idx
}

func storeHasUnansweredMessage(lastSent map[string]map[string]int, sender, recipient string) bool {
	if lastSent == nil {
		return false
	}
	sentIdx, ok := lastSent[sender][recipient]
	if !ok {
		return false
	}
	replyIdx, replied := lastSent[recipient][sender]
	return !replied || replyIdx < sentIdx
}

func storeHasEnvelopeRef(inbox []Envelope, pending *Envelope, agentID string) bool {
	if pending != nil && (pending.From == agentID || pending.To == agentID) {
		return true
	}
	for i := range inbox {
		if inbox[i].From == agentID || inbox[i].To == agentID {
			return true
		}
	}
	return false
}

func storeCanEvictAgent(st *State, a *Agent, lastSent map[string]map[string]int) bool {
	if a == nil || a.ID == "" || a.ID == Leader || a.Role != "junior" {
		return false
	}
	if !storeIsTerminalStatus(a.Status) {
		return false
	}
	if len(a.Inbox) > 0 || a.Pending != nil {
		return false
	}

	// Never evict an agent holding a lease.
	for _, l := range st.Leases {
		if l != nil && l.Owner == a.ID {
			return false
		}
	}

	// Never evict an agent with an unanswered question (directly or on its task).
	for _, q := range st.Questions {
		if q == nil || strings.TrimSpace(q.Answer) != "" {
			continue
		}
		if q.AgentID == a.ID || (a.TaskID != "" && q.TaskID == a.TaskID) {
			return false
		}
	}

	// Never evict an agent bound to an unresolved task or an active task group.
	if a.TaskID != "" {
		if t := st.Tasks[a.TaskID]; t != nil && !storeIsTerminalStatus(t.Status) {
			return false
		}
	}
	for _, t := range st.Tasks {
		if t == nil {
			continue
		}
		related := (a.TaskID != "" && t.ID == a.TaskID) || t.Owner == a.ID || slices.Contains(t.Members, a.ID)
		if !related {
			continue
		}
		if !storeIsTerminalStatus(t.Status) {
			return false
		}
		// Even if task status is terminal, protect against still-active group members.
		for _, memberID := range t.Members {
			if memberID == "" || memberID == a.ID {
				continue
			}
			other := st.Agents[memberID]
			if other == nil {
				continue
			}
			if other.Role == "junior" && !storeIsTerminalStatus(other.Status) {
				return false
			}
			if other.TaskID == t.ID && !storeIsTerminalStatus(other.Status) {
				return false
			}
		}
		if t.Owner != "" && t.Owner != a.ID {
			if owner := st.Agents[t.Owner]; owner != nil {
				if owner.TaskID == t.ID && !storeIsTerminalStatus(owner.Status) {
					return false
				}
			}
		}
	}

	// Never evict an agent that another agent is waiting on or still processing messages for.
	for _, other := range st.Agents {
		if other == nil || other.ID == a.ID {
			continue
		}
		if other.ID == a.Parent && other.Status == "waiting_peer" {
			return false
		}
		if other.Parent == a.ID && !storeIsTerminalStatus(other.Status) {
			return false
		}
		if a.TaskID != "" && other.TaskID == a.TaskID && !storeIsTerminalStatus(other.Status) {
			return false
		}
		if storeHasEnvelopeRef(other.Inbox, other.Pending, a.ID) {
			return false
		}
		if other.Status == "waiting_peer" && storeHasUnansweredMessage(lastSent, other.ID, a.ID) {
			return false
		}
	}

	return true
}
