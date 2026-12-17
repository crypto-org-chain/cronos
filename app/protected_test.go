package app

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestIsProtected(t *testing.T) {
	// a listed address (raw 20-byte form) is protected
	listed := common.HexToAddress("0x007F588ca3FFe53F20cb03553Ca38bb13542FF89")
	require.True(t, IsProtected(listed.Bytes()))

	// case-insensitive: the same address in a different case is still matched,
	// since matching is on raw bytes
	listedLower := common.HexToAddress("0x007f588ca3ffe53f20cb03553ca38bb13542ff89")
	require.True(t, IsProtected(listedLower.Bytes()))

	// an address not in the list is not protected
	other := common.HexToAddress("0x0000000000000000000000000000000000000001")
	require.False(t, IsProtected(other.Bytes()))

	// empty / wrong-length input does not match
	require.False(t, IsProtected(nil))
	require.False(t, IsProtected([]byte{0x01, 0x02}))
}

func TestBuildProtectedSet(t *testing.T) {
	// every hardcoded entry is indexed and looked up by its raw bytes
	require.Len(t, protectedSet, len(protectedHexAddresses))
	for _, h := range protectedHexAddresses {
		require.True(t, IsProtected(common.HexToAddress(h).Bytes()), h)
	}

	// a malformed entry fails fast at construction time
	require.Panics(t, func() {
		buildProtectedSet([]string{"not-an-address"})
	})
}
