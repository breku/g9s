// Package gcsobjects provides the DAO for objects within a single Google
// Cloud Storage bucket, scoped to a single "folder" via a name prefix and
// a "/" delimiter. Unlike most DAOs, GCSObjects is parameterised by its
// parent bucket + prefix and so is not registered in model.Registry — it
// is constructed imperatively by the BucketsView drill-down handler.
//
// Folder semantics: GCS has no real folders, only object names. When
// listing with Query{Delimiter: "/", Prefix: "<prefix>"}, the API returns
// (a) object entries whose names start with the prefix and contain no
// further "/", and (b) synthetic "prefix" entries (ObjectAttrs.Prefix
// populated, all other fields empty) for each distinct sub-folder. We map
// both into the same row type so the UI can render them uniformly and
// drill into folders with Enter.
package gcsobjects

import (
	"context"
	"fmt"
	"strings"

	"cloud.google.com/go/storage"
	"github.com/brekol/g9s/internal/dao"
	"github.com/brekol/g9s/internal/gcp"
	"google.golang.org/api/iterator"
)

// Compile-time assertions.
var (
	_ dao.Accessor      = (*GCSObjects)(nil)
	_ dao.YAMLDescriber = (*GCSObjects)(nil)
	_ dao.Row           = (*ObjectRow)(nil)
)

// GCSObjects is the DAO for one "folder" inside a GCS bucket. Bucket is
// the bucket name; Prefix is the folder path (empty for the bucket root,
// otherwise always ending in "/").
//
// Suffix is an optional server-side narrowing applied on top of Prefix:
// the effective listing prefix is Prefix+Suffix. It lets the UI implement
// type-to-narrow within a folder without re-listing client-side (which
// would only filter the currently-loaded page). Mutating Suffix and then
// re-invoking model.Table.Watch causes the next FetchPage call to issue
// a narrower listing. Suffix never carries a trailing "/" — it is a name
// fragment, not a folder boundary.
type GCSObjects struct {
	Bucket string
	Prefix string
	Suffix string
}

// EntryKind distinguishes a real object from a synthetic folder.
type EntryKind int

const (
	// EntryObject is a real GCS object.
	EntryObject EntryKind = iota
	// EntryFolder is a synthetic "directory" entry returned because of
	// the "/" delimiter — drilling into it lists its contents.
	EntryFolder
)

// ObjectRow is the typed row for one entry in a GCS folder listing. For
// folder entries (Kind == EntryFolder), Name is the relative folder name
// (without trailing "/") and FullName is the absolute prefix including
// the trailing "/". For object entries, Name is the basename and FullName
// is the full object name within the bucket.
type ObjectRow struct {
	id      string
	rowType dao.RowType
	columns []dao.Column

	Bucket   string
	Prefix   string // parent folder prefix the row was listed under
	Name     string // display name (basename)
	FullName string // full object name, or full folder prefix (with trailing /)
	Kind     EntryKind
}

// GetID implements dao.Row. The ID is "gs://<bucket>/<full>" — unique
// across the listing and gcloud-shaped.
func (r *ObjectRow) GetID() string { return r.id }

// GetType implements dao.Row.
func (r *ObjectRow) GetType() dao.RowType { return r.rowType }

// GetColumns implements dao.Row.
func (r *ObjectRow) GetColumns() []dao.Column { return r.columns }

// CopyColumnValue copies the gs:// URL for objects and folders alike.
func (r *ObjectRow) CopyColumnValue() (string, bool) {
	if r.Bucket == "" || r.FullName == "" {
		return "", false
	}
	return "gs://" + r.Bucket + "/" + r.FullName, true
}

// Resource returns the stable identifier for this resource type.
func (g *GCSObjects) Resource() string { return "gcsobjects" }

// Header returns the column headers, mirroring `gcloud storage ls -l`.
func (g *GCSObjects) Header() []string {
	return []string{"NAME", "TYPE", "SIZE", "STORAGE CLASS", "UPDATED"}
}

// FetchPage implements dao.Accessor. The project arg is ignored — the
// bucket name supplied at construction is the only routing key the
// underlying API needs. An empty pageToken requests the first page.
func (g *GCSObjects) FetchPage(ctx context.Context, _, pageToken string, pageSize int) (*dao.TableData, error) {
	if pageSize <= 0 {
		pageSize = 50
	}
	if g.Bucket == "" {
		return nil, fmt.Errorf("gcsobjects: bucket name is empty")
	}
	client, err := gcp.StorageClient()
	if err != nil {
		return nil, fmt.Errorf("gcsobjects: client: %w", err)
	}

	it := client.Bucket(g.Bucket).Objects(ctx, &storage.Query{
		Prefix:    g.Prefix + g.Suffix,
		Delimiter: "/",
	})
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
			return nil, fmt.Errorf("gcsobjects: list: %w", err)
		}
		rows = append(rows, rowFromAttrs(g.Bucket, g.Prefix, attrs))
	}

	return &dao.TableData{
		Header:        g.Header(),
		Rows:          rows,
		NextPageToken: it.PageInfo().Token,
	}, nil
}

