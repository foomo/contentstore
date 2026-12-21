package contentstore

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

var (
	readEveryone = Grant{Principal: "everyone", Role: "read"}
	editTeam     = Grant{Principal: "group:team", Role: "edit"}
	manageTeam   = Grant{Principal: "group:team", Role: "manage"}
)

func setAccess(t *testing.T, e *Engine, id string, stop bool, grants ...Grant) *ContentItem {
	t.Helper()
	item, err := e.SetAccess(context.Background(), SetAccessInput{Match: ContentItemMatch{ID: id}, Grants: grants, StopInheritance: stop})
	if err != nil {
		t.Fatalf("set access of %q: %v", id, err)
	}
	return item
}

func wantAccess(t *testing.T, step string, got *Access, revision int64, stop bool, grants ...Grant) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: no access", step)
	}
	if got.Revision != revision || got.StopInheritance != stop || !slices.Equal(got.Grants, grants) {
		t.Fatalf("%s: access = %+v, want revision %d, stop %v, grants %v", step, got, revision, stop, grants)
	}
}

func TestSetAccess(t *testing.T) {
	ctx := context.Background()
	e := newTreeEngine(newFakeStore())
	kb := place(t, e, folderType, "", "kb")
	before := getItem(t, e, kb.ID)
	notifier := &recordingNotifier{}
	e.notify = notifier.record
	match := ContentItemMatch{ID: kb.ID}

	// Grants come back sorted by principal, then role; a principal may hold several roles.
	_, err := e.SetAccess(WithAuthor(ctx, "ann"), SetAccessInput{
		Match:            match,
		Grants:           []Grant{manageTeam, readEveryone, editTeam},
		ExpectedRevision: new(int64(0)),
	})
	if err != nil {
		t.Fatalf("set access: %v", err)
	}
	stored := getItem(t, e, kb.ID)
	wantAccess(t, "first set", stored.Access, 1, false, readEveryone, editTeam, manageTeam)
	if stored.Access.UpdatedBy != "ann" || stored.Access.UpdatedAt.IsZero() {
		t.Fatalf("access author and time = %q, %v", stored.Access.UpdatedBy, stored.Access.UpdatedAt)
	}
	// Access is structural: the item's draft, state and change record stay as they were.
	if stored.Draft.Revision != before.Draft.Revision || stored.State() != before.State() ||
		!stored.UpdatedAt.Equal(before.UpdatedAt) || stored.UpdatedBy != before.UpdatedBy {
		t.Fatalf("set access changed the item: %+v, before %+v", stored, before)
	}
	if want := []ContentChange{{Type: folderType, Op: OpSetAccess, ID: kb.ID}}; !slices.Equal(notifier.changes, want) {
		t.Fatalf("events = %+v, want %+v", notifier.changes, want)
	}

	// The same grants in another order change nothing and emit nothing.
	if _, err := e.SetAccess(WithAuthor(ctx, "bob"), SetAccessInput{Match: match, Grants: []Grant{editTeam, manageTeam, readEveryone}}); err != nil {
		t.Fatalf("unchanged access: %v", err)
	}
	stored = getItem(t, e, kb.ID)
	wantAccess(t, "unchanged", stored.Access, 1, false, readEveryone, editTeam, manageTeam)
	if stored.Access.UpdatedBy != "ann" || len(notifier.changes) != 1 {
		t.Fatalf("an unchanged access must not be written: %+v, %d events", stored.Access, len(notifier.changes))
	}

	// A stale expected revision conflicts, even for an otherwise unchanged access.
	for _, expected := range []int64{0, 2} {
		_, err = e.SetAccess(ctx, SetAccessInput{Match: match, Grants: []Grant{readEveryone, editTeam, manageTeam}, ExpectedRevision: new(expected)})
		wantKind(t, err, KindConflict)
	}

	// Stopping inheritance is a change of its own; a write without an author records none.
	item, err := e.SetAccess(ctx, SetAccessInput{Match: match, Grants: []Grant{editTeam}, StopInheritance: true, ExpectedRevision: new(int64(1))})
	if err != nil {
		t.Fatalf("stop inheritance: %v", err)
	}
	wantAccess(t, "stop", item.Access, 2, true, editTeam)
	if item.Access.UpdatedBy != "" {
		t.Fatalf("an authorless change must not keep the previous author: %q", item.Access.UpdatedBy)
	}

	// Clearing keeps counting revisions, so a later compare-and-swap can't mistake it for
	// an item that never had access.
	item = setAccess(t, e, kb.ID, false)
	wantAccess(t, "cleared", item.Access, 3, false)
	if len(notifier.changes) != 3 {
		t.Fatalf("events = %+v, want 3", notifier.changes)
	}
}

