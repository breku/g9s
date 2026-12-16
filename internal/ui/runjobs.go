package ui

import (
	"fmt"
	"time"

	"github.com/brekol/g9s/internal/dao"
	"github.com/brekol/g9s/internal/dao/runjobs"
	"github.com/gdamore/tcell/v2"
)

// RunJobsView is the tview page for Cloud Run jobs.
//
// Lifecycle, rendering, and Filterable/ResourceView/TableListener glue is
// inherited from the embedded *ResourceTable. Adds:
//   - 'e' opens a TableOverlay drilling into the job's executions, from
//     which 'l' opens a log overlay scoped to the selected execution.
//   - 'l' opens a log overlay for all executions of the selected job.
type RunJobsView struct {
	*ResourceTable

	app *App
}

// Ensure interfaces are satisfied at compile time.
var (
	_ ResourceView = (*RunJobsView)(nil)
	_ KeyHandler   = (*RunJobsView)(nil)
	_ HintProvider = (*RunJobsView)(nil)
)

// NewRunJobsView creates a RunJobsView for the given project.
func NewRunJobsView(a *App, project string) *RunJobsView {
	return &RunJobsView{
		ResourceTable: NewResourceView(a, project, "runjobs", "Cloud Run Jobs", "Cloud Run jobs", new(runjobs.Jobs)),
		app:           a,
	}
}

// Hints implements HintProvider. Only resource-specific bindings; generic
// y/c are advertised by the global dispatcher.
func (v *RunJobsView) Hints() []Hint {
	return []Hint{
		{Key: "e", Desc: "Executions"},
		{Key: "l", Desc: "Logs"},
	}
}

// HandleKey implements KeyHandler.
func (v *RunJobsView) HandleKey(event *tcell.EventKey) bool {
	switch event.Rune() {
	case 'e':
		return v.openExecutions()
	case 'l':
		return v.openLogs()
	}
	return false
}

// openExecutions pushes a TableOverlay listing the executions of the
// selected job. The overlay registers an 'l' RowAction that opens a log
// overlay scoped to the selected execution, stacking on top.
func (v *RunJobsView) openExecutions() bool {
	row := v.SelectedRow()
	if row == nil {
		return true
	}
	jr, ok := row.(*runjobs.JobRow)
	if !ok || jr.Name == "" {
		return true
	}

	title := fmt.Sprintf("Executions – %s (%s)", jr.Name, jr.Location)

	// Inline-meta resource view: not in model.Registry because the DAO is
	// parameterised by the parent job. Short refresh (5s) since the user
	// is actively watching runs of one job.
	rt := NewResourceViewWithMeta(
		v.app, jr.Project, "runjobexecutions",
		title, "executions",
		&runjobs.Executions{Job: jr.GetID()},
		5*time.Second,
	)

	to := NewTableOverlay(v.app, title, rt)
	to.AddAction('l', "Logs", func(a *App, r dao.Row) {
		er, ok := r.(*runjobs.ExecutionRow)
		if !ok {
			return
		}
		openJobLogs(a, er.Project, er.JobName, er.Location, er.Name)
	})

	v.app.PushOverlay(to)
	return true
}

// openLogs pushes a log overlay streaming all Cloud Run job logs for the
// selected job (every execution of it).
func (v *RunJobsView) openLogs() bool {
	row := v.SelectedRow()
	if row == nil {
		return true
	}
	jr, ok := row.(*runjobs.JobRow)
	if !ok || jr.Name == "" {
		return true
	}
	openJobLogs(v.app, jr.Project, jr.Name, jr.Location, "")
	return true
}

// openJobLogs pushes a LogView overlay for a Cloud Run job. Pass an empty
// execution to stream all executions of the job, or an execution name to
// scope to a single execution via the run.googleapis.com/execution_name
// label.
func openJobLogs(a *App, project, job, location, execution string) {
	filter := fmt.Sprintf(
		`resource.type="cloud_run_job" AND resource.labels.job_name="%s" AND resource.labels.location="%s"`,
		job, location)
	title := job
	if execution != "" {
		filter += fmt.Sprintf(` AND labels."run.googleapis.com/execution_name"="%s"`, execution)
		title = execution
	}
	cfg := LogViewConfig{
		Title:     fmt.Sprintf("Logs – %s", title),
		Streaming: true,
		Project:   project,
		LogFilter: filter,
		// 24h window mirroring gcloud default; desc fetch makes it fast.
		LogSince:    time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339),
		LogPageSize: 200,
	}
	a.PushOverlay(NewLogViewFromConfig(a, cfg))
}
