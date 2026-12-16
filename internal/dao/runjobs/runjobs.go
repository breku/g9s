// Package runjobs provides the DAOs for Cloud Run v2 jobs and their
// executions. Jobs is a registered top-level resource; Executions is
// parameterised by its parent job (a drill-down resource like
// miginstances) and so is not in model.Registry.
package runjobs

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/run/apiv2/runpb"
	"github.com/brekol/g9s/internal/dao"
	"github.com/brekol/g9s/internal/dao/cloudrun"
	"github.com/brekol/g9s/internal/gcp"
	"github.com/rs/zerolog/log"
	"google.golang.org/api/iterator"
	locationpb "google.golang.org/genproto/googleapis/cloud/location"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Compile-time assertions.
var (
	_ dao.Accessor = (*Jobs)(nil)
	_ dao.Row      = (*JobRow)(nil)
	_ dao.Accessor = (*Executions)(nil)
	_ dao.Row      = (*ExecutionRow)(nil)
)

// Jobs is the DAO for Cloud Run v2 jobs.
type Jobs struct{}

// JobRow is the typed row for a Cloud Run job. Name/Location/Project are
// exposed so the UI can build executions drill-downs and log filters
// without re-parsing resource names.
type JobRow struct {
	id      string
	rowType dao.RowType
	columns []dao.Column

	Project  string
	Location string
	Name     string
}

// GetID implements dao.Row. Returns the fully-qualified job resource name.
func (r *JobRow) GetID() string { return r.id }

// GetType implements dao.Row.
func (r *JobRow) GetType() dao.RowType { return r.rowType }

// GetColumns implements dao.Row.
func (r *JobRow) GetColumns() []dao.Column { return r.columns }

// CopyColumnValue copies the short job name (gcloud-friendly).
func (r *JobRow) CopyColumnValue() (string, bool) {
	if r.Name == "" {
		return "", false
	}
	return r.Name, true
}

// Resource returns the stable identifier for this resource type.
func (j *Jobs) Resource() string { return "runjobs" }

// Header returns the column headers for the Cloud Run jobs table view.
func (j *Jobs) Header() []string {
	return []string{"NAME", "REGION", "STATUS", "LATEST EXECUTION", "LAST RUN", "CREATED"}
}

