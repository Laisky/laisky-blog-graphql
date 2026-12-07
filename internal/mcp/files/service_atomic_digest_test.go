package files

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAtomicRequestDigestPreservesLegacyJSONIdentity(t *testing.T) {
	const root, revision = "/meta/é", "rev"
	batch := []AtomicMutation{
		{Path: root + "/a", Operation: "overwrite", Content: "stored replacement rune: �", Offset: 4},
		{Path: root + "/b", Operation: "delete", Optional: true},
	}
	for _, operations := range [][]AtomicMutation{nil, {}, batch, {batch[1], batch[0]}} {
		legacy, err := atomicDigest(struct {
			Root, Revision string
			Operations     []AtomicMutation
		}{root, revision, operations})
		require.NoError(t, err)
		got, err := atomicRequestDigest(root, revision, operations)
		require.NoError(t, err)
		require.Equal(t, legacy, got)
	}
}

func TestAtomicRequestDigestFramesRawStringBytes(t *testing.T) {
	// This standalone encoder fixture defines the binary layout irrespective
	// of which byte strings the mutation validator allows to be written.
	const want = "b3cfdb1b2f697746554cde2be678b8a1c72d489f754b334e5908cc29dc0f1535"
	got, err := atomicRequestDigest("/a", "rev", []AtomicMutation{
		{Path: "/a/b", Operation: "append", Content: "raw\xff", Offset: -3, Optional: true},
	})
	require.NoError(t, err)
	require.Equal(t, want, got)
}
