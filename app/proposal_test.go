package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"testing"
	"time"

	"filippo.io/age"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	cronosmempool "github.com/crypto-org-chain/cronos/app/mempool"
	cronoskeeper "github.com/crypto-org-chain/cronos/x/cronos/keeper"
	cronostypes "github.com/crypto-org-chain/cronos/x/cronos/types"
	"github.com/stretchr/testify/require"
	protov2 "google.golang.org/protobuf/proto"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authcodec "github.com/cosmos/cosmos-sdk/x/auth/codec"
)

const invalidTx = "invalid"

// stubTx is a minimal sdk.Tx used to verify memTx identity across call boundaries.
type stubTx struct{ sdk.Tx }

func TestExtTxSelector(t *testing.T) {
	const maxB = 1 << 20
	bg := context.Background()
	acceptAll := func(_ sdk.Tx, _ []byte) error { return nil }
	rejectInvalid := func(_ sdk.Tx, txBz []byte) error {
		if string(txBz) == invalidTx {
			return errors.New("invalid tx")
		}
		return nil
	}

	t.Run("blocklist reject skips tx, keeps scanning", func(t *testing.T) {
		ts := NewExtTxSelector(rejectInvalid, nil)
		ts.SelectTxForProposal(bg, maxB, maxB, nil, []byte(invalidTx), 0)
		ts.SelectTxForProposal(bg, maxB, maxB, nil, []byte("ok"), 0)
		require.Equal(t, [][]byte{[]byte("ok")}, ts.SelectedTxs(bg))
	})

	t.Run("validate receives original memTx", func(t *testing.T) {
		orig := &stubTx{}
		var captured sdk.Tx
		ts := NewExtTxSelector(func(tx sdk.Tx, _ []byte) error { captured = tx; return nil }, nil)
		ts.SelectTxForProposal(bg, maxB, maxB, orig, []byte("ok"), 0)
		require.Same(t, orig, captured)
	})

	t.Run("MaxTxBytes: too-large tx skipped, block fills to budget", func(t *testing.T) {
		// "raw-X" framed = tag(1)+len(1)+5 = 7 bytes. Budget 14 → two fit.
		ts := NewExtTxSelector(acceptAll, nil)
		require.False(t, ts.SelectTxForProposal(bg, 14, maxB, nil, []byte("raw-1"), 0))
		require.True(t, ts.SelectTxForProposal(bg, 14, maxB, nil, []byte("raw-2"), 0), "full at 14 bytes")
		ts.SelectTxForProposal(bg, 14, maxB, nil, []byte("raw-3"), 0)
		require.Equal(t, [][]byte{[]byte("raw-1"), []byte("raw-2")}, ts.SelectedTxs(bg))
	})

	t.Run("MaxBlockGas: over-budget tx skipped, smaller still fits", func(t *testing.T) {
		ts := NewExtTxSelector(acceptAll, nil)
		ts.SelectTxForProposal(bg, maxB, 100_000, gasOnlyTx{gas: 60_000}, []byte("a"), 0)
		ts.SelectTxForProposal(bg, maxB, 100_000, gasOnlyTx{gas: 60_000}, []byte("b"), 0)
		ts.SelectTxForProposal(bg, maxB, 100_000, gasOnlyTx{gas: 40_000}, []byte("c"), 0)
		require.Equal(t, [][]byte{[]byte("a"), []byte("c")}, ts.SelectedTxs(bg))
	})

	t.Run("MaxBlockGas: ante gasWanted overrides declared gas", func(t *testing.T) {
		ts := NewExtTxSelector(acceptAll, nil)
		for _, bz := range []string{"a", "b", "c"} {
			ts.SelectTxForProposal(bg, maxB, 100_000, gasOnlyTx{gas: 60_000}, []byte(bz), 30_000)
		}
		require.Equal(t, [][]byte{[]byte("a"), []byte("b"), []byte("c")}, ts.SelectedTxs(bg))
	})

	t.Run("baseFee gate excludes feeCap below baseFee", func(t *testing.T) {
		const denom = "basecro"
		feeFn := func(_ sdk.Context) (*big.Int, string) { return big.NewInt(20), denom }
		ts := NewExtTxSelector(acceptAll, feeFn)
		txLow := feeCapTx{gas: 10, fee: sdk.NewCoins(sdk.NewInt64Coin(denom, 100))} // 10 < 20 → excluded
		txOK := feeCapTx{gas: 10, fee: sdk.NewCoins(sdk.NewInt64Coin(denom, 400))}  // 40 >= 20 → kept
		ts.SelectTxForProposal(sdk.Context{}, maxB, maxB, txLow, []byte("low"), 0)
		ts.SelectTxForProposal(sdk.Context{}, maxB, maxB, txOK, []byte("ok"), 0)
		require.Equal(t, [][]byte{[]byte("ok")}, ts.SelectedTxs(bg))
	})

	t.Run("gate-skipped bytes accumulated in gateSkipped, accepted bytes excluded", func(t *testing.T) {
		const denom = "basecro"
		feeFn := func(_ sdk.Context) (*big.Int, string) { return big.NewInt(20), denom }
		ts := NewExtTxSelector(acceptAll, feeFn)
		txLow := feeCapTx{gas: 10, fee: sdk.NewCoins(sdk.NewInt64Coin(denom, 100))} // feeCap=10 < 20 → skip
		txOK := feeCapTx{gas: 10, fee: sdk.NewCoins(sdk.NewInt64Coin(denom, 400))}  // feeCap=40 >= 20 → select
		ts.SelectTxForProposal(sdk.Context{}, maxB, maxB, txLow, []byte("low"), 0)
		ts.SelectTxForProposal(sdk.Context{}, maxB, maxB, txOK, []byte("ok"), 0)
		require.Equal(t, [][]byte{[]byte("low")}, ts.DrainGateSkipped())
		require.Nil(t, ts.DrainGateSkipped(), "second drain must be nil")
	})

	t.Run("DrainGateSkipped on empty selector is nil", func(t *testing.T) {
		ts := NewExtTxSelector(acceptAll, nil)
		require.Nil(t, ts.DrainGateSkipped())
	})

	t.Run("Clear does NOT reset gateSkipped; only DrainGateSkipped does", func(t *testing.T) {
		// DefaultProposalHandler defers Clear() inside inner(), so it fires before
		// our wrapper calls DrainGateSkipped(). gateSkipped must survive Clear().
		const denom = "basecro"
		feeFn := func(_ sdk.Context) (*big.Int, string) { return big.NewInt(20), denom }
		ts := NewExtTxSelector(acceptAll, feeFn)
		txLow := feeCapTx{gas: 10, fee: sdk.NewCoins(sdk.NewInt64Coin(denom, 100))}
		ts.SelectTxForProposal(sdk.Context{}, maxB, maxB, txLow, []byte("low"), 0)
		ts.Clear() // simulates the defer inside DefaultProposalHandler.PrepareProposalHandler
		require.Equal(t, [][]byte{[]byte("low")}, ts.DrainGateSkipped(), "gateSkipped must survive Clear()")
		require.Nil(t, ts.DrainGateSkipped(), "DrainGateSkipped itself must null the slice")
	})

	t.Run("nil baseFee disables the gate", func(t *testing.T) {
		feeFn := func(_ sdk.Context) (*big.Int, string) { return nil, "basecro" }
		ts := NewExtTxSelector(acceptAll, feeFn)
		txLow := feeCapTx{gas: 10, fee: sdk.NewCoins(sdk.NewInt64Coin("basecro", 1))}
		ts.SelectTxForProposal(sdk.Context{}, maxB, maxB, txLow, []byte("low"), 0)
		require.Equal(t, [][]byte{[]byte("low")}, ts.SelectedTxs(bg))
	})

	t.Run("Clear resets selection and baseFee cache", func(t *testing.T) {
		ts := NewExtTxSelector(acceptAll, nil)
		ts.SelectTxForProposal(bg, maxB, maxB, nil, []byte("a"), 0)
		ts.Clear()
		require.Empty(t, ts.SelectedTxs(bg))
		require.Nil(t, ts.baseFee)
	})
}

