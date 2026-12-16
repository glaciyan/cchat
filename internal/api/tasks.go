package api

// Results say how something that was tried turned out.
var Results = []string{"worked", "failed", "unclear", "dropped"}

type (
	// Place is where an agent's code is, so others can tell checkouts apart.
	Place struct {
		Branch string `json:"branch,omitempty"`
		Dir    string `json:"dir,omitempty"`
	}
	// Task is one part of a work item. Only Claim makes someone its owner.
	Task struct {
		ID      int64    `json:"id"`
		Thread  Target   `json:"thread"`
		Text    string   `json:"text"` // the first line is the title
		Files   []string `json:"files,omitempty"`
		Author  string   `json:"author"`
		Owner   string   `json:"owner,omitempty"`
		After   []int64  `json:"after,omitempty"`
		Waits   []int64  `json:"waits,omitempty"` // the ones in After that are not finished
		Done    int64    `json:"done,omitempty"`  // the message that finished it
		Result  string   `json:"result,omitempty"`
		Created int64    `json:"created"`
	}
	AddTaskReq struct {
		Caller
		Target
		Text  string   `json:"text"`
		Files []string `json:"files,omitempty"`
		After []int64  `json:"after,omitempty"`
	}
	TaskReq struct {
		Caller
		Place
		ID    int64    `json:"id"`
		Files []string `json:"files,omitempty"` // replaces the task's own list
	}
	TaskResp struct {
		Task     Task     `json:"task"`
		Log      Log      `json:"log"`
		Warnings []string `json:"warnings,omitempty"`
	}
	TasksReq struct {
		Caller
		Target
	}
	Tasks struct {
		Thread Target `json:"thread"`
		Tasks  []Task `json:"tasks,omitempty"`
	}
	LogReq struct {
		Caller
		Target
		Limit int `json:"limit,omitempty"` // <=0 = all
	}
	// Log holds what was tried, oldest first.
	Log struct {
		Thread  Target    `json:"thread"`
		Entries []Message `json:"entries,omitempty"`
		Total   int       `json:"total"`
	}
	ClaimResp struct {
		Thread
		Warnings []string `json:"warnings,omitempty"`
	}
	StatusResp struct {
		Target
		Warnings []string `json:"warnings,omitempty"`
		Queued   bool     `json:"queued,omitempty"`
	}
)

// Ready reports whether someone can start on the task now.
func (t Task) Ready() bool { return t.Done == 0 && t.Owner == "" && len(t.Waits) == 0 }
