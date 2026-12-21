package contentstore

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ContentAccess is the access API of the engine: it keeps the grants of tree items (see
// Access). *Engine implements it. The engine stores grants and returns them with items and
// their ancestors, but never checks them: what a role allows, how grants pass down the tree
// and who may change them is the application's to decide and enforce.
type ContentAccess interface {
	SetAccess(ctx context.Context, input SetAccessInput) (*ContentItem, error)
}

var _ ContentAccess = (*Engine)(nil)

const (
	// maxGrants is the most grants one item takes.
	maxGrants = 100
	// maxGrantPartLength is the longest principal or role, in bytes.
	maxGrantPartLength = 256
)

// SetAccess replaces the grants and the stop flag of a tree item. Like its placement, an
// item's access is structural: it is not part of the draft or published snapshot, is not
// versioned, applies to both views at once and leaves the draft revision, the state and the
// item's UpdatedAt and UpdatedBy alone. It records its own revision, time and author instead.
// An unchanged access is a no-op that emits nothing; an archived item's access can't change.
func (e *Engine) SetAccess(ctx context.Context, input SetAccessInput) (*ContentItem, error) {
	if input.Match.ID == "" && input.Match.Key == "" {
		return nil, badRequest("match requires id or key")
	}
	grants, err := normalizeGrants(input.Grants)
	if err != nil {
		return nil, badRequest(err.Error())
	}
	var (
		item    *ContentItem
		changed bool
	)
	err = e.inTreeTransaction(ctx, func(ctx context.Context) error {
		var err error
		changed = false
		item, err = e.loadByMatch(ctx, input.Match)
		if err != nil {
			return err
		}
		if !e.onTree(item) {
			return notInTree(item.Type)
		}
		if err := rejectArchived(item); err != nil {
			return err
		}
		current := Access{}
		if item.Access != nil {
			current = *item.Access
		}
		if input.ExpectedRevision != nil && *input.ExpectedRevision != current.Revision {
			return conflict("access revision conflict")
		}
		if current.StopInheritance == input.StopInheritance && slices.Equal(current.Grants, grants) {
			return nil
		}
		item.Access = &Access{
			Grants:          grants,
			StopInheritance: input.StopInheritance,
			Revision:        current.Revision + 1,
			UpdatedAt:       time.Now().UTC(),
			UpdatedBy:       authorFrom(ctx),
		}
		if err := e.store.Upsert(ctx, item, nil); err != nil {
			return internalErr(err, "set access failed")
		}
		changed = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if changed {
		e.emit(item, OpSetAccess)
	}
	return item, nil
}

// normalizeGrants validates grants and returns them sorted by principal, then role; nil
// when there are none.
func normalizeGrants(grants []Grant) ([]Grant, error) {
	if len(grants) > maxGrants {
		return nil, fmt.Errorf("an item takes at most %d grants", maxGrants)
	}
	if len(grants) == 0 {
		return nil, nil
	}
	for _, grant := range grants {
		if err := validateGrantPart("principal", grant.Principal); err != nil {
			return nil, err
		}
		if err := validateGrantPart("role", grant.Role); err != nil {
			return nil, err
		}
	}
	out := slices.Clone(grants)
	slices.SortFunc(out, compareGrants)
	for i := 1; i < len(out); i++ {
		if out[i] == out[i-1] {
			return nil, fmt.Errorf("role %q is granted to %q twice", out[i].Role, out[i].Principal)
		}
	}
	return out, nil
}

func compareGrants(a, b Grant) int {
	return cmp.Or(strings.Compare(a.Principal, b.Principal), strings.Compare(a.Role, b.Role))
}

// validateGrantPart checks a grant's principal or role (what names which).
func validateGrantPart(what, value string) error {
	switch {
	case value == "":
		return fmt.Errorf("grant %s is required", what)
	case len(value) > maxGrantPartLength:
		return fmt.Errorf("grant %s exceeds %d bytes", what, maxGrantPartLength)
	case !utf8.ValidString(value):
		return fmt.Errorf("grant %s must be valid UTF-8", what)
	case strings.ContainsFunc(value, unicode.IsControl):
		return fmt.Errorf("grant %s must not contain control characters", what)
	case strings.TrimSpace(value) != value:
		return fmt.Errorf("grant %s %q must not start or end with a space", what, value)
	}
	return nil
}

// validateContentAccess checks the access an import would store: only on items in a content
// tree, with a positive revision and valid grants, sorted and without duplicates, exactly as
// SetAccess stores them.
func validateContentAccess(items []*ContentItem) error {
	for _, item := range items {
		access := item.Access
		if access == nil {
			continue
		}
		if item.Name == "" {
			return fmt.Errorf("content export item %q has access but is not in a content tree", item.ID)
		}
		if access.Revision < 1 {
			return fmt.Errorf("content export item %q has an access revision below 1", item.ID)
		}
		grants, err := normalizeGrants(access.Grants)
		if err != nil {
			return fmt.Errorf("content export item %q: %w", item.ID, err)
		}
		if !slices.Equal(grants, access.Grants) {
			return fmt.Errorf("content export item %q: grants are not sorted by principal and role", item.ID)
		}
	}
	return nil
}