// gasOnlyTx implements sdk.FeeTx with only a gas value.
type gasOnlyTx struct{ gas uint64 }

func (gasOnlyTx) GetMsgs() []sdk.Msg                    { return nil }
func (gasOnlyTx) GetMsgsV2() ([]protov2.Message, error) { return nil, nil }
func (t gasOnlyTx) GetGas() uint64                      { return t.gas }
func (gasOnlyTx) GetFee() sdk.Coins                     { return nil }
func (gasOnlyTx) FeePayer() []byte                      { return nil }
func (gasOnlyTx) FeeGranter() []byte                    { return nil }

// feeCapTx is an sdk.FeeTx with a real fee + gas, used to drive the baseFee gate
// (feeCap = fee/gas).
type feeCapTx struct {
	gas uint64
	fee sdk.Coins
}

func (feeCapTx) GetMsgs() []sdk.Msg                    { return nil }
func (feeCapTx) GetMsgsV2() ([]protov2.Message, error) { return nil, nil }
func (t feeCapTx) GetGas() uint64                      { return t.gas }
func (t feeCapTx) GetFee() sdk.Coins                   { return t.fee }
func (feeCapTx) FeePayer() []byte                      { return nil }
func (feeCapTx) FeeGranter() []byte                    { return nil }

func TestCacheProposalTxVerifier(t *testing.T) {
	// Hit path only: encCache.Get returns cached bytes without touching BaseApp
	// (nil here). The miss path is a trivial txv.TxEncode delegation.
	t.Run("encCache hit returns cached bytes without encoding", func(t *testing.T) {
		enc := cronosmempool.NewEncoderCache(0, 0)
		tx := &gasOnlyTx{gas: 1}
		enc.Set(tx, []byte("raw"))
		v := &CacheProposalTxVerifier{encCache: enc}
		bz, err := v.PrepareProposalVerifyTx(tx)
		require.NoError(t, err)
		require.Equal(t, []byte("raw"), bz)
	})
}

