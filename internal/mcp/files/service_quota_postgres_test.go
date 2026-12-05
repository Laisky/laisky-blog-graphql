package files

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTenantQuotaDefaults(t *testing.T) {
	settings := Settings{}
	normalizeFileIOLimits(&settings)
	require.EqualValues(t, 100_000_000, settings.MaxTenantBytes)
	require.EqualValues(t, 65_535, settings.MaxTenantFiles)
	require.EqualValues(t, 4_000_000, settings.MaxFileBytes)
	require.EqualValues(t, 4_000_000, maxAtomicWriteBytes)
	require.EqualValues(t, 4_000_000, maxAtomicWorkBytes)
	require.EqualValues(t, 272, MaxAtomicOperations)
}

func TestTenantQuotaPostgresAllPhysicalProjects(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.svc.settings.MaxTenantBytes = 7
	f.svc.settings.MaxTenantFiles = 2
	f.put(DefaultProject, "/shared", "123")
	require.Equal(t, "123", f.read("first", "/shared"))
	require.Equal(t, "123", f.read("second", "/shared"))
	f.put("first", "/owned", "1234")
	_, err := f.svc.Write(f.ctx, f.auth, "first", "/owned", "!", "utf-8", 0, WriteModeAppend)
	require.True(t, IsCode(err, ErrCodeQuotaExceeded), "%v", err)
	_, err = f.svc.Write(f.ctx, f.auth, "second", "/new", "", "utf-8", 0, WriteModeTruncate)
	require.True(t, IsCode(err, ErrCodeQuotaExceeded), "%v", err)
	_, err = f.svc.Write(f.ctx, f.foreign, "first", "/owned", "1234567", "utf-8", 0, WriteModeTruncate)
	require.NoError(t, err, "an independent tenant may use its entire quota in one project")
	usage, err := f.svc.readTenantUsage(f.ctx, f.svc.db, f.auth.APIKeyHash, "")
	require.NoError(t, err)
	require.Equal(t, tenantUsage{bytes: 7, files: 2}, usage)

	moved, err := f.svc.Rename(f.ctx, f.auth, RenameRequest{Project: "first", FromPath: "/owned", TargetProject: "second", ToPath: "/owned"})
	require.NoError(t, err)
	require.Equal(t, 1, moved.MovedCount)
	require.Equal(t, "1234", f.read("second", "/owned"))
}

func TestTenantQuotaPostgresGrandfathering(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.put("one", "/old", "12345678")
	f.put("two", "/other", "12")
	f.put("three", "/keep", "12")
	version, err := f.svc.Read(f.ctx, f.auth, "one", "/old", 0, -1)
	require.NoError(t, err)
	f.svc.settings.MaxTenantBytes = 8
	f.svc.settings.MaxTenantFiles = 2
	f.svc.settings.MaxFileBytes = 4
	unchanged, err := f.svc.Read(f.ctx, f.auth, "one", "/old", 0, -1)
	require.NoError(t, err)
	require.Equal(t, version, unchanged)
	_, err = f.svc.Write(f.ctx, f.auth, "one", "/old", "9", "utf-8", 0, WriteModeAppend)
	require.True(t, IsCode(err, ErrCodePayloadTooLarge), "%v", err)
	f.put("one", "/old", "1234567") // still above both byte limits, but strictly reduced
	_, err = f.svc.Write(f.ctx, f.auth, "four", "/disallowed", "", "utf-8", 0, WriteModeTruncate)
	require.True(t, IsCode(err, ErrCodeQuotaExceeded), "%v", err)
	_, err = f.svc.Delete(f.ctx, f.auth, "three", "/keep", false)
	require.NoError(t, err)
	require.Equal(t, "1234567", f.read("one", "/old"))
	_, err = f.svc.Write(f.ctx, f.auth, "two", "/new-oversized", "12345", "utf-8", 0, WriteModeTruncate)
	require.True(t, IsCode(err, ErrCodePayloadTooLarge), "%v", err)

}

func TestAtomicIndependentLimitValidation(t *testing.T) {
	svc := &Service{settings: Settings{MaxPayloadBytes: 100, atomicPayloadBytes: 8}}
	const root = "/scope"
	op := AtomicMutation{Path: root + "/entry", Operation: "append", Content: "a"}
	required := make([]AtomicMutation, maxAtomicMutations)
	for i := range required {
		required[i] = op
		required[i].Content = ""
	}
	got, _, err := svc.prepareAtomicMutations(root, required)
	require.NoError(t, err)
	require.Len(t, got, 256)
	_, _, err = svc.prepareAtomicMutations(root, append(required, op))
	require.True(t, IsCode(err, ErrCodePayloadTooLarge), "%v", err)

	optional := make([]AtomicMutation, maxAtomicOptionalMutations)
	for i := range optional {
		optional[i] = AtomicMutation{Path: root + "/metric", Operation: "append", Optional: true}
	}
	_, got, err = svc.prepareAtomicMutations(root, optional)
	require.NoError(t, err)
	require.Len(t, got, 16)
	_, got, err = svc.prepareAtomicMutations(root, append(optional, optional[0]))
	require.NoError(t, err)
	require.Empty(t, got)
	got, _, err = svc.prepareAtomicMutations(root, []AtomicMutation{
		{Path: root + "/left", Operation: "truncate", Content: "1234"},
		{Path: root + "/right", Operation: "truncate", Content: "5678"},
	})
	require.NoError(t, err)
	require.Len(t, got, 2)
	_, _, err = svc.prepareAtomicMutations(root, append(got, op))
	require.True(t, IsCode(err, ErrCodePayloadTooLarge), "%v", err)
	_, got, err = svc.prepareAtomicMutations(root, []AtomicMutation{
		{Path: root + "/required", Operation: "truncate", Content: "12345678"},
		{Path: root + "/telemetry", Operation: "truncate", Content: "x", Optional: true},
	})
	require.NoError(t, err)
	require.Empty(t, got, "optional bytes cannot consume required allocation")
}

