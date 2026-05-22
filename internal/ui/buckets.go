package ui

import (
	"github.com/brekol/g9s/internal/dao/buckets"
	"github.com/gdamore/tcell/v2"
)

// BucketsView is the tview page for Google Cloud Storage buckets.
//
// All lifecycle, rendering, and Filterable/ResourceView/TableListener glue is
// inherited from the embedded *ResourceTable. Adds:
//   - Enter opens a TableOverlay listing the objects at the bucket root
//     (folders are shown as synthetic entries; drilling into one stacks
//     another overlay scoped to that prefix).
type BucketsView struct {
	*ResourceTable

	app *App
	dao *buckets.Buckets
}

var (
	_ ResourceView = (*BucketsView)(nil)
	_ KeyHandler   = (*BucketsView)(nil)
	_ HintProvider = (*BucketsView)(nil)
)

// NewBucketsView creates a BucketsView for the given project.
func NewBucketsView(a *App, project string) *BucketsView {
	d := new(buckets.Buckets)
	return &BucketsView{
		ResourceTable: NewResourceView(a, project, "buckets", "Buckets", "buckets", d),
		app:           a,
		dao:           d,
	}
}

// Hints implements HintProvider.
func (v *BucketsView) Hints() []Hint {
	return []Hint{
		{Key: "Enter", Desc: "Objects"},
	}
}

// HandleKey implements KeyHandler. Enter drills into the selected bucket.
func (v *BucketsView) HandleKey(event *tcell.EventKey) bool {
	if event.Key() == tcell.KeyEnter {
		return v.openObjects()
	}
	return false
}

// openObjects pushes a TableOverlay listing the root of the selected bucket.
func (v *BucketsView) openObjects() bool {
	row := v.SelectedRow()
	if row == nil {
		return true
	}
	br, ok := row.(*buckets.BucketRow)
	if !ok || br.Name == "" {
		return true
	}
	pushObjectsOverlay(v.app, br.Name, "")
	return true
}
