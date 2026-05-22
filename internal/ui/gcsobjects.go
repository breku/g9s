package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/brekol/g9s/internal/dao"
	"github.com/brekol/g9s/internal/dao/gcsobjects"
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// Compile-time assertions: objectsOverlay must satisfy the same overlay
// contracts as the TableOverlay it embeds, plus Filterable so the global
// '/' cmdbar routes keystrokes here for server-side prefix narrowing.
var (
	_ Overlay      = (*objectsOverlay)(nil)
	_ Filterable   = (*objectsOverlay)(nil)
	_ HintProvider = (*objectsOverlay)(nil)
)

// objectsOverlay specialises TableOverlay for GCS object listings. It
// repurposes the '/' filter UX from client-side substring matching (the
// TableOverlay default) to server-side prefix narrowing: each keystroke
// mutates the DAO's Suffix field and (after a short debounce) restarts
// the model's polling loop, which re-issues Objects(...) with
// Prefix+Suffix. model.Table.Watch is re-entrant — it cancels the
// previous polling goroutine and any in-flight FetchPage with it — so
// the restart is safe.
//
// Why debounce: every keystroke would otherwise fire a real GCS list
// request that we'd then cancel on the very next keystroke. Cancellation
// is cheap on the client (closes the gRPC stream) but still costs server
// work and quota. A 150ms debounce collapses keystroke bursts into a
// single request per pause without feeling laggy. The user always sees
// the typed suffix in the title immediately; only the network fetch is
// debounced.
//
// This is preferable to client-side filtering for object listings because
// the page only contains 50 entries; substring matching across a 50-entry
// window is rarely what the user wants in a folder that might contain
// thousands of objects. Server-side prefix matches the GCS data model
// (object names are flat) and the gcloud CLI's mental model.
type objectsOverlay struct {
	*TableOverlay

	dao        *gcsobjects.GCSObjects
	baseTitle  string             // "gs://bucket/prefix" without the [prefix: ...] suffix
	parentCtx  context.Context    // captured in Start; used to restart Watch on suffix change
	prevCancel context.CancelFunc // cancels the current Watch (the one running in Start)

	// debounce coalesces a burst of '/' keystrokes into a single Watch
	// restart. SetFilter writes the latest suffix into dao.Suffix and
	// (re)arms the timer; when it fires, restartWatch issues one fresh
	// listing using whatever dao.Suffix is at that moment.
	debounceTimer *time.Timer
}

// objectsDebounce is the search-as-you-type delay applied to the '/'
// prefix narrowing. Short enough to feel snappy, long enough that a
// fast typist isn't generating one cancelled API call per character.
const objectsDebounce = 150 * time.Millisecond

// pushObjectsOverlay mounts a TableOverlay listing the objects at
// gs://<bucket>/<prefix>. Folders (synthetic prefix entries) are rendered
// alongside objects; pressing Enter on a folder stacks another overlay
// scoped to that nested prefix. Pressing Enter on an object opens a
// describe overlay showing the object's metadata. The page size for the
// listing is model.DefaultPageSize (50); PgDn loads the next page within
// the same folder. Pressing '/' enters server-side prefix narrowing mode:
// each keystroke re-fetches with Prefix+Suffix.
func pushObjectsOverlay(a *App, bucket, prefix string) {
	d := &gcsobjects.GCSObjects{
		Bucket: bucket,
		Prefix: prefix,
	}

	base := objectsOverlayTitle(bucket, prefix)

	rt := NewResourceViewWithMeta(
		a, "", "gcsobjects", base, "objects", d, 30*time.Second,
	)

	to := NewTableOverlay(a, base, rt)
	oo := &objectsOverlay{
		TableOverlay: to,
		dao:          d,
		baseTitle:    base,
	}

	// Enter can't be registered via TableOverlay.AddAction (it dispatches
	// runes, not key codes), so wrap the underlying table's input capture
	// directly. The overlay's existing capture (set by NewTableOverlay)
	// is preserved as `prev` and consulted for anything we don't handle.
	//
	// We also intercept Esc here so it clears the active server-side
	// suffix (if any) before falling through to the TableOverlay default
	// (which would close the overlay). Without this, Esc would dismiss
	// the overlay even when the user just meant "clear my narrowing".
	prev := rt.Table.GetInputCapture()
	rt.Table.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if event.Key() == tcell.KeyEnter {
			handleObjectEnter(a, rt.SelectedRow(), bucket, prefix)
			return nil
		}
		if event.Key() == tcell.KeyEscape && oo.dao.Suffix != "" {
			oo.SetFilter("")
			return nil
		}
		if prev != nil {
			return prev(event)
		}
		return event
	})

	a.PushOverlay(oo)
}

// Start captures the parent ctx so SetFilter can restart Watch on a fresh
// derived ctx when the user mutates the suffix. We bypass
// TableOverlay.Start so we can own the cancel func, but we also keep
// TableOverlay.cancel pointing at the current cancel so close() (driven
// by q/Esc on the base overlay) still tears the right ctx down.
func (oo *objectsOverlay) Start(parentCtx context.Context) {
	oo.parentCtx = parentCtx
	ctx, cancel := context.WithCancel(parentCtx)
	oo.prevCancel = cancel
	oo.TableOverlay.cancel = cancel
	defer cancel()
	if err := oo.ResourceTable.Watch(ctx); err != nil {
		return
	}
	<-ctx.Done()
}

