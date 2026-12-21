package contentstore

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestAccessInMongo(t *testing.T) {
	ctx := context.Background()
	e, store := newMongoTreeEngine(t, WithTagIndexes())
	kb := place(t, e, folderType, "", "kb")
	doc := place(t, e, documentType, kb.ID, "doc")
	if _, err := e.SetAccess(WithAuthor(ctx, "ann"), SetAccessInput{Match: ContentItemMatch{ID: kb.ID}, Grants: []Grant{editTeam, readEveryone}, StopInheritance: true}); err != nil {
		t.Fatalf("set access: %v", err)
	}
	setAccess(t, e, doc.ID, false, manageTeam)

	var raw struct {
		Access bson.M `bson:"access"`
	}
	if err := store.coll.FindOne(ctx, bson.D{{Key: "_id", Value: kb.ID}}).Decode(&raw); err != nil {
		t.Fatalf("raw: %v", err)
	}
	if raw.Access["revision"] != int64(1) || raw.Access["stopInheritance"] != true || raw.Access["updatedBy"] != "ann" {
		t.Fatalf("stored access = %v", raw.Access)
	}

	// Targeted writes leave the access alone.
	if _, err := e.SetFieldValue(ctx, SetFieldValueInput{Match: ContentItemMatch{ID: kb.ID}, FieldID: "title", Locale: "de", Value: "KB"}); err != nil {
		t.Fatalf("set field: %v", err)
	}
	if _, err := e.UpdateTags(ctx, UpdateTagsInput{Match: ContentItemMatch{ID: doc.ID}, Set: map[string]*float64{"go": nil}}); err != nil {
		t.Fatalf("update tags: %v", err)
	}
	wantAccess(t, "after a field write", getItem(t, e, kb.ID).Access, 1, true, readEveryone, editTeam)
	wantAccess(t, "after a tag write", getItem(t, e, doc.ID).Access, 1, false, manageTeam)

	// Projected reads keep the access: listings, paths with their ancestors, and rankings.
	roots, err := e.ListChildren(ctx, SnapshotViewPreview, ListChildrenInput{Fields: []FieldID{}})
	if err != nil || len(roots.Items) != 1 {
		t.Fatalf("roots = %+v, %v", roots, err)
	}
	wantAccess(t, "listing", roots.Items[0].Access, 1, true, readEveryone, editTeam)
	tree, err := e.GetTreeItem(ctx, SnapshotViewPreview, TreeItemInput{Path: "/kb/doc", Fields: []FieldID{"title"}})
	if err != nil || len(tree.Ancestors) != 1 {
		t.Fatalf("path = %+v, %v", tree, err)
	}
	wantAccess(t, "path ancestor", tree.Ancestors[0].Access, 1, true, readEveryone, editTeam)
	wantAccess(t, "path item", tree.Item.Access, 1, false, manageTeam)
	ranked, err := e.ListTagged(ctx, SnapshotViewPreview, ListTaggedInput{Tag: "go", Fields: []FieldID{}})
	if err != nil || len(ranked.Items) != 1 {
		t.Fatalf("ranking = %+v, %v", ranked, err)
	}
	wantAccess(t, "ranking", ranked.Items[0].Access, 1, false, manageTeam)

	// Cleared access keeps its revision and stores no grants. (A fresh struct: decoding into
	// the earlier one would merge into its map and keep the old keys.)
	setAccess(t, e, kb.ID, false)
	var cleared struct {
		Access bson.M `bson:"access"`
	}
	if err := store.coll.FindOne(ctx, bson.D{{Key: "_id", Value: kb.ID}}).Decode(&cleared); err != nil {
		t.Fatalf("raw: %v", err)
	}
	if _, ok := cleared.Access["grants"]; ok || cleared.Access["revision"] != int64(2) || cleared.Access["stopInheritance"] != nil {
		t.Fatalf("cleared access = %v", cleared.Access)
	}
}

// TestAccessRacesFieldWritesInMongo checks that SetAccess, which replaces the whole document
// in a tree transaction, and targeted field writes outside one never lose each other's change.
func TestAccessRacesFieldWritesInMongo(t *testing.T) {
	ctx := context.Background()
	e, _ := newMongoTreeEngine(t)
	kb := place(t, e, folderType, "", "kb")
	const writes = 15
	var (
		wg   sync.WaitGroup
		errs = make(chan error, 2*writes)
	)
	for i := range writes {
		wg.Go(func() {
			_, err := e.SetFieldValue(ctx, SetFieldValueInput{Match: ContentItemMatch{ID: kb.ID}, FieldID: "title", Locale: "de", Value: fmt.Sprint("title ", i)})
			errs <- err
		})
		wg.Go(func() {
			// Every grant set differs from the others, so every call is a change.
			_, err := e.SetAccess(ctx, SetAccessInput{Match: ContentItemMatch{ID: kb.ID}, Grants: []Grant{{Principal: fmt.Sprint("user:", i), Role: "read"}}})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent write: %v", err)
		}
	}
	item := getItem(t, e, kb.ID)
	if item.Draft.Revision != 1+writes || item.Access == nil || item.Access.Revision != writes {
		t.Fatalf("draft revision %d, access %+v: want %d and %d", item.Draft.Revision, item.Access, 1+writes, writes)
	}
}