func TestAtomicWorkBudgetPostgresExactAndRollback(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.svc.settings.atomicWorkBytes = 6
	const project, root = "work", "/memory/session"
	f.put(project, root+"/file", "abcdef")
	before := snapshotAtomic(t, f, project, root)
	mutation := AtomicMutation{Path: root + "/file", Operation: "overwrite", Content: "x", Offset: 1}
	err := f.svc.CommitAtomic(f.ctx, f.auth, project, root, before.Revision, "work-refused", []AtomicMutation{
		mutation, {Path: root + "/file", Operation: "overwrite", Content: "z", Offset: 2},
	})
	require.True(t, IsCode(err, ErrCodePayloadTooLarge), "%v", err)
	require.Equal(t, before.Files, snapshotAtomic(t, f, project, root).Files)
	require.NoError(t, f.svc.ValidateAtomicRevision(f.ctx, f.auth, project, root, before.Revision))
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, project, root, before.Revision, "work-exact", []AtomicMutation{
		mutation, {Path: root + "/metrics", Operation: "truncate", Content: "z", Optional: true},
	}))
	require.Equal(t, "axcdef", f.read(project, root+"/file"))
	require.Len(t, snapshotAtomic(t, f, project, root).Files, 1)
}

func TestTenantQuotaPostgresOrdinaryAndAtomicCompete(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.svc.settings.MaxTenantFiles = 1
	f.svc.settings.MaxTenantBytes = 4
	before := snapshotAtomic(t, f, "two", "/scope")
	start := make(chan struct{})
	outcome := make(chan error, 2)
	go func() {
		<-start
		_, err := f.svc.Write(f.ctx, f.auth, "one", "/ordinary", "1234", "utf-8", 0, WriteModeTruncate)
		outcome <- err
	}()
	go func() {
		<-start
		outcome <- f.svc.CommitAtomic(f.ctx, f.auth, "two", "/scope", before.Revision, "competing-atomic", []AtomicMutation{
			{Path: "/scope/atomic", Operation: "truncate", Content: "1234"},
		})
	}()
	close(start)
	first, second := <-outcome, <-outcome
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.True(t, IsCode(second, ErrCodeQuotaExceeded), "%v", second)
	usage, err := f.svc.readTenantUsage(f.ctx, f.svc.db, f.auth.APIKeyHash, "")
	require.NoError(t, err)
	require.Equal(t, tenantUsage{bytes: 4, files: 1}, usage)
}

func TestTenantQuotaPostgresRestoreAndAtomicFinalCount(t *testing.T) {
	f := newPostgresOverlayFixture(t)
	f.svc.settings.MaxTenantBytes = 8
	f.svc.settings.MaxTenantFiles = 2
	f.put("one", "/restore", "1234")
	f.put("one", "/restore", "12")
	f.put("two", "/scope/old", "12345")
	history, err := f.svc.ListVersions(f.ctx, f.auth, "one", "/restore")
	require.NoError(t, err)
	require.NotEmpty(t, history)
	_, err = f.svc.RestoreVersion(f.ctx, f.auth, "one", "/restore", history[0].ID)
	require.True(t, IsCode(err, ErrCodeQuotaExceeded), "%v", err)
	require.Equal(t, "12", f.read("one", "/restore"))
	retained, err := f.svc.ListVersions(f.ctx, f.auth, "one", "/restore")
	require.NoError(t, err)
	require.Equal(t, history, retained)

	snapshot := snapshotAtomic(t, f, "two", "/scope")
	require.NoError(t, f.svc.CommitAtomic(f.ctx, f.auth, "two", "/scope", snapshot.Revision, "final-usage", []AtomicMutation{
		{Path: "/scope/new", Operation: "truncate", Content: "123456"},
		{Path: "/scope/old", Operation: "delete"},
	}))
	require.Equal(t, "123456", f.read("two", "/scope/new"))
	usage, err := f.svc.readTenantUsage(f.ctx, f.svc.db, f.auth.APIKeyHash, "")
	require.NoError(t, err)
	require.Equal(t, tenantUsage{bytes: 8, files: 2}, usage)
}
