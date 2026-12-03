package rex

import "time"

// The control API's methods Atelier calls. Block methods go through
// block.method, with the method's short name.
const (
	MethodServerStatus  = "server.status"
	MethodServerVersion = "server.version"
	MethodSessionList   = "session.list"
	MethodSessionView   = "session.view"
	MethodBlockMethod   = "block.method"
	MethodFocusBlock    = "session.focus_block"
	MethodFocusWindow   = "session.focus_window"

	// TerminalCreator makes terminal blocks, whose methods include
	// program_status, pwd and title.
	TerminalCreator = "com.superlogical.terminal"
	// The terminal block methods Atelier reads.
	BlockProgramStatus = "program_status"
	BlockPwd           = "pwd"
	BlockTitle         = "title"
)

// Version is server.version's result.
type Version struct {
	RexVersion  string `json:"rex_version"`
	Platform    string `json:"platform"`
	APIRevision int    `json:"api_revision"`
}

// ServerStatus is the part of server.status's result Atelier reads.
type ServerStatus struct {
	PID       int       `json:"pid"`
	HostID    string    `json:"host_id"`
	StartedAt time.Time `json:"started_at"`
}

// SessionList is session.list's result.
type SessionList struct {
	Sessions []struct {
		SessionID string `json:"session_id"`
	} `json:"sessions"`
}

// SessionArgs are the args of a method that acts on one session.
type SessionArgs struct {
	SessionID string `json:"session_id"`
}

// View is the part of session.view's result Atelier reads: the session's
// windows and the blocks in each.
type View struct {
	SessionID      string `json:"session_id"`
	Label          string `json:"label"`
	ActiveWindowID string `json:"active_window_id"`
	Windows        []struct {
		WindowID       string `json:"window_id"`
		Label          string `json:"label"`
		FocusedBlockID string `json:"focused_block_id"`
		Layers         []struct {
			Kind   string  `json:"kind"`
			Blocks []Block `json:"blocks"`
		} `json:"layers"`
	} `json:"windows"`
}

// Block is a block in a session's view.
type Block struct {
	BlockID     string `json:"block_id"`
	Label       string `json:"label"`
	CreatorName string `json:"creator_name"`
	HostID      string `json:"host_id"`
}

// BlockMethodArgs are block.method's args.
type BlockMethodArgs struct {
	SessionID string `json:"session_id"`
	BlockID   string `json:"block_id"`
	Method    string `json:"method"`
}

// ProgramStatus is a terminal's program_status: what programs in it
// reported with OSC 7501.
type ProgramStatus struct {
	Records []StatusRecord `json:"records"`
}

// StatusRecord is one OSC 7501 record.
type StatusRecord struct {
	ID           string    `json:"id"`
	State        string    `json:"state"`
	Kind         string    `json:"kind"`
	Progress     *int      `json:"progress"`
	App          string    `json:"app"`
	EffectiveApp string    `json:"effective_app"`
	Title        string    `json:"title"`
	Msg          string    `json:"msg"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Pwd is a terminal's pwd: a file:// URL, a plain path, or "" when none
// was reported.
type Pwd struct {
	Pwd string `json:"pwd"`
}

// Title is a terminal's title.
type Title struct {
	Title string `json:"title"`
}

// FocusBlockArgs are session.focus_block's args.
type FocusBlockArgs struct {
	SessionID string `json:"session_id"`
	BlockID   string `json:"block_id"`
}

// FocusWindowArgs are session.focus_window's args.
type FocusWindowArgs struct {
	SessionID string `json:"session_id"`
	WindowID  string `json:"window_id"`
}
