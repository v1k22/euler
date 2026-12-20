// Package ultra implements Euler's opt-in persistent multi-agent mode.
package ultra

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sync"

	"euler/internal/llm"
)

const DefaultModel = "opencode-go/deepseek-v4.1-flash"
const Leader = "leader"

const (
	TaskModeQuick    = "quick"
	TaskModeStandard = "standard"
	TaskModeDeep     = "deep"

	LeaseModeRead  = "read"
	LeaseModeWrite = "write"
)

var (
	buildFingerprintOnce sync.Once
	buildFingerprintVal  string
)

// BuildFingerprint returns a short content hash of the running binary so CLI
// clients can detect when an already-running Ultra daemon is on an older build.
func BuildFingerprint() string {
	buildFingerprintOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil || exe == "" {
			return
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
			exe = resolved
		}
		f, err := os.Open(exe)
		if err != nil {
			return
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return
		}
		buildFingerprintVal = hex.EncodeToString(h.Sum(nil))[:12]
	})
	return buildFingerprintVal
}

// Policy paths are absolute after loading. Named hosts are remote CLI inventory IDs.
type Policy struct {
	Models        map[string]string `json:"models"`
	Effort        string            `json:"effort"`
	Projects      map[string]string `json:"projects"`
	Hosts         []string          `json:"hosts"`
	MaxSessions   int               `json:"max_sessions"`
	CompactTokens int               `json:"compact_tokens"`
}

// All times are Unix milliseconds. IDs are stable, not display names.
type State struct {
	Project   string
	Agents    map[string]*Agent
	Tasks     map[string]*Task
	Questions map[string]*Question
	Messages  []Envelope
	Knowledge []Memory
	Leases    map[string]*Lease
}
type Agent struct {
	ID, Name, Role, Parent, TaskID, Status, Summary, Project, Path, Branch, Host, Model, Effort string
	Live                                                                                        string
	LiveActivity                                                                                string
	CostUSD                                                                                     float64
	LastPromptTokens                                                                            int
	LastCacheHitTokens                                                                          int
	ContextTokens                                                                               int
	ContextWindow                                                                               int
	TotalInputTokens                                                                            int
	TotalOutputTokens                                                                           int
	TotalCachedTokens                                                                           int
	LLMCalls                                                                                    int
	ToolCalls                                                                                   int
	InferenceMS                                                                                 int64
	ToolMS                                                                                      int64
	LeaseWaitMS                                                                                 int64
	Updated                                                                                     int64
	History                                                                                     []llm.Message
	Transcript                                                                                  []Line
	Inbox                                                                                       []Envelope
	Pending                                                                                     *Envelope
}
type Line struct {
	Kind, Text string
	At         int64
}
type Task struct {
	ID, Title, Owner, Project, Status, Criteria, Report string
	Mode                                                string
	ReadOnly                                            bool
	CostUSD                                             float64
	LLMCalls                                            int
	ToolCalls                                           int
	Started                                             int64
	Members                                             []string
	Handoffs                                            map[string]string
	Board                                               []Entry
}
type Entry struct {
	ID, Author, Kind, Text, Ref string
	At                          int64
}
type Question struct {
	ID, AgentID, TaskID, Text, Answer string
	Options                           []string
	At                                int64
}
type Envelope struct {
	ID, From, To, TaskID, Kind, Text, ReplyTo string
	At                                        int64
}
type Memory struct {
	ID, Kind, Project, AgentID, TaskID, Text string
	At                                       int64
}
type Lease struct {
	Owner, Path, Host, Job, Status, Mode string
	PID                                  int
	Updated                              int64
}

// Request and Snapshot are the client/runtime contract. Snapshot deliberately excludes raw LLM history.
type Request struct {
	Op, AgentID, Text, ID, Project, Path, Host, Parent, Name string
	ReadOnly                                                 bool
}
type Snapshot struct {
	Agents        []Agent
	Tasks         []Task
	Questions     []Question
	Leases        []Lease
	Project       string
	DaemonVersion string
	DaemonPID     int
	Error         string
}
type Call func(context.Context, Request) (Snapshot, error)

// Planner is independently injectable so the scheduler can be tested offline.
type Planner interface {
	Chat(ctx context.Context, a Agent, system string, tools []llm.Tool, onText func(string)) (llm.Message, error)
	Route(ctx context.Context, request string, candidates []Agent) (string, error)
	Compact(ctx context.Context, a Agent) ([]llm.Message, error)
}
