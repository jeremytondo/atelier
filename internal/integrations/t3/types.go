package t3

import "time"

// Runtime is the part of server-runtime.json Atelier reads.
type Runtime struct {
	PID            int       `json:"pid"`
	Origin         string    `json:"origin"`
	StartedAt      time.Time `json:"startedAt"`
	ServerVersion  string    `json:"serverVersion"`
	ServiceManaged bool      `json:"serviceManaged"`
}

// Environment is the part of /.well-known/t3/environment Atelier reads.
type Environment struct {
	EnvironmentID string `json:"environmentId"`
	Label         string `json:"label"`
	Platform      struct {
		OS   string `json:"os"`
		Arch string `json:"arch"`
	} `json:"platform"`
	ServerVersion string `json:"serverVersion"`
}

// The MCP tools Atelier calls. Both are read-only.
const (
	ToolProjectList = "t3_project_list"
	ToolThreadList  = "t3_thread_list"
)

// MaxPage is the most a list tool returns at once.
const MaxPage = 100

// ProjectListArgs are t3_project_list's arguments.
type ProjectListArgs struct {
	Cursor int `json:"cursor,omitempty"`
	Limit  int `json:"limit,omitempty"`
}

// ProjectList is t3_project_list's result: a page of projects.
type ProjectList struct {
	Projects   []Project `json:"projects"`
	NextCursor *int      `json:"nextCursor"`
}

// Project is the part of a T3 project Atelier reads.
type Project struct {
	ID            string     `json:"id"`
	Title         string     `json:"title"`
	WorkspaceRoot string     `json:"workspaceRoot"`
	ArchivedAt    *time.Time `json:"archivedAt"`
	DeletedAt     *time.Time `json:"deletedAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}

// ThreadListArgs are t3_thread_list's arguments: one project's threads, or
// every project's with AllProjects.
type ThreadListArgs struct {
	ProjectID   string   `json:"projectId,omitempty"`
	AllProjects bool     `json:"allProjects,omitempty"`
	Statuses    []string `json:"statuses,omitempty"`
	Cursor      int      `json:"cursor,omitempty"`
	Limit       int      `json:"limit,omitempty"`
}

// ThreadList is t3_thread_list's result: a page of threads, newest first,
// and how many match in all.
type ThreadList struct {
	Threads    []Thread `json:"threads"`
	NextCursor *int     `json:"nextCursor"`
	Total      int      `json:"total"`
}

// Thread is the part of a T3 thread Atelier reads: never its messages.
type Thread struct {
	ThreadID             string    `json:"threadId"`
	ProjectID            string    `json:"projectId"`
	Title                string    `json:"title"`
	Link                 string    `json:"link"`
	Status               string    `json:"status"`
	ProviderInstanceID   string    `json:"providerInstanceId"`
	Model                string    `json:"model"`
	Settled              bool      `json:"settled"`
	Snoozed              bool      `json:"snoozed"`
	ParentThreadID       *string   `json:"parentThreadId"`
	RelationshipToParent *string   `json:"relationshipToParent"`
	OpenPullRequestCount int       `json:"openPullRequestCount"`
	CreatedAt            time.Time `json:"createdAt"`
	UpdatedAt            time.Time `json:"updatedAt"`
}

// ActiveStatuses are the thread statuses of a thread at work, or waiting
// on the user or its children, as opposed to idle or ended.
var ActiveStatuses = []string{"preparing", "queued", "starting", "running", "waiting"}
