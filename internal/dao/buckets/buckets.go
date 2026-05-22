// Package buckets provides the DAO for Google Cloud Storage buckets.
package buckets

import (
	"context"
	"fmt"
	"sort"

	"cloud.google.com/go/storage"
	"github.com/brekol/g9s/internal/dao"
	"github.com/brekol/g9s/internal/gcp"
	"google.golang.org/api/iterator"
)

// Compile-time assertions.
var (
	_ dao.Accessor      = (*Buckets)(nil)
	_ dao.YAMLDescriber = (*Buckets)(nil)
	_ dao.Row           = (*BucketRow)(nil)
)

// Buckets is the DAO for GCS buckets in a project.
type Buckets struct{}

// BucketRow is the typed row for a GCS bucket. Name is the bucket name
// (same as GetID, since bucket names are globally unique and gs://-able).
type BucketRow struct {
	id      string
	rowType dao.RowType
	columns []dao.Column
	Name    string
}

// GetID implements dao.Row. Returns the bucket name (globally unique).
func (r *BucketRow) GetID() string { return r.id }

// GetType implements dao.Row.
func (r *BucketRow) GetType() dao.RowType { return r.rowType }

// GetColumns implements dao.Row.
func (r *BucketRow) GetColumns() []dao.Column { return r.columns }

// CopyColumnValue copies the bucket as a gs:// URL (gcloud-friendly).
func (r *BucketRow) CopyColumnValue() (string, bool) {
	if r.Name == "" {
		return "", false
	}
	return "gs://" + r.Name, true
}

// Resource returns the stable identifier for this resource type.
func (b *Buckets) Resource() string { return "buckets" }

// Header returns the column headers for the Buckets table view.
func (b *Buckets) Header() []string {
	return []string{"NAME", "LOCATION", "STORAGE CLASS", "VERSIONING", "CREATED"}
}

// FetchPage implements dao.Accessor. An empty pageToken requests the first
// page of buckets in the project.
func (b *Buckets) FetchPage(ctx context.Context, project, pageToken string, pageSize int) (*dao.TableData, error) {
	if pageSize <= 0 {
		pageSize = 50
	}
	client, err := gcp.StorageClient()
	if err != nil {
		return nil, fmt.Errorf("buckets: client: %w", err)
	}

	it := client.Buckets(ctx, project)
	// Align iterator paging with the requested page size so PageInfo().Token
	// returned after we stop iterating points at "next page" rather than
	// somewhere mid-internal-batch.
	it.PageInfo().MaxSize = pageSize
	if pageToken != "" {
		it.PageInfo().Token = pageToken
	}

	var rows []dao.Row
	for i := 0; i < pageSize; i++ {
		attrs, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("buckets: list: %w", err)
		}
		rows = append(rows, rowFromBucket(attrs))
	}

	return &dao.TableData{
		Header:        b.Header(),
		Rows:          rows,
		NextPageToken: it.PageInfo().Token,
	}, nil
}

func rowFromBucket(b *storage.BucketAttrs) *BucketRow {
	location := b.Location
	if location == "" {
		location = "—"
	}
	storageClass := b.StorageClass
	if storageClass == "" {
		storageClass = "—"
	}
	versioning := "Off"
	if b.VersioningEnabled {
		versioning = "On"
	}

	return &BucketRow{
		id:      b.Name,
		rowType: dao.RowTypeActive,
		Name:    b.Name,
		columns: []dao.Column{
			{Text: b.Name},
			{Text: location},
			{Text: storageClass},
			{Text: versioning},
			{Text: dao.FormatTime(b.Created)},
		},
	}
}

// DescribeYAML implements dao.YAMLDescriber. id is the bucket name. Returns
// the bucket attributes rendered as YAML, equivalent (roughly) to
// `gcloud storage buckets describe gs://<name> --format=yaml`.
//
// BucketAttrs is a plain Go struct (no proto), so ObjectToYAML produces
// camelCase field names matching the public Go field names rather than the
// canonical proto JSON. That's acceptable here — there's no edit path that
// needs to round-trip the YAML back into the proto, and human-readable
// output is the goal.
func (b *Buckets) DescribeYAML(ctx context.Context, id string) (string, error) {
	client, err := gcp.StorageClient()
	if err != nil {
		return "", fmt.Errorf("buckets: client: %w", err)
	}
	attrs, err := client.Bucket(id).Attrs(ctx)
	if err != nil {
		return "", fmt.Errorf("buckets: describe: %w", err)
	}

	// Build a stable, human-friendly view rather than dumping every field
	// of storage.BucketAttrs (some are noisy / always-empty for reads).
	view := map[string]any{
		"name":                     attrs.Name,
		"location":                 attrs.Location,
		"locationType":             attrs.LocationType,
		"storageClass":             attrs.StorageClass,
		"created":                  dao.FormatTime(attrs.Created),
		"updated":                  dao.FormatTime(attrs.Updated),
		"versioningEnabled":        attrs.VersioningEnabled,
		"requesterPays":            attrs.RequesterPays,
		"defaultEventBasedHold":    attrs.DefaultEventBasedHold,
		"uniformBucketLevelAccess": attrs.UniformBucketLevelAccess.Enabled,
		"publicAccessPrevention":   attrs.PublicAccessPrevention.String(),
		"rpo":                      attrs.RPO.String(),
		"metageneration":           attrs.MetaGeneration,
		"labels":                   sortedLabels(attrs.Labels),
	}
	if attrs.Encryption != nil {
		view["encryptionKmsKeyName"] = attrs.Encryption.DefaultKMSKeyName
	}
	if attrs.RetentionPolicy != nil {
		view["retentionPolicy"] = map[string]any{
			"retentionPeriod": attrs.RetentionPolicy.RetentionPeriod.String(),
			"effectiveTime":   dao.FormatTime(attrs.RetentionPolicy.EffectiveTime),
			"isLocked":        attrs.RetentionPolicy.IsLocked,
		}
	}
	if len(attrs.CORS) > 0 {
		view["cors"] = attrs.CORS
	}
	if attrs.Lifecycle.Rules != nil {
		view["lifecycle"] = attrs.Lifecycle
	}

	out, err := dao.ObjectToYAML(view)
	if err != nil {
		return "", fmt.Errorf("buckets: %w", err)
	}
	return out, nil
}

// sortedLabels returns a key-sorted copy of labels so YAML output is
// reproducible across calls. Returns nil when input is empty so the field
// is omitted by YAML's omitempty-equivalent (any nil map).
func sortedLabels(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(in))
	for _, k := range keys {
		out[k] = in[k]
	}
	return out
}