func rowFromAttrs(bucket, parentPrefix string, a *storage.ObjectAttrs) *ObjectRow {
	// Synthetic folder entry: only Prefix is populated.
	if a.Prefix != "" {
		full := a.Prefix // includes trailing "/"
		display := strings.TrimSuffix(strings.TrimPrefix(full, parentPrefix), "/")
		if display == "" {
			display = full
		}
		return &ObjectRow{
			id:       "gs://" + bucket + "/" + full,
			rowType:  dao.RowTypeNotActive,
			Bucket:   bucket,
			Prefix:   parentPrefix,
			Name:     display,
			FullName: full,
			Kind:     EntryFolder,
			columns: []dao.Column{
				{Text: display + "/"},
				{Text: "folder"},
				{Text: "—"},
				{Text: "—"},
				{Text: "—"},
			},
		}
	}

	display := strings.TrimPrefix(a.Name, parentPrefix)
	if display == "" {
		display = a.Name
	}
	storageClass := a.StorageClass
	if storageClass == "" {
		storageClass = "—"
	}
	return &ObjectRow{
		id:       "gs://" + bucket + "/" + a.Name,
		rowType:  dao.RowTypeActive,
		Bucket:   bucket,
		Prefix:   parentPrefix,
		Name:     display,
		FullName: a.Name,
		Kind:     EntryObject,
		columns: []dao.Column{
			{Text: display},
			{Text: "object"},
			{Text: humanBytes(a.Size)},
			{Text: storageClass},
			{Text: dao.FormatTime(a.Updated)},
		},
	}
}

// DescribeYAML implements dao.YAMLDescriber. id is the gs://-style ID set
// on ObjectRow. Folder entries have no per-row attributes to fetch — we
// return a short stub rather than calling the API.
func (g *GCSObjects) DescribeYAML(ctx context.Context, id string) (string, error) {
	bucket, name, ok := parseGSURL(id)
	if !ok {
		return "", fmt.Errorf("gcsobjects: invalid id %q", id)
	}
	if strings.HasSuffix(name, "/") {
		// Folder — no Attrs() call to make.
		view := map[string]any{
			"kind":   "folder",
			"bucket": bucket,
			"prefix": name,
		}
		return dao.ObjectToYAML(view)
	}

	client, err := gcp.StorageClient()
	if err != nil {
		return "", fmt.Errorf("gcsobjects: client: %w", err)
	}
	attrs, err := client.Bucket(bucket).Object(name).Attrs(ctx)
	if err != nil {
		return "", fmt.Errorf("gcsobjects: describe: %w", err)
	}

	view := map[string]any{
		"name":           attrs.Name,
		"bucket":         attrs.Bucket,
		"size":           attrs.Size,
		"contentType":    attrs.ContentType,
		"storageClass":   attrs.StorageClass,
		"created":        dao.FormatTime(attrs.Created),
		"updated":        dao.FormatTime(attrs.Updated),
		"generation":     attrs.Generation,
		"metageneration": attrs.Metageneration,
		"md5":            fmt.Sprintf("%x", attrs.MD5),
		"crc32c":         attrs.CRC32C,
		"etag":           attrs.Etag,
		"mediaLink":      attrs.MediaLink,
		"kmsKeyName":     attrs.KMSKeyName,
		"metadata":       attrs.Metadata,
	}
	if !attrs.Deleted.IsZero() {
		view["deleted"] = dao.FormatTime(attrs.Deleted)
	}
	return dao.ObjectToYAML(view)
}

// parseGSURL extracts (bucket, objectName) from "gs://bucket/path/to/obj".
// Returns ok=false on any malformed input.
func parseGSURL(id string) (bucket, name string, ok bool) {
	const prefix = "gs://"
	if !strings.HasPrefix(id, prefix) {
		return "", "", false
	}
	rest := id[len(prefix):]
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		// Just the bucket, no object — caller doesn't expect this.
		return rest, "", rest != ""
	}
	bucket = rest[:slash]
	name = rest[slash+1:]
	if bucket == "" || name == "" {
		return "", "", false
	}
	return bucket, name, true
}

// humanBytes formats a byte count with binary units (KiB/MiB/...). Returns
// "—" for negative sizes (shouldn't happen for real objects).
func humanBytes(n int64) string {
	if n < 0 {
		return "—"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	suffix := []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}[exp]
	return fmt.Sprintf("%.1f %s", float64(n)/float64(div), suffix)
}