// SetFilter implements Filterable. The supplied string is staged as the
// pending Suffix and the title is updated immediately so the user sees
// what they typed. The actual Watch restart (which issues a fresh GCS
// list with Prefix+Suffix) is debounced by objectsDebounce so a burst of
// keystrokes collapses into one API call.
//
// Called on the tview main goroutine by App.handleFilter on every '/'
// keystroke.
func (oo *objectsOverlay) SetFilter(s string) {
	// Title reflects what the user typed *now*, even though the fetch is
	// deferred — otherwise the suffix display would lag the keyboard.
	oo.dao.Suffix = s
	oo.updateTitle()

	if oo.parentCtx == nil {
		// Start hasn't run yet; nothing to refresh.
		return
	}

	// (Re)arm the debounce timer. time.AfterFunc runs the callback on a
	// goroutine of its own, so we hop back to the UI goroutine before
	// touching tview / our own state.
	if oo.debounceTimer != nil {
		oo.debounceTimer.Stop()
	}
	oo.debounceTimer = time.AfterFunc(objectsDebounce, func() {
		oo.app.runOnUI(func() {
			// Bail if the overlay was closed while the timer was pending.
			if oo.parentCtx == nil || oo.parentCtx.Err() != nil {
				return
			}
			oo.restartWatch()
		})
	})
}

// restartWatch cancels the current model.Table polling goroutine and
// starts a new one bound to a fresh ctx derived from parentCtx. Must run
// on the UI goroutine. model.Table.Watch is re-entrant, so any in-flight
// FetchPage on the old ctx is cancelled before the new query goes out.
func (oo *objectsOverlay) restartWatch() {
	if oo.prevCancel != nil {
		oo.prevCancel()
	}
	ctx, cancel := context.WithCancel(oo.parentCtx)
	oo.prevCancel = cancel
	// Keep the base TableOverlay's cancel pointing at the live ctx so
	// q/Esc (which call TableOverlay.close → to.cancel()) still terminate
	// the current Watch rather than a stale one.
	oo.TableOverlay.cancel = cancel
	// Fire-and-forget; Watch's listener callbacks repaint the table.
	go func() {
		_ = oo.ResourceTable.Watch(ctx)
		<-ctx.Done()
	}()
}

// Filter implements Filterable (used by TableOverlay's Esc handler to
// decide whether Esc should clear a filter or close the overlay; we route
// suffix-clear through our own Esc handler above so this just reports
// the current suffix for completeness).
func (oo *objectsOverlay) Filter() string { return oo.dao.Suffix }

// Hints overrides TableOverlay.Hints to describe the repurposed '/'
// binding. The generic y/c/q/Esc hints from the base still apply.
func (oo *objectsOverlay) Hints() []Hint {
	hints := oo.TableOverlay.Hints()
	hints = append(hints, Hint{Key: "/", Desc: "Prefix narrow"})
	return hints
}

// Primitive must be re-declared because Go's embedding doesn't make the
// outer type satisfy interfaces whose methods are inherited via two levels
// of promotion when we then add new methods of the same name. In practice
// this is a no-op delegation but keeps the Overlay assertion above honest.
func (oo *objectsOverlay) Primitive() tview.Primitive { return oo.TableOverlay.Primitive() }

// updateTitle refreshes the table border to reflect the active suffix.
func (oo *objectsOverlay) updateTitle() {
	title := oo.baseTitle
	if oo.dao.Suffix != "" {
		title = fmt.Sprintf("%s  [prefix: %s]", oo.baseTitle, oo.dao.Suffix)
	}
	oo.ResourceTable.SetTitle(fmt.Sprintf("[::b] %s ", title))
}

// handleObjectEnter routes Enter to a folder drill-down or object describe,
// based on the selected row type.
func handleObjectEnter(a *App, row dao.Row, bucket, parentPrefix string) {
	if row == nil {
		return
	}
	or, ok := row.(*gcsobjects.ObjectRow)
	if !ok {
		return
	}
	switch or.Kind {
	case gcsobjects.EntryFolder:
		// FullName already includes the trailing "/".
		pushObjectsOverlay(a, bucket, or.FullName)
	case gcsobjects.EntryObject:
		// Reuse the generic describe overlay so object metadata looks
		// like every other resource's YAML view. The DAO fetches fresh
		// attrs from the gs:// id.
		d := &gcsobjects.GCSObjects{Bucket: bucket, Prefix: parentPrefix}
		id := or.GetID()
		dv := NewDescribeView(a, fmt.Sprintf("Object – %s", or.Name), func(ctx context.Context) (string, error) {
			return d.DescribeYAML(ctx, id)
		})
		dv.EnableCopy("Copy YAML")
		a.PushOverlay(dv)
	}
}

// objectsOverlayTitle renders a short "gs://bucket/prefix" title; the root
// shows just "gs://bucket".
func objectsOverlayTitle(bucket, prefix string) string {
	if prefix == "" {
		return "gs://" + bucket
	}
	return "gs://" + bucket + "/" + strings.TrimSuffix(prefix, "/")
}
