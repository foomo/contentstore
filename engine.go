package contentstore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"
)

// ContentStore is the generic, transport-neutral interface for interacting with
// content. *Engine implements it; a transport binding (e.g. gotsrpc M2M) wraps
// it and maps the returned *Error to its own error model.
type ContentStore interface {
	SaveDraft(ctx context.Context, input SaveDraftInput) (*ContentItem, error)
	SetFieldValue(ctx context.Context, input SetFieldValueInput) (*ContentItem, error)
	Publish(ctx context.Context, match ContentItemMatch) (*ContentItem, error)
	Unpublish(ctx context.Context, match ContentItemMatch) (*ContentItem, error)
	Archive(ctx context.Context, match ContentItemMatch) (*ContentItem, error)
	Unarchive(ctx context.Context, match ContentItemMatch) (*ContentItem, error)
	Delete(ctx context.Context, match ContentItemMatch) (bool, error)
	GetItem(ctx context.Context, match ContentItemMatch) (*ContentItem, error)
	GetSnapshot(ctx context.Context, view SnapshotView, input SnapshotInput) (*Snapshot, error)
	GetArchivedSnapshot(ctx context.Context, input ArchivedSnapshotInput) (*ArchivedSnapshot, error)
	GetSchemas(ctx context.Context) (*SchemasResult, error)
	ExportContent(ctx context.Context) (*ContentExport, error)
	ReplaceContent(ctx context.Context, export ContentExport) (*ReplaceContentResult, error)
}

// Engine is the content store's business logic over an injected Store, schema
// Registry, and LocaleConfig. It returns typed *Error values (never a transport
// error type).
type Engine struct {
	store   Store
	tree    TreeStore // the store's tree capabilities; nil when it has none
	tags    TagStore  // the store's tag capabilities; nil when it has none
	schemas *Registry
	locales LocaleConfig
	newID   func() string
	notify  Notifier
	role    DeploymentRole

	// schedules is the store's scheduled-action capabilities; nil when it has none or they
	// are disabled.
	schedules ScheduleStore
	// execute runs due scheduled actions in place of the built-in operations when set.
	execute ScheduleExecutor

	// versions is the store's version capabilities; nil when it has none or they are
	// disabled.
	versions VersionStore
}

var _ ContentStore = (*Engine)(nil)

// New builds an Engine from its dependencies.
func New(d Deps) *Engine {
	role := d.Role
	if role == "" {
		role = DeploymentRoleCanonical
	}
	tree, _ := d.Store.(TreeStore)
	tags, _ := d.Store.(TagStore)
	engine := &Engine{
		store:   d.Store,
		tree:    tree,
		tags:    tags,
		schemas: d.Schemas,
		locales: d.Locales,
		newID:   d.NewID,
		notify:  d.Notify,
		role:    role,
		execute: d.ScheduleExecutor,
	}
	if schedules, ok := d.Store.(ScheduleStore); ok && schedules.SchedulesEnabled() {
		engine.schedules = schedules
	}
	if versions, ok := d.Store.(VersionStore); ok && versions.VersionsEnabled() {
		engine.versions = versions
	}
	return engine
}

// SaveDraft creates or updates an item's draft snapshot. It does not publish. Items of a
// tree type are saved in a tree transaction (see saveTreeDraft).
func (e *Engine) SaveDraft(ctx context.Context, input SaveDraftInput) (*ContentItem, error) {
	// A SaveDraft replaces the draft's entire field set. Guard against an omitted
	// "fields" (nil) so a fields-less request cannot silently wipe an existing draft —
	// callers that intend to clear all fields must send an explicit empty object.
	if input.Fields == nil {
		return nil, badRequest("fields is required (send an explicit empty object {} to clear all fields)")
	}
	if input.ExpectedRevision != nil && *input.ExpectedRevision < 0 {
		return nil, badRequest("expectedRevision must not be negative")
	}
	if input.ParentID != "" || input.Name != "" || e.schemas.isTreeType(input.Type) {
		return e.saveTreeDraft(ctx, input)
	}

	item, created, err := e.resolveForSave(ctx, input)
	if err != nil {
		return nil, err
	}
	if e.onTree(item) {
		return e.saveTreeDraft(ctx, input)
	}
	if !created && input.ExpectedRevision == nil && e.tagged(item) {
		return e.saveTaggedDraft(ctx, input, item)
	}
	if err := e.saveDraft(ctx, item, input, input.ExpectedRevision); err != nil {
		return nil, err
	}
	e.emit(item, OpSaveDraft)
	return item, nil
}

