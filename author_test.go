package contentstore

import (
	"context"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestWritesRecordTheirAuthor(t *testing.T) {
	checkWriteAuthors(t, newTagEngine(newFakeStore()))
}

func TestWritesRecordTheirAuthorInMongo(t *testing.T) {
	e, store := newMongoTreeEngine(t, WithTagIndexes())
	doc := checkWriteAuthors(t, e)

	// A targeted update without an author unsets the stored author rather than storing "".
	ctx := context.Background()
	if _, err := e.SetFieldValue(WithAuthor(ctx, "ann"), SetFieldValueInput{Match: ContentItemMatch{ID: doc.ID}, FieldID: "title", Locale: "de", Value: "v9"}); err != nil {
		t.Fatalf("set field: %v", err)
	}
	if _, err := e.SetFieldValue(ctx, SetFieldValueInput{Match: ContentItemMatch{ID: doc.ID}, FieldID: "title", Locale: "de", Value: "v10"}); err != nil {
		t.Fatalf("set field: %v", err)
	}
	var raw bson.M
	if err := store.coll.FindOne(ctx, bson.D{{Key: "_id", Value: doc.ID}}).Decode(&raw); err != nil {
		t.Fatalf("raw: %v", err)
	}
	if _, ok := raw["updatedBy"]; ok {
		t.Fatalf("an authorless write must unset updatedBy: %v", raw["updatedBy"])
	}
}

// checkWriteAuthors runs every kind of write against a tree document, each with another
// author, and checks the item, the listings and the archive name the last one. It returns
// the document, unarchived.
func checkWriteAuthors(t *testing.T, e *Engine) *ContentItem {
	t.Helper()
	ctx := context.Background()
	as := func(author string) context.Context { return WithAuthor(ctx, author) }
	must := func(step string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}
	wantAuthor := func(step, id, want string) {
		t.Helper()
		if got := getItem(t, e, id).UpdatedBy; got != want {
			t.Fatalf("after %s: updatedBy = %q, want %q", step, got, want)
		}
	}

	folder, err := e.SaveDraft(as("ann"), SaveDraftInput{Type: folderType, Name: "kb", Fields: titleFields("kb")})
	must("create folder", err)
	doc, err := e.SaveDraft(as("ann"), SaveDraftInput{Type: documentType, ParentID: folder.ID, Name: "page", Fields: titleFields("v1")})
	must("create document", err)
	wantAuthor("create", doc.ID, "ann")
	match := ContentItemMatch{ID: doc.ID}

	_, err = e.SetFieldValue(as("bob"), SetFieldValueInput{Match: match, FieldID: "title", Locale: "de", Value: "v2"})
	must("set field", err)
	wantAuthor("set field", doc.ID, "bob")

	_, err = e.UpdateTags(as("cid"), UpdateTagsInput{Match: match, Set: map[string]*float64{"go": nil}})
	must("update tags", err)
	wantAuthor("update tags", doc.ID, "cid")

	_, err = e.Publish(as("dan"), ContentItemMatch{ID: folder.ID})
	must("publish folder", err)
	_, err = e.Publish(as("dan"), match)
	must("publish", err)
	wantAuthor("publish", doc.ID, "dan")

	// The preview listing names who changed the item, also when it projects the fields; the
	// published view carries no author.
	for view, want := range map[SnapshotView]string{SnapshotViewPreview: "dan", SnapshotViewPublished: ""} {
		page, err := e.ListChildren(ctx, view, ListChildrenInput{ParentID: folder.ID, Fields: []FieldID{"title"}})
		must("list children", err)
		if len(page.Items) != 1 || page.Items[0].UpdatedBy != want {
			t.Fatalf("%s listing = %+v, want updatedBy %q", view, page.Items, want)
		}
	}

	res, err := e.MergeTags(as("eve"), MergeTagsInput{From: "go", To: "golang"})
	must("merge tags", err)
	if res.Merged != 1 {
		t.Fatalf("merge = %+v", res)
	}
	wantAuthor("merge tags", doc.ID, "eve")

	deleted, err := e.DeleteTag(as("fay"), DeleteTagInput{Tag: "golang"})
	must("delete tag", err)
	if deleted.Deleted != 1 {
		t.Fatalf("delete tag = %+v", deleted)
	}
	wantAuthor("delete tag", doc.ID, "fay")

	_, err = e.Move(as("gus"), MoveInput{Match: match, Name: "renamed"})
	must("move", err)
	wantAuthor("move", doc.ID, "gus")

	_, err = e.Unpublish(as("hal"), match)
	must("unpublish", err)
	wantAuthor("unpublish", doc.ID, "hal")

	// A write without an author leaves none, rather than crediting the previous one.
	_, err = e.SetFieldValue(ctx, SetFieldValueInput{Match: match, FieldID: "title", Locale: "de", Value: "v3"})
	must("set field without author", err)
	wantAuthor("set field without author", doc.ID, "")
	_, err = e.UpdateTags(as("ivy"), UpdateTagsInput{Match: match, Set: map[string]*float64{"go": nil}})
	must("update tags", err)
	_, err = e.UpdateTags(ctx, UpdateTagsInput{Match: match, Remove: []string{"go"}})
	must("update tags without author", err)
	wantAuthor("update tags without author", doc.ID, "")
	_, err = e.SaveDraft(as("jon"), SaveDraftInput{Match: match, Fields: titleFields("v4")})
	must("save draft", err)
	_, err = e.SaveDraft(ctx, SaveDraftInput{Match: match, Fields: titleFields("v5")})
	must("save draft without author", err)
	wantAuthor("save draft without author", doc.ID, "")

	_, err = e.Archive(as("kim"), match)
	must("archive", err)
	archive, err := e.GetArchivedSnapshot(ctx, ArchivedSnapshotInput{})
	must("archived snapshot", err)
	if len(archive.Items) != 1 || archive.Items[0].UpdatedBy != "kim" {
		t.Fatalf("archive = %+v, want updatedBy kim", archive.Items)
	}

	_, err = e.Unarchive(as("lea"), match)
	must("unarchive", err)
	wantAuthor("unarchive", doc.ID, "lea")
	return doc
}

func TestRestoreVersionRecordsItsAuthor(t *testing.T) {
	ctx := context.Background()
	e := newVersionEngine(newFakeVersionStore(), nil)
	item := mustSaveDraft(t, e, SaveDraftInput{Type: articleType, Fields: titleFields("v1")})
	match := ContentItemMatch{ID: item.ID}
	mustPublish(t, ctx, e, match)
	mustSaveDraft(t, e, SaveDraftInput{Match: match, Fields: titleFields("v2")})

	restored, err := e.RestoreVersion(WithAuthor(ctx, "ann"), RestoreVersionInput{Match: match, Revision: 1})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if restored.Item.UpdatedBy != "ann" {
		t.Fatalf("updatedBy = %q, want ann", restored.Item.UpdatedBy)
	}
}
