package cork

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// scopedTree is a tree of one flag-only challenge, recorded, with one current
// build in each of the schemas named.
func scopedTree(t *testing.T, schemas ...string) (*Manager, ChallengeId, string, map[string]BuildId) {
	t.Helper()
	mgr := setupTestManager(t)
	t.Cleanup(func() { mgr.db.Close() })
	mgr.chalDir = t.TempDir()
	problem := filepath.Join(mgr.chalDir, "cat", "layer-cake", "problem.md")
	if err := os.MkdirAll(filepath.Dir(problem), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(problem, []byte(detectChangesProblem), 0o644); err != nil {
		t.Fatal(err)
	}
	cu := mgr.Update("")
	if len(cu.Errors) > 0 || len(cu.Added) != 1 {
		t.Fatalf("recording the tree: %+v", cu)
	}
	cMeta := cu.Added[0]
	builds := map[string]BuildId{}
	for _, schema := range schemas {
		checksum := mgr.buildContentChecksum(cMeta.SourceChecksum, "flag{%s}", cMeta.ChallengeType)
		id := insertTestBuild(t, mgr, schema, string(cMeta.Id), "flag{%s}", 1, checksum)
		if _, err := mgr.db.Exec("UPDATE builds SET sourcechecksum = ? WHERE id = ?;", cMeta.SourceChecksum, id); err != nil {
			t.Fatal(err)
		}
		builds[schema] = id
	}
	return mgr, cMeta.Id, problem, builds
}

// An update limited to other schemas records a source change and leaves the
// build alone. The manager has no docker client, so a rebuild would panic.
func TestUpdateDefersOtherSchemasBuilds(t *testing.T) {
	mgr, id, problem, builds := scopedTree(t, "practice")
	before, err := mgr.lookupBuildMetadata(builds["practice"])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(problem), "extra.txt"), []byte("new source"), 0o644); err != nil {
		t.Fatal(err)
	}

	want := map[string][]ChallengeId{"practice": {id}}
	cu := mgr.UpdateWithOptions("", UpdateOptions{Schemas: []string{"event"}})
	expectOnly(t, cu, id, "Updated")
	if !reflect.DeepEqual(cu.Deferred, want) {
		t.Errorf("Deferred = %v, want %v", cu.Deferred, want)
	}
	after, err := mgr.lookupBuildMetadata(builds["practice"])
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("the deferred build changed:\n%+v\n%+v", before, after)
	}

	// Still deferred on the next limited run, and picked up by one that
	// covers its schema.
	cu = mgr.UpdateWithOptions("", UpdateOptions{Schemas: []string{"event"}})
	expectOnly(t, cu, id, "Stale")
	if !reflect.DeepEqual(cu.Deferred, want) {
		t.Errorf("Deferred on the second run = %v, want %v", cu.Deferred, want)
	}
	ids, err := mgr.onlySchemas(mgr.staleBuildIds, []string{"practice"})(cu.Stale[0])
	if err != nil || len(ids) != 1 || ids[0] != builds["practice"] {
		t.Errorf("an update of 'practice' would rebuild %v (error %v), want build %d", ids, err, builds["practice"])
	}
}

func TestOnlySchemas(t *testing.T) {
	mgr, id, _, builds := scopedTree(t, "event", "practice", "other")
	ids, err := mgr.onlySchemas(mgr.allBuildIds, []string{"other", "event"})(&ChallengeMetadata{Id: id})
	if err != nil {
		t.Fatal(err)
	}
	if want := []BuildId{builds["event"], builds["other"]}; !reflect.DeepEqual(ids, want) {
		t.Errorf("selected %v, want %v", ids, want)
	}
}

// A changed challenge type moves a build's identity and not its source
// checksum, so a skipped build has to be marked or nothing would rebuild it.
func TestUpdateSupersedesSkippedBuildsOnTypeChange(t *testing.T) {
	mgr, id, _, builds := scopedTree(t, "event", "practice")
	cMeta, err := mgr.lookupChallengeMetadata(id)
	if err != nil {
		t.Fatal(err)
	}

	stale := func() []BuildId {
		t.Helper()
		ids, err := mgr.staleBuildIds(cMeta)
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}

	// The same identity, as after an options-only change: nothing to rebuild.
	if err := mgr.supersedeSkippedBuilds(cMeta, []string{"event"}); err != nil {
		t.Fatal(err)
	}
	if ids := stale(); len(ids) != 0 {
		t.Fatalf("builds %v were marked although their identity is current", ids)
	}

	cMeta.ChallengeType = "static-make"
	if err := mgr.supersedeSkippedBuilds(cMeta, []string{"event"}); err != nil {
		t.Fatal(err)
	}
	// The mark has to outlive the backfill every start runs.
	if err := mgr.migrateBuildSourceChecksums(mgr.db); err != nil {
		t.Fatal(err)
	}
	if ids := stale(); len(ids) != 1 || ids[0] != builds["practice"] {
		t.Errorf("stale builds = %v, want only the skipped %d", ids, builds["practice"])
	}
}

// The same through the scan: the type is in problem.md, which the source
// checksum leaves out.
func TestUpdateDefersATypeChange(t *testing.T) {
	mgr, id, problem, _ := scopedTree(t, "practice")
	edited := strings.Replace(detectChangesProblem, "Type: flag-only", "Type: static-make", 1)
	if err := os.WriteFile(problem, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	want := map[string][]ChallengeId{"practice": {id}}
	for _, verdict := range []string{"Updated", "Stale"} {
		cu := mgr.UpdateWithOptions("", UpdateOptions{Schemas: []string{"event"}})
		expectOnly(t, cu, id, verdict)
		if !reflect.DeepEqual(cu.Deferred, want) {
			t.Errorf("Deferred = %v, want %v", cu.Deferred, want)
		}
	}
}