// saveTaggedDraft is SaveDraft for an existing item that takes tags: the draft is replaced
// only if its revision is still the loaded one, retrying from a fresh load otherwise, so
// a concurrent targeted write (UpdateTags, SetFieldValue) is never overwritten.
func (e *Engine) saveTaggedDraft(ctx context.Context, input SaveDraftInput, loaded *ContentItem) (*ContentItem, error) {
	item, err := retryConflicts(func() (*ContentItem, bool, error) {
		item := loaded
		loaded = nil // later attempts reload
		if item == nil {
			var err error
			if item, _, err = e.resolveForSave(ctx, input); err != nil {
				return nil, false, err
			}
		}
		var expected *int64
		if item.Draft != nil {
			expected = new(item.Draft.Revision)
		}
		err := e.saveDraft(ctx, item, input, expected)
		if typed, ok := errors.AsType[*Error](err); ok && typed.Kind == KindConflict {
			return nil, true, nil
		}
		return item, false, err
	})
	if err != nil {
		return nil, err
	}
	e.emit(item, OpSaveDraft)
	return item, nil
}

// saveDraft validates input.Fields against the item's type and writes them as the item's
// new draft snapshot, expecting the given stored draft revision (nil: unconditionally).
func (e *Engine) saveDraft(ctx context.Context, item *ContentItem, input SaveDraftInput, expected *int64) error {
	if err := e.validateDraft(item.Type, input.Fields); err != nil {
		return err
	}
	if e.guardsDraftSize(item.Type) {
		if err := validateDraftSize(input.Fields); err != nil {
			return err
		}
	}

	now := time.Now().UTC()
	schema, _ := e.schemas.schemaFor(item.Type)

	revision := int64(1)
	createdAt := now
	var tags TagSet // SaveDraft replaces the fields; tags only change through UpdateTags and MergeTags
	if item.Draft != nil {
		revision = item.Draft.Revision + 1
		createdAt = item.Draft.CreatedAt
		tags = item.Draft.Tags
	}
	item.Draft = &ContentSnapshot{
		Revision:      revision,
		SchemaVersion: schema.Version,
		SchemaHash:    schema.Hash,
		Fields:        input.Fields,
		Tags:          tags,
		CreatedAt:     createdAt,
		UpdatedAt:     now,
	}
	if input.OwnerRef != nil {
		item.OwnerRef = input.OwnerRef
	}
	item.UpdatedAt = now
	item.UpdatedBy = authorFrom(ctx)

	if err := e.store.Upsert(ctx, item, expected); err != nil {
		if errors.Is(err, ErrConflict) {
			return conflict("draft revision conflict")
		}
		return internalErr(err, "save draft failed")
	}
	return nil
}

// SetFieldValue merges a single field/locale value into the item's draft, leaving other
// fields untouched. It creates the item when the match resolves to nothing and Type is
// given. A nil value clears that locale. This is the partial-write counterpart to
// SaveDraft (which replaces the whole field set) and backs per-field editing.
func (e *Engine) SetFieldValue(ctx context.Context, input SetFieldValueInput) (*ContentItem, error) {
	if input.FieldID == "" || input.Locale == "" {
		return nil, badRequest("fieldID and locale are required")
	}

	// Resolve the (immutable) content type and enforce the create/update guards. This read
	// is safe under concurrency — an item's type never changes — and the write below is a
	// targeted atomic merge, so simultaneous per-field writes do not clobber each other.
	contentType, existing, err := e.fieldWriteType(ctx, input)
	if err != nil {
		return nil, err
	}
	match := input.Match
	switch {
	case existing == nil && e.schemas.isTreeType(contentType):
		return nil, badRequest(fmt.Sprintf("items of tree type %q need a name: create them with SaveDraft", contentType))
	case existing != nil && e.onTree(existing):
		// Address a tree item by ID so the write can never upsert a replacement for an item
		// deleted concurrently: tree items are only created with a name, by SaveDraft.
		match = ContentItemMatch{ID: existing.ID}
	}
	if err := e.validateField(contentType, input.FieldID, input.Locale, input.Value); err != nil {
		return nil, err
	}
	if e.guardsDraftSize(contentType) {
		var draftFields ContentFields
		if existing != nil && existing.Draft != nil {
			draftFields = existing.Draft.Fields
		}
		if err := validateDraftSize(withFieldValue(draftFields, input.FieldID, input.Locale, input.Value)); err != nil {
			return nil, err
		}
	}

	schema, _ := e.schemas.schemaFor(contentType)
	item, err := e.store.SetField(ctx, FieldUpdate{
		Match:         match,
		Type:          contentType,
		OwnerRef:      input.OwnerRef,
		FieldID:       input.FieldID,
		Locale:        input.Locale,
		Value:         input.Value,
		SchemaVersion: schema.Version,
		SchemaHash:    schema.Hash,
		Now:           time.Now().UTC(),
		UpdatedBy:     authorFrom(ctx),
		NewID:         e.newID(),
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, notFound("item not found")
		}
		if errors.Is(err, ErrConflict) {
			return nil, conflict("key is taken by an item of another type")
		}
		return nil, internalErr(err, "set field value failed")
	}
	e.emit(item, OpSaveDraft)
	return item, nil
}

