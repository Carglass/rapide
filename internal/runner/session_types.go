package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/Carglass/rapide/internal/actions"
	"github.com/Carglass/rapide/internal/proxy"
	"github.com/Carglass/rapide/internal/report"
)

const sessionStateFile = "session.json"

// SessionState is persisted to <out>/session.json while a live session is active.
type SessionState struct {
	SessionID   string    `json:"session_id"`
	PID         int       `json:"pid"`
	URL         string    `json:"url"`
	Token       string    `json:"token"`
	Config      string    `json:"config"`
	ProjectRoot string    `json:"project_root"`
	SessionDir  string    `json:"session_dir"`
	Timeline    string    `json:"timeline"`
	StartedAt   time.Time `json:"started_at"`
	Seed        int64     `json:"seed"`
}

// ProxyInfo describes a running recording proxy.
type ProxyInfo struct {
	Name   string `json:"name"`
	Target string `json:"target"`
	URL    string `json:"url"`
	Port   int    `json:"port"`
}

// CapabilityInfo describes a loaded project capability in a live session.
type CapabilityInfo struct {
	Name      string   `json:"name"`
	Lifecycle string   `json:"lifecycle"`
	Actions   []string `json:"actions"`
}

// ReadyReport is written atomically by the session daemon once startup finishes or fails.
type ReadyReport struct {
	Ready        bool                  `json:"ready"`
	State        *SessionState         `json:"state,omitempty"`
	Participants []*report.Participant `json:"participants,omitempty"`
	Proxies      []ProxyInfo           `json:"proxies,omitempty"`
	Capabilities []CapabilityInfo      `json:"capabilities,omitempty"`
	Error        *report.RunError      `json:"error,omitempty"`
	ExitCode     int                   `json:"exit_code,omitempty"`
}

// ParticipantStatus reports live health and addresses of one managed participant.
type ParticipantStatus struct {
	Name     string   `json:"name"`
	Role     string   `json:"role"`
	Command  []string `json:"command"`
	URL      string   `json:"url,omitempty"`
	Port     int      `json:"port,omitempty"`
	ReadyMS  int64    `json:"ready_ms"`
	Log      string   `json:"log"`
	Alive    bool     `json:"alive"`
	ExitCode *int     `json:"exit_code,omitempty"`
}

// SessionStatus is returned by GET /status on a live session daemon.
type SessionStatus struct {
	Running       bool                `json:"running"`
	SessionID     string              `json:"session_id"`
	PID           int                 `json:"pid"`
	StartedAt     time.Time           `json:"started_at"`
	UptimeMS      int64               `json:"uptime_ms"`
	Seed          int64               `json:"seed"`
	Config        string              `json:"config"`
	SessionDir    string              `json:"session_dir"`
	Timeline      string              `json:"timeline"`
	Participants  []ParticipantStatus `json:"participants,omitempty"`
	Proxies       []ProxyInfo         `json:"proxies,omitempty"`
	Capabilities  []CapabilityInfo    `json:"capabilities,omitempty"`
	ActionSpecs   []*actions.Spec     `json:"action_specs,omitempty"`
	SavedVars     []string            `json:"saved_vars,omitempty"`
	HistoryCount  int                 `json:"history_count"`
	VerifiedCount int                 `json:"verified_count"`
	ObservedCount int                 `json:"observed_count"`
}

// DoRequest is the payload for POST /do.
type DoRequest struct {
	Action    string          `json:"action"`
	Params    map[string]any  `json:"-"`
	RawParams json.RawMessage `json:"params,omitempty"`
}

// StepRequest is the payload for POST /step.
type StepRequest struct {
	Sentence     string `json:"sentence"`
	DocString    string `json:"doc_string,omitempty"`
	DocMediaType string `json:"doc_media_type,omitempty"`
}

// ExecResult is returned by POST /do and POST /step.
type ExecResult struct {
	Status     string                `json:"status"` // verified, observed, ok, failed, error, sut_exited, undefined
	ExitCode   int                   `json:"exit_code"`
	Action     string                `json:"action,omitempty"`
	Sentence   string                `json:"sentence,omitempty"`
	Pattern    string                `json:"pattern,omitempty"`
	Definition string                `json:"definition,omitempty"`
	DurationMS int64                 `json:"duration_ms"`
	Assertions int                   `json:"assertions"`
	Obs        any                   `json:"observation,omitempty"`
	Saved      map[string]any        `json:"saved,omitempty"`
	Evidence   []report.EvidenceItem `json:"evidence,omitempty"`
	Artifacts  []string              `json:"artifacts,omitempty"`
	Gaps       []string              `json:"gaps,omitempty"`
	SUTLog     []string              `json:"sut_log,omitempty"`
	ProxyCalls []proxy.Call          `json:"proxy_calls,omitempty"`
	Timeline   string                `json:"timeline,omitempty"`
	Error      *report.StepError     `json:"error,omitempty"`
	RunError   *report.RunError      `json:"run_error,omitempty"`
}

// RestartRequest is the payload for POST /restart.
type RestartRequest struct {
	Name string `json:"name,omitempty"`
	All  bool   `json:"all,omitempty"`
}

// RestartResult is returned by POST /restart.
type RestartResult struct {
	Restarted    []*report.Participant `json:"restarted,omitempty"`
	Proxies      []ProxyInfo           `json:"proxies,omitempty"`
	Error        *report.RunError      `json:"error,omitempty"`
	ExitCode     int                   `json:"exit_code"`
	DurationMS   int64                 `json:"duration_ms"`
	Participants []ParticipantStatus   `json:"participants,omitempty"`
}

// ResetResult is returned by POST /reset.
type ResetResult struct {
	UID      string `json:"uid"`
	TraceID  string `json:"trace_id"`
	Error    string `json:"error,omitempty"`
	ExitCode int    `json:"exit_code"`
}

// LogsResult is returned by GET /logs.
type LogsResult struct {
	Sources []LogSource `json:"sources"`
}

// LogSource holds lines captured for one participant or capability.
type LogSource struct {
	Name  string   `json:"name"`
	Path  string   `json:"path"`
	Lines []string `json:"lines"`
}

// HistoryEntry records one successful action or step in a live session for promotion.
type HistoryEntry struct {
	Kind       string         `json:"kind"` // "action" or "step"
	Action     string         `json:"action,omitempty"`
	Params     map[string]any `json:"params,omitempty"`
	Sentence   string         `json:"sentence,omitempty"`
	DocString  string         `json:"doc_string,omitempty"`
	Assertions int            `json:"assertions"`
	Status     string         `json:"status"`
}

// HistoryResult is returned by GET /history.
type HistoryResult struct {
	Entries       []HistoryEntry `json:"entries"`
	VerifiedCount int            `json:"verified_count"`
	ObservedCount int            `json:"observed_count"`
}

func writeJSONAtomic(path string, v any, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readSessionState(outBase string) (*SessionState, error) {
	data, err := os.ReadFile(filepath.Join(outBase, sessionStateFile))
	if err != nil {
		return nil, err
	}
	var st SessionState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}