func TestSetAccessRejects(t *testing.T) {
	ctx := context.Background()
	e := newTreeEngine(newFakeStore())
	kb := place(t, e, folderType, "", "kb")
	old := place(t, e, folderType, kb.ID, "old")
	if _, err := e.Archive(ctx, ContentItemMatch{ID: old.ID}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	legacy, err := e.SaveDraft(ctx, SaveDraftInput{Type: testType, Fields: validFields()})
	if err != nil {
		t.Fatalf("legacy: %v", err)
	}
	tooMany := make([]Grant, maxGrants+1)
	for i := range tooMany {
		tooMany[i] = Grant{Principal: fmt.Sprintf("user:%d", i), Role: "read"}
	}

	tests := []struct {
		name  string
		input SetAccessInput
		kind  Kind
	}{
		{"no match", SetAccessInput{Grants: []Grant{readEveryone}}, KindBadRequest},
		{"missing item", SetAccessInput{Match: ContentItemMatch{ID: "nope"}}, KindNotFound},
		{"item outside the tree", SetAccessInput{Match: ContentItemMatch{ID: legacy.ID}}, KindBadRequest},
		{"archived item", SetAccessInput{Match: ContentItemMatch{ID: old.ID}}, KindNotAcceptable},
		{"empty principal", SetAccessInput{Grants: []Grant{{Role: "read"}}}, KindBadRequest},
		{"empty role", SetAccessInput{Grants: []Grant{{Principal: "everyone"}}}, KindBadRequest},
		{"principal too long", SetAccessInput{Grants: []Grant{{Principal: strings.Repeat("a", maxGrantPartLength+1), Role: "read"}}}, KindBadRequest},
		{"role too long", SetAccessInput{Grants: []Grant{{Principal: "everyone", Role: strings.Repeat("a", maxGrantPartLength+1)}}}, KindBadRequest},
		{"control character", SetAccessInput{Grants: []Grant{{Principal: "group:a\nb", Role: "read"}}}, KindBadRequest},
		{"invalid utf-8", SetAccessInput{Grants: []Grant{{Principal: "group:a\xffb", Role: "read"}}}, KindBadRequest},
		{"surrounding space", SetAccessInput{Grants: []Grant{{Principal: "group:a ", Role: "read"}}}, KindBadRequest},
		{"duplicate grant", SetAccessInput{Grants: []Grant{editTeam, readEveryone, editTeam}}, KindBadRequest},
		{"too many grants", SetAccessInput{Grants: tooMany}, KindBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.input.Match == (ContentItemMatch{}) && tt.name != "no match" {
				tt.input.Match = ContentItemMatch{ID: kb.ID}
			}
			_, err := e.SetAccess(ctx, tt.input)
			wantKind(t, err, tt.kind)
		})
	}
	if got := getItem(t, e, kb.ID); got.Access != nil {
		t.Fatalf("rejected writes stored access: %+v", got.Access)
	}
	longest := Grant{Principal: strings.Repeat("a", maxGrantPartLength), Role: "read"}
	wantAccess(t, "longest principal", setAccess(t, e, kb.ID, false, longest).Access, 1, false, longest)
	if _, err := e.SetAccess(ctx, SetAccessInput{Match: ContentItemMatch{ID: kb.ID}, Grants: tooMany[:maxGrants]}); err != nil {
		t.Fatalf("%d grants must be accepted: %v", maxGrants, err)
	}
}