// fieldWriteType resolves the content type a SetFieldValue writes against, enforcing that
// an existing item's type is immutable and that a create carries a key + known type. It
// also returns the existing item (nil on create).
func (e *Engine) fieldWriteType(ctx context.Context, input SetFieldValueInput) (ContentType, *ContentItem, error) {
	existing, err := e.resolveExisting(ctx, input.Match)
	if err != nil {
		return "", nil, err
	}
	if existing != nil {
		if err := rejectArchived(existing); err != nil {
			return "", nil, err
		}
		if input.Type != "" && input.Type != existing.Type {
			return "", nil, badRequest("item type cannot change")
		}
		return existing.Type, existing, nil
	}
	if input.Match.Key == "" {
		return "", nil, badRequest("key is required to create a new item")
	}
	if input.Type == "" {
		return "", nil, badRequest("type is required to create a new item")
	}
	if _, ok := e.schemas.schemaFor(input.Type); !ok {
		return "", nil, badRequest(fmt.Sprintf("unknown content type %q", input.Type))
	}
	return input.Type, nil, nil
}

// Publish copies the current draft snapshot into the published snapshot. For a type with a
// VersionPolicy it records the published snapshot as a version (see ContentVersions), in
// the same transaction for tree items. For other items it records it right after; if that
// fails, the item is published (and emits OpPublish) but Publish returns the error, and
// publishing again records the version.
func (e *Engine) Publish(ctx context.Context, match ContentItemMatch) (*ContentItem, error) {
	var replaced *ContentSnapshot // the published snapshot the publish replaces
	item, _, err := e.writeThen(ctx, match, "publish failed", func(ctx context.Context, item *ContentItem) (bool, error) {
		if err := e.requireVersionsFor(item.Type); err != nil {
			return false, err
		}
		replaced = item.Published
		return e.publish(ctx, item)
	}, func(ctx context.Context, item *ContentItem) error {
		return e.recordVersions(ctx, item, replaced)
	})
	if item == nil {
		return nil, err
	}
	e.emit(item, OpPublish)
	if err != nil {
		return nil, err
	}
	return item, nil
}

func (e *Engine) publish(ctx context.Context, item *ContentItem) (bool, error) {
	if err := rejectArchived(item); err != nil {
		return false, err
	}
	if item.Draft == nil {
		return false, notAcceptable("nothing to publish: item has no draft")
	}
	if err := e.validatePublish(item.Type, item.Draft.Fields); err != nil {
		return false, err
	}
	// Concurrent SetFieldValue calls are checked against the draft each one read, so
	// together they can outgrow the guard; publishing would then exceed the document size.
	if e.guardsDraftSize(item.Type) {
		if err := validateDraftSize(item.Draft.Fields); err != nil {
			return false, err
		}
	}

	now := time.Now().UTC()
	published := *item.Draft // published revision equals the draft revision → Published state
	published.Tags = maps.Clone(item.Draft.Tags)
	published.UpdatedAt = now
	if item.Published != nil {
		published.CreatedAt = item.Published.CreatedAt
	} else {
		published.CreatedAt = now
	}
	item.Published = &published
	item.UpdatedAt = now
	item.UpdatedBy = authorFrom(ctx)
	return true, nil
}

