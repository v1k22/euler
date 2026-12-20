// Package ultra implements Euler's opt-in persistent multi-agent mode.
package ultra

import (
	"context"

	"euler/internal/llm"
)

const DefaultModel = "opencode-go/deepseek-v4.1-flash"
const Leader = "leader"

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
	CostUSD                                                                                     float64
	LastPromptTokens                                                                            int
	LastCacheHitTokens                                                                          int
	ContextTokens                                                                               int
	ContextWindow                                                                               int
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
	ReadOnly                                            bool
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
	Owner, Path, Host, Job, Status string
	PID                            int
	Updated                        int64
}

// Request and Snapshot are the client/runtime contract. Snapshot deliberately excludes raw LLM history.
type Request struct {
	Op, AgentID, Text, ID, Project, Path, Host, Parent, Name string
	ReadOnly                                                 bool
}
type Snapshot struct {
	Agents    []Agent
	Tasks     []Task
	Questions []Question
	Leases    []Lease
	Project   string
	Error     string
}
type Call func(context.Context, Request) (Snapshot, error)

// Planner is independently injectable so the scheduler can be tested offline.
type Planner interface {
	Chat(ctx context.Context, a Agent, system string, tools []llm.Tool, onText func(string)) (llm.Message, error)
	Route(ctx context.Context, request string, candidates []Agent) (string, error)
	Compact(ctx context.Context, a Agent) ([]llm.Message, error)
}
