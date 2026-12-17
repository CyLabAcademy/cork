package cork

import (
	"errors"
	"strings"
	"testing"
)

// heldFixture records three challenges, two of them built by schema
// 'retired' and one of those also by 'alpha'.
func heldFixture(t *testing.T) (*Manager, []*ChallengeMetadata) {
	t.Helper()
	m := setupTestManager(t)
	t.Cleanup(func() { m.db.Close() })
	held := testChallenge("old/held", 0x1111)
	alsoHeld := testChallenge("old/also-held", 0x1111)
	free := testChallenge("old/free", 0x1111)
	if errs := m.addChallenges([]*ChallengeMetadata{held, alsoHeld, free}); len(errs) > 0 {
		t.Fatalf("addChallenges: %v", errs)
	}
	insertTestBuild(t, m, "retired", string(held.Id), "flag{%s}", 1, 0x1111)
	insertTestBuild(t, m, "retired", string(alsoHeld.Id), "flag{%s}", 1, 0x1111)
	insertTestBuild(t, m, "alpha", string(alsoHeld.Id), "flag{%s}", 1, 0x1111)
	return m, []*ChallengeMetadata{held, alsoHeld, free}
}

// A challenge gone from the tree that a schema still has builds of cannot be
// removed. The refusal names each schema, in order, with the challenges it
// holds and the remedy, rather than the constraint it trips; and it removes
// nothing, not even a challenge that could go.
func TestRemoveChallengesNamesTheSchemaHoldingThem(t *testing.T) {
	m, challenges := heldFixture(t)

	err := m.removeChallenges(challenges)
	if !errors.Is(err, ErrChallengesStillBuilt) {
		t.Fatalf("challenges a schema has builds of were not refused as such: %v", err)
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok || len(joined.Unwrap()) != 2 {
		t.Fatalf("want one error per schema, got: %v", err)
	}
	for i, wants := range [][]string{
		{"schema 'alpha': 'old/also-held';", "remove-schema alpha"},
		{"schema 'retired': 'old/held', 'old/also-held';", "remove-schema retired"},
	} {
		got := joined.Unwrap()[i]
		for _, want := range append(wants, "drop them from that schema", "no challenge was removed") {
			if !strings.Contains(got.Error(), want) {
				t.Errorf("error %d does not say %q: %s", i, want, got)
			}
		}
		if !errors.Is(got, ErrChallengesStillBuilt) {
			t.Errorf("error %d is not ErrChallengesStillBuilt: %s", i, got)
		}
	}
	if strings.Contains(err.Error(), "old/free") {
		t.Errorf("the refusal names a challenge no schema holds: %s", err)
	}
	list, err := m.listChallenges()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Errorf("%d challenge(s) left after a refused removal, want all 3", len(list))
	}
}

// A scan reports the refusal as one error per schema, each one counted and
// printed as its own.
func TestUpdateReportsEachSchemaHoldingARemovedChallenge(t *testing.T) {
	m, _ := heldFixture(t)
	m.chalDir = t.TempDir()

	cu := m.Update("")
	if len(cu.Removed) != 3 {
		t.Fatalf("an empty tree removed %d challenge(s), want all 3", len(cu.Removed))
	}
	if len(cu.Errors) != 2 {
		t.Fatalf("want one error per holding schema, got %d: %v", len(cu.Errors), cu.Errors)
	}
	for _, err := range cu.Errors {
		if !errors.Is(err, ErrChallengesStillBuilt) {
			t.Errorf("not ErrChallengesStillBuilt: %s", err)
		}
	}
}