// Unpublish drops the published snapshot, returning the item to Draft while keeping the
// working draft. Unlike Unarchive it leaves ArchivedAt untouched, so it is the plain
// "take it off the live site" counterpart to Publish. An item that is not published is
// left alone (and emits nothing) rather than rejected, so bulk callers can apply it to a
// mixed selection. Unpublishing a tree container hides its subtree from the published view.
func (e *Engine) Unpublish(ctx context.Context, match ContentItemMatch) (*ContentItem, error) {
	item, changed, err := e.write(ctx, match, "unpublish failed", e.unpublish)
	if err != nil {
		return nil, err
	}
	if changed {
		e.emit(item, OpUnpublish)
	}
	return item, nil
}

// unpublish drops the item's published snapshot, reporting whether there was one. The
// write replaces the whole document: a partial $set could not clear the omitempty
// published field (see Unarchive and archive_integration_test.go).
func (e *Engine) unpublish(ctx context.Context, item *ContentItem) (bool, error) {
	if err := rejectArchived(item); err != nil {
		return false, err
	}
	if item.Published == nil {
		return false, nil
	}
	item.Published = nil
	item.UpdatedAt = time.Now().UTC()
	item.UpdatedBy = authorFrom(ctx)
	return true, nil
}

// rejectArchived blocks the write operations an archived item must not accept. Archiving
// freezes an item: it may only be unarchived, deleted, or read (mirroring Contentful,
// where an archived entry cannot be edited or published). Without this an archived item
// could take draft writes and even a publish, whose snapshot Unarchive would then discard.
func rejectArchived(item *ContentItem) error {
	if item != nil && item.ArchivedAt != nil {
		return notAcceptable("item is archived: unarchive it first")
	}
	return nil
}