func TestAccessIsReturnedByReads(t *testing.T) {
	ctx := context.Background()
	e, items := readTree(t)
	kbAccess := setAccess(t, e, items["kb"].ID, false, readEveryone).Access
	draftsAccess := setAccess(t, e, items["drafts"].ID, true, editTeam).Access

	// GetTreeItem names the access of the item and of each ancestor, by match and by path.
	for _, input := range []TreeItemInput{{Path: "/kb/drafts/d"}, {Match: ContentItemMatch{ID: items["d"].ID}, Fields: []FieldID{"title"}}} {
		got, err := e.GetTreeItem(ctx, SnapshotViewPreview, input)
		if err != nil {
			t.Fatalf("%+v: %v", input, err)
		}
		if got.Item.Access != nil || len(got.Ancestors) != 2 {
			t.Fatalf("%+v: got %+v", input, got)
		}
		wantAccess(t, "bundle ancestor", got.Ancestors[0].Access, 1, false, readEveryone)
		wantAccess(t, "folder ancestor", got.Ancestors[1].Access, 1, true, editTeam)
	}
	got, err := e.GetTreeItem(ctx, SnapshotViewPublished, TreeItemInput{Path: "/kb"})
	if err != nil {
		t.Fatalf("published bundle: %v", err)
	}
	wantAccess(t, "published bundle", got.Item.Access, 1, false, readEveryone)

	// Listings carry each child's access, also with a projection and in the published view.
	page, err := e.ListChildren(ctx, SnapshotViewPreview, ListChildrenInput{ParentID: items["kb"].ID, Fields: []FieldID{"title"}})
	if err != nil {
		t.Fatalf("list children: %v", err)
	}
	for _, item := range page.Items {
		if want := map[string]*Access{"drafts": draftsAccess}[item.Name]; (want == nil) != (item.Access == nil) {
			t.Fatalf("child %q access = %+v, want %+v", item.Name, item.Access, want)
		}
	}
	roots, err := e.ListChildren(ctx, SnapshotViewPublished, ListChildrenInput{Fields: []FieldID{}})
	if err != nil || len(roots.Items) != 2 || roots.Items[0].Name != "kb" {
		t.Fatalf("published roots = %+v, %v", roots, err)
	}
	wantAccess(t, "published listing", roots.Items[0].Access, kbAccess.Revision, false, kbAccess.Grants...)

	for _, view := range []SnapshotView{SnapshotViewPreview, SnapshotViewPublished} {
		snapshot, err := e.GetSnapshot(ctx, view, SnapshotInput{Types: []ContentType{folderType}})
		if err != nil {
			t.Fatalf("%s snapshot: %v", view, err)
		}
		i := slices.IndexFunc(snapshot.Items, func(item SnapshotItem) bool { return item.ID == items["kb"].ID })
		if i < 0 {
			t.Fatalf("%s snapshot lacks the bundle: %+v", view, snapshot.Items)
		}
		wantAccess(t, string(view)+" snapshot", snapshot.Items[i].Access, 1, false, readEveryone)
	}

	// The archive keeps an item's access for when it is restored.
	setAccess(t, e, items["b"].ID, false, editTeam)
	if _, err := e.Archive(ctx, ContentItemMatch{ID: items["b"].ID}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	archive, err := e.GetArchivedSnapshot(ctx, ArchivedSnapshotInput{})
	if err != nil {
		t.Fatalf("archived snapshot: %v", err)
	}
	i := slices.IndexFunc(archive.Items, func(item ArchivedContentItem) bool { return item.ID == items["b"].ID })
	if i < 0 {
		t.Fatalf("archive lacks the document: %+v", archive.Items)
	}
	wantAccess(t, "archived", archive.Items[i].Access, 1, false, editTeam)
}

func TestAccessSurvivesOtherWrites(t *testing.T) {
	ctx := context.Background()
	e := newTagEngine(newFakeStore())
	kb := place(t, e, folderType, "", "kb")
	other := place(t, e, folderType, "", "other")
	doc := place(t, e, documentType, kb.ID, "doc")
	setAccess(t, e, doc.ID, true, editTeam, readEveryone)
	match := ContentItemMatch{ID: doc.ID}
	must := func(step string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		wantAccess(t, step, getItem(t, e, doc.ID).Access, 1, true, readEveryone, editTeam)
	}

	_, err := e.SaveDraft(ctx, SaveDraftInput{Match: match, Fields: titleFields("v2")})
	must("save draft", err)
	_, err = e.SetFieldValue(ctx, SetFieldValueInput{Match: match, FieldID: "body", Locale: "de", Value: "# Body"})
	must("set field", err)
	_, err = e.UpdateTags(ctx, UpdateTagsInput{Match: match, Set: map[string]*float64{"go": nil}})
	must("update tags", err)
	_, err = e.Publish(ctx, ContentItemMatch{ID: kb.ID})
	must("publish folder", err)
	_, err = e.Publish(ctx, match)
	must("publish", err)
	_, err = e.MergeTags(ctx, MergeTagsInput{From: "go", To: "golang"})
	must("merge tags", err)
	_, err = e.DeleteTag(ctx, DeleteTagInput{Tag: "golang"})
	must("delete tag", err)
	_, err = e.Move(ctx, MoveInput{Match: match, ParentID: new(other.ID), Name: "moved"})
	must("move", err)
	_, err = e.Unpublish(ctx, match)
	must("unpublish", err)
	_, err = e.Archive(ctx, match)
	must("archive", err)
	_, err = e.Unarchive(ctx, match)
	must("unarchive", err)
}

func TestExportAndReplaceKeepAccess(t *testing.T) {
	ctx := context.Background()
	source := newFakeStore()
	e := newTreeEngine(source)
	kb := place(t, e, folderType, "", "kb")
	setAccess(t, e, kb.ID, true, editTeam, readEveryone)

	export, err := e.ExportContent(ctx)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	destination := newFakeStore()
	if _, err := New(Deps{Store: destination, Role: DeploymentRoleSandbox}).ReplaceContent(ctx, *export); err != nil {
		t.Fatalf("replace: %v", err)
	}
	wantAccess(t, "replaced", destination.items[kb.ID].Access, 1, true, readEveryone, editTeam)
}

func TestReplaceContentValidatesAccess(t *testing.T) {
	t.Parallel()
	withAccess := func(item *ContentItem, revision int64, grants ...Grant) *ContentItem {
		item.Access = &Access{Grants: grants, Revision: revision}
		return item
	}
	legacy := &ContentItem{ID: "legacy", Type: testType, Draft: &ContentSnapshot{Revision: 1, Fields: ContentFields{}}}
	tests := []struct {
		name    string
		item    *ContentItem
		wantErr bool
	}{
		{"valid", withAccess(placedTransferItem("root", "", "kb", false), 2, readEveryone, editTeam), false},
		{"cleared access", withAccess(placedTransferItem("root", "", "kb", false), 3), false},
		{"outside the tree", withAccess(legacy, 1, readEveryone), true},
		{"no revision", withAccess(placedTransferItem("root", "", "kb", false), 0, readEveryone), true},
		{"invalid grant", withAccess(placedTransferItem("root", "", "kb", false), 1, Grant{Principal: "everyone"}), true},
		{"unsorted grants", withAccess(placedTransferItem("root", "", "kb", false), 1, editTeam, readEveryone), true},
		{"duplicate grants", withAccess(placedTransferItem("root", "", "kb", false), 1, readEveryone, readEveryone), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			export, err := newContentExport([]*ContentItem{tt.item})
			if err != nil {
				t.Fatalf("export must not validate access: %v", err)
			}
			store := newFakeStore()
			_, err = New(Deps{Store: store, Role: DeploymentRoleSandbox}).ReplaceContent(context.Background(), *export)
			if tt.wantErr {
				wantKind(t, err, KindBadRequest)
				if len(store.items) != 0 {
					t.Fatalf("data changed after rejected replacement: %#v", store.items)
				}
			} else if err != nil {
				t.Fatalf("ReplaceContent: %v", err)
			}
		})
	}
}