// FetchPage implements dao.Accessor. ListJobs rejects the "locations/-"
// wildcard parent (unlike ListServices), so jobs are fetched per region
// concurrently and merged in location order. Regions that reject the
// request (jobs not enabled there — observed as 403/404) are skipped;
// other failures fail the page. ponytail: one-shot fetch — jobs per
// project are few, so there is no cursor; pageToken/pageSize are ignored.
func (j *Jobs) FetchPage(ctx context.Context, project, pageToken string, pageSize int) (*dao.TableData, error) {
	client, err := gcp.RunJobsClient()
	if err != nil {
		return nil, fmt.Errorf("runjobs: client: %w", err)
	}
	locations, err := listRegions(ctx, project)
	if err != nil {
		return nil, err
	}

	results := make([][]*runpb.Job, len(locations))
	var wg sync.WaitGroup
	for i, loc := range locations {
		wg.Add(1)
		go func() {
			defer wg.Done()
			it := client.ListJobs(ctx, &runpb.ListJobsRequest{
				Parent: fmt.Sprintf("projects/%s/locations/%s", project, loc),
			})
			for {
				job, err := it.Next()
				if err == iterator.Done {
					return
				}
				if err != nil {
					if !regionUnavailable(err) {
						log.Error().Err(err).Str("region", loc).Msg("runjobs: list region")
					}
					return // skip the region; contributes no rows
				}
				results[i] = append(results[i], job)
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("runjobs: list: %w", err)
	}

	var rows []dao.Row
	for _, jobs := range results {
		for _, job := range jobs {
			rows = append(rows, rowFromJob(job))
		}
	}

	return &dao.TableData{
		Header: j.Header(),
		Rows:   rows,
	}, nil
}

// regionUnavailable reports whether err means "this project has no jobs
// here because the region doesn't serve them" — Cloud Run API not enabled
// in the region or the location not found.
func regionUnavailable(err error) bool {
	c := status.Code(err)
	return c == codes.PermissionDenied || c == codes.NotFound
}

// listRegions returns the sorted Cloud Run location IDs under the project.
func listRegions(ctx context.Context, project string) ([]string, error) {
	client, err := gcp.RunLocationsClient()
	if err != nil {
		return nil, fmt.Errorf("runjobs: locations client: %w", err)
	}
	var out []string
	it := client.ListLocations(ctx, &locationpb.ListLocationsRequest{Name: "projects/" + project})
	for {
		loc, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("runjobs: list locations: %w", err)
		}
		out = append(out, loc.GetLocationId())
	}
	slices.Sort(out)
	return out, nil
}

// rowFromJob converts a Cloud Run Job proto to a typed JobRow.
func rowFromJob(job *runpb.Job) *JobRow {
	name := dao.LastSegment(job.Name)
	location := segmentAfter(job.Name, "locations")
	project := segmentAfter(job.Name, "projects")

	status := cloudrun.ConditionState(job.TerminalCondition)

	latest := "—"
	lastRun := ""
	if ref := job.GetLatestCreatedExecution(); ref != nil {
		if n := dao.LastSegment(ref.GetName()); n != "" {
			latest = n
		}
		lastRun = dao.FormatTime(ref.GetCreateTime().AsTime())
	}

	rowType := dao.RowTypeNotActive
	if status == "Failed" {
		rowType = dao.RowTypeError
	}

	return &JobRow{
		id:       job.Name,
		rowType:  rowType,
		Project:  project,
		Location: location,
		Name:     name,
		columns: []dao.Column{
			{Text: name},
			{Text: location},
			{Text: status},
			{Text: latest},
			{Text: lastRun},
			{Text: dao.FormatTime(job.GetCreateTime().AsTime())},
		},
	}
}

// Executions is the DAO for the executions of a single Cloud Run job.
// Parameterised by the parent job's fully-qualified resource name.
type Executions struct {
	Job string // full resource name: projects/<p>/locations/<l>/jobs/<job>
}

// ExecutionRow is the typed row for one execution of a job. The name and
// parent fields are exposed so the UI can scope log queries to this
// execution without re-parsing resource names.
type ExecutionRow struct {
	id      string
	rowType dao.RowType
	columns []dao.Column

	Project  string
	Location string
	JobName  string
	Name     string // short execution name
}

// GetID implements dao.Row. Returns the fully-qualified execution name.
func (r *ExecutionRow) GetID() string { return r.id }

// GetType implements dao.Row.
func (r *ExecutionRow) GetType() dao.RowType { return r.rowType }

// GetColumns implements dao.Row.
func (r *ExecutionRow) GetColumns() []dao.Column { return r.columns }

// CopyColumnValue copies the short execution name (gcloud-friendly).
func (r *ExecutionRow) CopyColumnValue() (string, bool) {
	if r.Name == "" {
		return "", false
	}
	return r.Name, true
}

// Resource returns the stable identifier for this resource type.
func (e *Executions) Resource() string { return "runjobexecutions" }

// Header returns the column headers for the executions table view.
func (e *Executions) Header() []string {
	return []string{"NAME", "STARTED", "DURATION", "TASKS", "STATUS"}
}

// FetchPage implements dao.Accessor. The project arg from the model layer
// is ignored in favour of the parent job captured at construction time.
func (e *Executions) FetchPage(ctx context.Context, _, pageToken string, pageSize int) (*dao.TableData, error) {
	if pageSize <= 0 {
		pageSize = 50
	}
	client, err := gcp.RunExecutionsClient()
	if err != nil {
		return nil, fmt.Errorf("runjobs: executions client: %w", err)
	}

	req := &runpb.ListExecutionsRequest{
		Parent:    e.Job,
		PageSize:  int32(pageSize),
		PageToken: pageToken,
	}

	var rows []dao.Row
	it := client.ListExecutions(ctx, req)
	for i := 0; i < pageSize; i++ {
		exec, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("runjobs: list executions: %w", err)
		}
		rows = append(rows, rowFromExecution(exec))
	}

	return &dao.TableData{
		Header:        e.Header(),
		Rows:          rows,
		NextPageToken: it.PageInfo().Token,
	}, nil
}

// rowFromExecution converts a Cloud Run Execution proto to a typed row.
func rowFromExecution(exec *runpb.Execution) *ExecutionRow {
	name := dao.LastSegment(exec.Name)
	project := segmentAfter(exec.Name, "projects")
	location := segmentAfter(exec.Name, "locations")
	job := segmentAfter(exec.Name, "jobs")
	start := exec.GetStartTime().AsTime()
	completion := exec.GetCompletionTime().AsTime()

	// Duration runs start→completion, or start→now for live executions.
	duration := "—"
	if !start.IsZero() {
		end := completion
		if end.IsZero() {
			end = time.Now()
		}
		duration = end.Sub(start).Truncate(time.Second).String()
	}

	tasks := fmt.Sprintf("%d", exec.GetTaskCount())

	// Status: no completion time means still running; otherwise derive
	// Succeeded/Failed from the execution's conditions.
	status := "Succeeded"
	rowType := dao.RowTypeNotActive
	if completion.IsZero() {
		status = "Running"
		rowType = dao.RowTypeActive
	} else if executionFailed(exec) {
		status = "Failed"
		rowType = dao.RowTypeError
	}

	return &ExecutionRow{
		id:       exec.Name,
		rowType:  rowType,
		Project:  project,
		Location: location,
		JobName:  job,
		Name:     name,
		columns: []dao.Column{
			{Text: name},
			{Text: dao.FormatTime(start)},
			{Text: duration},
			{Text: tasks},
			{Text: status},
		},
	}
}

// executionFailed reports whether any of the execution's conditions
// report a failed state.
func executionFailed(exec *runpb.Execution) bool {
	return slices.ContainsFunc(exec.GetConditions(), func(c *runpb.Condition) bool {
		return c.GetState() == runpb.Condition_CONDITION_FAILED
	})
}

// segmentAfter returns the path element following marker in a
// fully-qualified resource name, or "" when absent.
// e.g. segmentAfter("projects/p/locations/l/jobs/j", "jobs") → "j".
func segmentAfter(name, marker string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		if p == marker && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}