// Archive hides an item while keeping both snapshots. A tree item can only be archived
// once all its children are.
func (e *Engine) Archive(ctx context.Context, match ContentItemMatch) (*ContentItem, error) {
	item, _, err := e.write(ctx, match, "archive failed", func(ctx context.Context, item *ContentItem) (bool, error) {
		if e.onTree(item) {
			if err := e.rejectChildren(ctx, item, LifecycleLive, "archive its children first"); err != nil {
				return false, err
			}
		}
		now := time.Now().UTC()
		item.ArchivedAt = &now
		item.UpdatedAt = now
		item.UpdatedBy = authorFrom(ctx)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	e.emit(item, OpArchive)
	return item, nil
}

// Unarchive restores an archived item to Draft. It drops the published snapshot: a
// previously-published item is NOT re-published automatically (symmetric to Contentful,
// where archived entries are never published). The working draft is preserved, so no
// content is lost; re-publish to make it live again. A tree item can only be unarchived
// while its parent is not archived.
func (e *Engine) Unarchive(ctx context.Context, match ContentItemMatch) (*ContentItem, error) {
	item, _, err := e.write(ctx, match, "unarchive failed", func(ctx context.Context, item *ContentItem) (bool, error) {
		if e.onTree(item) {
			if err := e.rejectArchivedParent(ctx, item); err != nil {
				return false, err
			}
		}
		item.ArchivedAt = nil
		item.Published = nil
		item.UpdatedAt = time.Now().UTC()
		item.UpdatedBy = authorFrom(ctx)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	e.emit(item, OpUnarchive)
	return item, nil
}

// Delete hard-deletes an item, its scheduled actions and its versions. Deleting a missing
// item is idempotent (returns false). A tree item can only be deleted once it has no
// children, archived ones included.
func (e *Engine) Delete(ctx context.Context, match ContentItemMatch) (bool, error) {
	if match.ID == "" && match.Key == "" {
		return false, badRequest("delete requires a non-empty match (id or key)")
	}
	item, err := e.resolveOptional(ctx, match)
	if err != nil {
		return false, err
	}
	if item == nil {
		return false, nil
	}
	if e.onTree(item) {
		deleted, err := e.deleteTreeItem(ctx, match)
		if deleted {
			e.dropScheduledActions(ctx, item.ID)
			e.dropVersions(ctx, item.ID)
		}
		return deleted, err
	}
	if err := e.store.Delete(ctx, item.ID); err != nil {
		return false, internalErr(err, "delete failed")
	}
	e.dropScheduledActions(ctx, item.ID)
	e.dropVersions(ctx, item.ID)
	e.emit(item, OpDelete)
	return true, nil
}

// emit reports a content change to the injected Notifier (best-effort; nil = no-op).
// Types whose schema sets SuppressChangeEvents never notify.
func (e *Engine) emit(item *ContentItem, op string) {
	if e.notify == nil || item == nil {
		return
	}
	if s, ok := e.schemas.schemaFor(item.Type); ok && s.SuppressChangeEvents {
		return
	}
	e.notify(ContentChange{Type: item.Type, OwnerRef: item.OwnerRef, Op: op, ID: item.ID, Key: item.Key})
}

// GetItem returns a single item by match.
func (e *Engine) GetItem(ctx context.Context, match ContentItemMatch) (*ContentItem, error) {
	return e.loadByMatch(ctx, match)
}

// GetSnapshot returns the compact consumer snapshot selected by view. Published
// reads never expose working drafts; preview reads expose the latest draft and
// derived lifecycle state.
func (e *Engine) GetSnapshot(ctx context.Context, view SnapshotView, input SnapshotInput) (*Snapshot, error) {
	if err := input.Tags.validate(); err != nil {
		return nil, err
	}
	var (
		items []*ContentItem
		err   error
	)
	switch view {
	case SnapshotViewPublished:
		items, err = e.store.FindPublished(ctx, input.Types, input.OwnerRef)
	case SnapshotViewPreview:
		items, err = e.store.FindAll(ctx, input.Types, input.OwnerRef)
	default:
		return nil, badRequest(fmt.Sprintf("unsupported snapshot view %q", view))
	}
	if err != nil {
		return nil, internalErr(err, "snapshot read failed")
	}

	if view == SnapshotViewPublished {
		// Placed items are visible only while every ancestor is published too.
		if items, err = e.withPublishedAncestors(ctx, items); err != nil {
			return nil, internalErr(err, "snapshot read failed")
		}
	}

	snapshot := &Snapshot{CreatedAt: time.Now().UTC(), Items: make([]SnapshotItem, 0, len(items))}
	for _, item := range items {
		// Defensive skip: FindPublished only returns published items and a non-archived
		// item always has a draft.
		snapshotItem, ok := toSnapshotItem(view, item)
		if !ok {
			continue
		}
		// The revision covers the items before tag filtering, so an item that stops
		// matching the filter still changes it.
		if revision := snapshotItem.UpdatedAt.UnixNano(); revision > snapshot.Revision {
			snapshot.Revision = revision
		}
		if !input.Tags.matches(snapshotItem.Tags) {
			continue
		}
		snapshot.Items = append(snapshot.Items, snapshotItem)
	}
	return snapshot, nil
}

// toSnapshotItem returns item's representation in view, or false when it has none.
func toSnapshotItem(view SnapshotView, item *ContentItem) (SnapshotItem, bool) {
	out := SnapshotItem{
		ID:       item.ID,
		Key:      item.Key,
		Type:     item.Type,
		OwnerRef: item.OwnerRef,
		ParentID: item.ParentID,
		Name:     item.Name,
		Access:   item.Access,
	}
	switch view {
	case SnapshotViewPublished:
		if item.Published == nil {
			return SnapshotItem{}, false
		}
		out.Fields = item.Published.Fields
		out.Tags = item.Published.Tags
		out.State = StatePublished
		out.UpdatedAt = item.Published.UpdatedAt
	case SnapshotViewPreview:
		if item.Draft == nil {
			return SnapshotItem{}, false
		}
		out.Fields = item.Draft.Fields
		out.Tags = item.Draft.Tags
		out.State = item.State()
		out.UpdatedAt = item.UpdatedAt
		out.UpdatedBy = item.UpdatedBy
	default:
		return SnapshotItem{}, false
	}
	return out, true
}

// GetArchivedSnapshot returns all archived content, optionally narrowed by type — the
// counterpart to the consumer snapshot views, which both exclude archived items. It
// carries each item's working (draft) fields and ArchivedAt, for editorial views that
// restore or hard-delete archived content.
func (e *Engine) GetArchivedSnapshot(ctx context.Context, input ArchivedSnapshotInput) (*ArchivedSnapshot, error) {
	items, err := e.store.FindArchived(ctx, input.Types)
	if err != nil {
		return nil, internalErr(err, "archived snapshot read failed")
	}
	snapshot := &ArchivedSnapshot{CreatedAt: time.Now().UTC(), Items: make([]ArchivedContentItem, 0, len(items))}
	for _, item := range items {
		if item.Draft == nil || item.ArchivedAt == nil { // defensive; the store filters archived items
			continue
		}
		snapshot.Items = append(snapshot.Items, ArchivedContentItem{
			ID:         item.ID,
			Key:        item.Key,
			Type:       item.Type,
			OwnerRef:   item.OwnerRef,
			ParentID:   item.ParentID,
			Name:       item.Name,
			Access:     item.Access,
			Fields:     item.Draft.Fields,
			Tags:       item.Draft.Tags,
			ArchivedAt: *item.ArchivedAt,
			UpdatedAt:  item.UpdatedAt,
			UpdatedBy:  item.UpdatedBy,
		})
		// Revision is the newest item UpdatedAt so an unchanged snapshot is stable.
		if rev := item.UpdatedAt.UnixNano(); rev > snapshot.Revision {
			snapshot.Revision = rev
		}
	}
	return snapshot, nil
}

// GetSchemas exposes the registered content schemas for tooling and editors.
func (e *Engine) GetSchemas(_ context.Context) (*SchemasResult, error) {
	return &SchemasResult{Schemas: e.schemas.all()}, nil
}

// resolveForSave resolves the item to update, or builds a new one to create (reported by
// the created result).
func (e *Engine) resolveForSave(ctx context.Context, input SaveDraftInput) (*ContentItem, bool, error) {
	existing, err := e.resolveExisting(ctx, input.Match)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		if err := rejectArchived(existing); err != nil {
			return nil, false, err
		}
		if input.Type != "" && input.Type != existing.Type {
			return nil, false, badRequest("item type cannot change")
		}
		if existing.Key == "" && input.Match.Key != "" {
			existing.Key = input.Match.Key
		}
		return existing, false, nil
	}

	// Create.
	if input.Type == "" {
		return nil, false, badRequest("type is required to create a new item")
	}
	if _, ok := e.schemas.schemaFor(input.Type); !ok {
		return nil, false, badRequest(fmt.Sprintf("unknown content type %q", input.Type))
	}
	now := time.Now().UTC()
	return &ContentItem{
		ID:        e.newID(),
		Key:       input.Match.Key,
		Type:      input.Type,
		OwnerRef:  input.OwnerRef,
		CreatedAt: now,
		UpdatedAt: now,
	}, true, nil
}

// resolveExisting loads the item addressed by a match for an update. An ID that does not
// resolve is an error (update semantics); a Key that does not resolve returns nil (an
// upsert-by-key create). When both are given they must resolve to the same item.
func (e *Engine) resolveExisting(ctx context.Context, m ContentItemMatch) (*ContentItem, error) {
	var byID, byKey *ContentItem
	if m.ID != "" {
		it, err := e.store.GetByID(ctx, m.ID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, notFound(fmt.Sprintf("item %q not found", m.ID))
			}
			return nil, internalErr(err, "load by id failed")
		}
		byID = it
	}
	if m.Key != "" {
		it, err := e.store.GetByKey(ctx, m.Key)
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				return nil, internalErr(err, "load by key failed")
			}
		} else {
			byKey = it
		}
	}
	if byID != nil && byKey != nil && byID.ID != byKey.ID {
		return nil, badRequest("id and key resolve to different items")
	}
	if byID != nil {
		return byID, nil
	}
	return byKey, nil
}

// loadByMatch loads exactly one item; a non-empty match that does not resolve is a
// not-found error.
func (e *Engine) loadByMatch(ctx context.Context, m ContentItemMatch) (*ContentItem, error) {
	if m.ID == "" && m.Key == "" {
		return nil, badRequest("match requires id or key")
	}
	item, err := e.resolveOptional(ctx, m)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, notFound("item not found")
	}
	return item, nil
}

// resolveOptional loads the matched item, returning (nil, nil) when it does not exist.
// When both ID and Key are given and both exist, they must resolve to the same item.
func (e *Engine) resolveOptional(ctx context.Context, m ContentItemMatch) (*ContentItem, error) {
	var byID, byKey *ContentItem
	if m.ID != "" {
		it, err := e.store.GetByID(ctx, m.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, internalErr(err, "load by id failed")
		}
		byID = it
	}
	if m.Key != "" {
		it, err := e.store.GetByKey(ctx, m.Key)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, internalErr(err, "load by key failed")
		}
		byKey = it
	}
	if byID != nil && byKey != nil && byID.ID != byKey.ID {
		return nil, badRequest("id and key resolve to different items")
	}
	if byID != nil {
		return byID, nil
	}
	return byKey, nil
}