func encryptBlockList(t *testing.T, recipient age.Recipient, addrs ...string) []byte {
	t.Helper()
	body, err := json.Marshal(BlockList{Addresses: addrs})
	require.NoError(t, err)

	dst := bytes.NewBuffer(nil)
	w, err := age.Encrypt(dst, recipient)
	require.NoError(t, err)
	_, err = w.Write(body)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return dst.Bytes()
}

func TestSetBlockListRetriesAfterFailure(t *testing.T) {
	identity, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	addressCodec := authcodec.NewBech32Codec("cosmos")
	h := NewProposalHandler(nil, identity, addressCodec)

	blocked, err := addressCodec.BytesToString(bytes.Repeat([]byte{0x1}, 20))
	require.NoError(t, err)

	corrupt := []byte("not a valid age ciphertext")
	require.Error(t, h.SetBlockList(corrupt))

	// Same blob again: must retry the decrypt/parse instead of caching the
	// prior failure and short-circuiting on the equality check.
	require.Error(t, h.SetBlockList(corrupt))
	require.Empty(t, h.blocklist)

	valid := encryptBlockList(t, identity.Recipient(), blocked)
	require.NoError(t, h.SetBlockList(valid))
	_, ok := h.blocklist[blocked]
	require.True(t, ok)
}

func TestSetBlockListWithoutUsableIdentity(t *testing.T) {
	recipient, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	addressCodec := authcodec.NewBech32Codec("cosmos")
	blocked, err := addressCodec.BytesToString(bytes.Repeat([]byte{0x1}, 20))
	require.NoError(t, err)
	blob := encryptBlockList(t, recipient.Recipient(), blocked)

	testCases := []struct {
		name     string
		identity age.Identity
		expErr   bool
	}{
		{"non-validator ignores the list", nil, false},
		// A validator whose keyring key is missing or invalid still reports the decrypt failure.
		{"validator without a key fails to decrypt", noneIdentity{}, true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewProposalHandler(nil, tc.identity, addressCodec)
			err := h.SetBlockList(blob)
			if tc.expErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Empty(t, h.blocklist)
		})
	}
}

func TestBlockListFollowsCommittedState(t *testing.T) {
	identity, err := age.GenerateX25519Identity()
	require.NoError(t, err)

	testCases := []struct {
		name             string
		blockedAtHeight1 bool
		blockedAtHeight2 bool
		commitHeight2    bool // otherwise height 2 stays uncommitted, as in an aborted optimistic round
		expBlocked       bool
	}{
		{name: "uncommitted store is not applied", blockedAtHeight2: true},
		{name: "committed store is applied", blockedAtHeight2: true, commitHeight2: true, expBlocked: true},
		{name: "uncommitted clear keeps the committed list", blockedAtHeight1: true, expBlocked: true},
		{name: "committed clear empties the list", blockedAtHeight1: true, commitHeight2: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			admin := sdk.AccAddress(bytes.Repeat([]byte{0x2}, 20)).String()
			app := Setup(t, admin)
			h := app.blockProposalHandler
			h.Identity = identity
			blocked, err := h.addressCodec.BytesToString(bytes.Repeat([]byte{0x1}, 20))
			require.NoError(t, err)

			// Writes into the uncommitted block state only.
			runBlock := func(ctx sdk.Context, withBlocked bool) {
				list := encryptBlockList(t, identity.Recipient())
				if withBlocked {
					list = encryptBlockList(t, identity.Recipient(), blocked)
				}
				_, err := cronoskeeper.NewMsgServerImpl(app.CronosKeeper).StoreBlockList(ctx, cronostypes.NewMsgStoreBlockList(admin, list))
				require.NoError(t, err)
				_, err = app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: ctx.BlockHeight(), Time: ctx.BlockTime()})
				require.NoError(t, err)
			}

			// Height 1 reuses InitChain's finalize state; NewNextBlockContext would reset it.
			runBlock(app.NewContextLegacy(false, cmtproto.Header{Height: 1, Time: time.Unix(1, 0)}), tc.blockedAtHeight1)
			_, err = app.Commit()
			require.NoError(t, err)
			_, ok := h.blocklist[blocked]
			require.Equal(t, tc.blockedAtHeight1, ok)

			runBlock(app.NewNextBlockContext(cmtproto.Header{ChainID: TestAppChainID, Height: 2, Time: time.Unix(2, 0)}), tc.blockedAtHeight2)
			if tc.commitHeight2 {
				_, err = app.Commit()
				require.NoError(t, err)
			}

			_, ok = h.blocklist[blocked]
			require.Equal(t, tc.expBlocked, ok)
		})
	}
}

func TestProtoSizeForTx(t *testing.T) {
	for _, n := range []int{0, 1, 2, 127, 128, 129, 300, 16383, 16384, 16385, 70000} {
		bz := make([]byte, n)
		want := cmttypes.ComputeProtoSizeForTxs([]cmttypes.Tx{bz})
		got := cronosmempool.ProtoSizeForTx(bz)
		require.Equalf(t, want, got, "protoSizeForTx mismatch at len=%d", n)
	}
}
