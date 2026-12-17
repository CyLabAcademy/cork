package cork

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// recordInstance records one instance of the build on the local daemon,
// which an external build plane stops by clearing its records. dynamic is
// the kind it was launched as; an unfinalized one is a launch in flight.
func recordInstance(t *testing.T, m *Manager, build BuildId, dynamic, finalized bool) InstanceId {
	t.Helper()
	res, err := m.db.Exec("INSERT INTO instances(build, lastsolved, is_finalized, worker, dynamic) VALUES (?, 0, ?, '', ?);", build, finalized, dynamic)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return InstanceId(id)
}

func instanceRecorded(t *testing.T, m *Manager, id InstanceId) bool {
	t.Helper()
	var n int
	if err := m.db.Get(&n, "SELECT COUNT(1) FROM instances WHERE id = ?;", id); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func setInstanceCount(t *testing.T, m *Manager, build BuildId, count int) {
	t.Helper()
	if _, err := m.db.Exec("UPDATE builds SET instancecount = ? WHERE id = ?;", count, build); err != nil {
		t.Fatal(err)
	}
}

// kindFixture is an external build plane with one challenge that needs an
// instance and two builds of it, seeds 1 and 2, at the given counts.
func kindFixture(t *testing.T, counts ...int) (*Manager, *ChallengeMetadata, []BuildId) {
	t.Helper()
	m := setupExternalTestManager(t)
	challenge := testChallenge("test/kind", 0x1111)
	if errs := m.addChallenges([]*ChallengeMetadata{challenge}); len(errs) > 0 {
		t.Fatalf("addChallenges: %v", errs)
	}
	builds := []BuildId{}
	for i, count := range counts {
		build := insertTestBuild(t, m, "event", string(challenge.Id), "flag{%s}", i+1, 0x1111)
		setInstanceCount(t, m, build, count)
		builds = append(builds, build)
	}
	return m, challenge, builds
}

// A converge to on-demand stops every finished fixed-set instance, whether
// this converge changed the count or an earlier one did and failed to stop
// it, and keeps what learners launched.
func TestConvergeStopsTheFixedSetOfABuildOnDemand(t *testing.T) {
	m, challenge, builds := kindFixture(t, 1, DYNAMIC_INSTANCES)
	wasFixed, onDemand := builds[0], builds[1]
	fixed := recordInstance(t, m, wasFixed, false, true)
	left := recordInstance(t, m, onDemand, false, true)
	launched := recordInstance(t, m, onDemand, true, true)

	schema := &Schema{Name: "event", FlagFormat: "flag{%s}", Challenges: map[ChallengeId]BuildSpecification{
		challenge.Id: {Seeds: []int{1, 2}, InstanceCount: DYNAMIC_INSTANCES},
	}}
	if errs := m.convergeSchema(schema); len(errs) > 0 {
		t.Fatalf("convergeSchema: %v", errs)
	}
	if instanceRecorded(t, m, fixed) {
		t.Error("the fixed set's instance outlived its build becoming on-demand")
	}
	if instanceRecorded(t, m, left) {
		t.Error("a fixed-set instance left on an on-demand build by an earlier converge was kept")
	}
	if !instanceRecorded(t, m, launched) {
		t.Error("a learner's instance of a build that stayed on-demand was stopped")
	}
}

// The other way, a finished learner's instance is stopped rather than
// adopted into the fixed set, and one still launching is neither stopped
// under its launch nor counted: the set is launched afresh, which is
// refused here for want of a worker.
func TestConvergeStopsLearnerInstancesOfABuildNowFixed(t *testing.T) {
	m, challenge, builds := kindFixture(t, DYNAMIC_INSTANCES)
	launched := recordInstance(t, m, builds[0], true, true)
	launching := recordInstance(t, m, builds[0], true, false)

	schema := &Schema{Name: "event", FlagFormat: "flag{%s}", Challenges: map[ChallengeId]BuildSpecification{
		challenge.Id: {Seeds: []int{1}, InstanceCount: 1},
	}}
	errs := m.convergeSchema(schema)
	if len(errs) != 1 || !errors.Is(errs[0], ErrNoWorkers) {
		t.Fatalf("errors: %v, want the fixed set's launch refused for want of a worker", errs)
	}
	if instanceRecorded(t, m, launched) {
		t.Error("a learner's instance was kept as the fixed set")
	}
	if !instanceRecorded(t, m, launching) {
		t.Error("a learner's launch in flight was stopped under it")
	}
}

// A hand-over changes a build's count as a converge does, and stops the
// same instances.
func TestHandOverStopsInstancesOfTheOtherKind(t *testing.T) {
	f := setupHandOverFixture(t)
	id := ChallengeId("test/kind")
	deliver := func(count int) *ChallengeUpdates {
		t.Helper()
		build := delivered(1, "flag{one}", false)
		build.InstanceCount = count
		cu, err := f.m.HandOverChallenge(id, f.handOver(id, 0x1111, 0, build), UpdateOptions{})
		if err != nil {
			t.Fatalf("HandOverChallenge: %s", err)
		}
		return cu
	}
	build := onlyBucket(t, deliver(DYNAMIC_INSTANCES), "Added").Builds[0]

	launched := recordInstance(t, f.m, build.Id, true, true)
	cu := deliver(1)
	if len(cu.Errors) != 1 || !errors.Is(cu.Errors[0], ErrNoWorkers) {
		t.Fatalf("errors: %v, want the fixed set's launch refused for want of a worker", cu.Errors)
	}
	if instanceRecorded(t, f.m, launched) {
		t.Error("a learner's instance was kept as the fixed set")
	}

	fixed := recordInstance(t, f.m, build.Id, false, true)
	if cu := deliver(DYNAMIC_INSTANCES); len(cu.Errors) > 0 {
		t.Fatalf("errors: %v", cu.Errors)
	}
	if instanceRecorded(t, f.m, fixed) {
		t.Error("the fixed set's instance outlived its build becoming on-demand")
	}
}

// A rebuild stops a learner's instance of a fixed build, as it does one of
// an on-demand build, rather than restarting it in place.
func TestHandOverOfANewGenerationStopsLearnerInstancesOfAFixedBuild(t *testing.T) {
	f := setupHandOverFixture(t)
	id := ChallengeId("test/kind")
	deliver := func(source uint32, flag string) *ChallengeUpdates {
		t.Helper()
		build := delivered(1, flag, false)
		build.InstanceCount = 0
		cu, err := f.m.HandOverChallenge(id, f.handOver(id, source, 0, build), UpdateOptions{})
		if err != nil {
			t.Fatalf("HandOverChallenge: %s", err)
		}
		if len(cu.Errors) > 0 {
			t.Fatalf("errors: %v", cu.Errors)
		}
		return cu
	}
	build := onlyBucket(t, deliver(0x1111, "flag{one}"), "Added").Builds[0]
	launched := recordInstance(t, f.m, build.Id, true, true)

	onlyBucket(t, deliver(0x2222, "flag{two}"), "Updated")
	if instanceRecorded(t, f.m, launched) {
		t.Error("a new generation kept a learner's instance of a fixed build")
	}
}

// Prune drops the rows of old on-demand instances by their own kind: a
// fixed-set instance left on a build now on demand is the converge's to stop,
// containers and all, and a learner's on a build now fixed is pruned as any.
func TestPruneGoesByTheInstanceKind(t *testing.T) {
	m, _, builds := kindFixture(t, DYNAMIC_INSTANCES, 1, LOCKED)
	onDemand, fixed, locked := builds[0], builds[1], builds[2]
	m.pruneAge = time.Minute
	old := func(build BuildId, dynamic bool) InstanceId {
		id := recordInstance(t, m, build, dynamic, true)
		backdateInstance(t, m, id, time.Hour)
		return id
	}
	learner := old(onDemand, true)
	left := old(onDemand, false)
	learnerOnFixed := old(fixed, true)
	learnerOnLocked := old(locked, true)

	if err := m.Prune(); err != nil {
		t.Fatal(err)
	}
	if instanceRecorded(t, m, learner) || instanceRecorded(t, m, learnerOnFixed) {
		t.Error("an old learner's instance was not pruned")
	}
	if !instanceRecorded(t, m, left) {
		t.Error("a fixed-set instance of an on-demand build was pruned with its containers left running")
	}
	if !instanceRecorded(t, m, learnerOnLocked) {
		t.Error("an instance of a LOCKED build was pruned")
	}
}

// A learner can stop their instance after its build turned fixed, and
// never a fixed-set instance, whatever its build's count now says.
func TestStopGoesByTheInstanceKind(t *testing.T) {
	m, _, builds := kindFixture(t, 1, DYNAMIC_INSTANCES, LOCKED)
	fixed, onDemand, locked := builds[0], builds[1], builds[2]

	if err := m.Stop(recordInstance(t, m, fixed, true, true)); err != nil {
		t.Errorf("a learner's instance of a build now fixed was not stoppable: %s", err)
	}
	for what, id := range map[string]InstanceId{
		"a fixed-set instance of an on-demand build": recordInstance(t, m, onDemand, false, true),
		"a learner's instance of a LOCKED build":     recordInstance(t, m, locked, true, true),
	} {
		if err := m.Stop(id); err == nil || !strings.Contains(err.Error(), "locked build") {
			t.Errorf("%s was stopped, or refused otherwise: %v", what, err)
		}
		if !instanceRecorded(t, m, id) {
			t.Errorf("%s is gone", what)
		}
	}
}

// The schema state lists on each build only the instances of its kind: the
// platform shares a fixed build's instances with every learner.
func TestSchemaStateListsTheInstancesOfTheBuildsKind(t *testing.T) {
	m, _, builds := kindFixture(t, 1, DYNAMIC_INSTANCES)
	fixed, onDemand := builds[0], builds[1]
	want := map[BuildId]InstanceId{
		fixed:    recordInstance(t, m, fixed, false, true),
		onDemand: recordInstance(t, m, onDemand, true, true),
	}
	recordInstance(t, m, fixed, true, true)
	recordInstance(t, m, onDemand, false, true)

	challenges, err := m.GetSchemaState("event")
	if err != nil {
		t.Fatal(err)
	}
	if len(challenges) != 1 || len(challenges[0].Builds) != 2 {
		t.Fatalf("state: %+v", challenges)
	}
	for _, build := range challenges[0].Builds {
		if len(build.Instances) != 1 || build.Instances[0].Id != want[build.Id] {
			t.Errorf("build %d (count %d) lists %+v, want instance %d alone", build.Id, build.InstanceCount, build.Instances, want[build.Id])
		}
	}
}

// A database from before instances.dynamic gains it, each instance taking
// its build's kind as it stands.
func TestInstanceDynamicMigration(t *testing.T) {
	dbFile, err := os.CreateTemp("", "cmgr-dynamic-migrate-*.db")
	if err != nil {
		t.Fatalf("failed to create temp file: %s", err)
	}
	dbFile.Close()
	t.Cleanup(func() { removeDBFiles(dbFile.Name()) })
	os.Setenv(DB_ENV, dbFile.Name())
	defer os.Unsetenv(DB_ENV)

	open := func() *Manager {
		t.Helper()
		m := new(Manager)
		m.log = newLogger(DISABLED)
		if err := m.initDatabase(); err != nil {
			t.Fatalf("initDatabase: %s", err)
		}
		return m
	}
	m := open()
	challenge := testChallenge("test/kind", 0x1111)
	if errs := m.addChallenges([]*ChallengeMetadata{challenge}); len(errs) > 0 {
		t.Fatalf("addChallenges: %v", errs)
	}
	fixed := insertTestBuild(t, m, "event", string(challenge.Id), "flag{%s}", 1, 0x1111)
	onDemand := insertTestBuild(t, m, "event", string(challenge.Id), "flag{%s}", 2, 0x1111)
	setInstanceCount(t, m, onDemand, DYNAMIC_INSTANCES)
	if _, err := m.db.Exec("ALTER TABLE instances DROP COLUMN dynamic;"); err != nil {
		t.Fatal(err)
	}
	insert := func(build BuildId) InstanceId {
		res, err := m.db.Exec("INSERT INTO instances(build, lastsolved, is_finalized) VALUES (?, 0, 1);", build)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return InstanceId(id)
	}
	want := map[InstanceId]bool{insert(fixed): false, insert(onDemand): true}
	m.db.Close()

	for _, pass := range []string{"migration", "idempotence"} {
		m := open()
		for id, dynamic := range want {
			iMeta, err := m.lookupInstanceMetadata(id)
			if err != nil {
				t.Fatal(err)
			}
			if iMeta.Dynamic != dynamic {
				t.Errorf("instance %d reads back dynamic=%v after the %s pass, want %v", id, iMeta.Dynamic, pass, dynamic)
			}
		}
		m.db.Close()
	}
}
