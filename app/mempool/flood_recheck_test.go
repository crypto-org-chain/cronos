package mempool

import (
	"errors"
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"cosmossdk.io/log/v2"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	sdkmempool "github.com/cosmos/cosmos-sdk/types/mempool"
)

type stubTxPool struct {
	getTx func(sender string, nonce uint64) (sdk.Tx, bool)
}

func (p stubTxPool) GetTx(sender string, nonce uint64) (sdk.Tx, bool) { return p.getTx(sender, nonce) }

func TestFloodCheckTxHandler(t *testing.T) {
	alice := common.Address{0xa1}
	tx := &multiMsgTx{msgs: []sdk.Msg{newEthMsg(alice, 5)}}
	signer := fakeSigner{m: map[sdk.Tx][]sdkmempool.SignerData{
		tx: {sdkmempool.NewSignerData(alice.Bytes(), 5)},
	}}
	errRunTx := errors.New("ran")

	testCases := []struct {
		name      string
		checkType abci.CheckTxType
		decodeErr error
		getTx     func(string, uint64) (sdk.Tx, bool)
		expErr    error
	}{
		{
			name:      "not in the pool",
			checkType: abci.CheckTxType_Recheck,
			getTx:     func(string, uint64) (sdk.Tx, bool) { return nil, false },
			expErr:    errRunTx,
		},
		{
			name:      "undecodable",
			checkType: abci.CheckTxType_Recheck,
			decodeErr: errors.New("bad bytes"),
			expErr:    sdkerrors.ErrTxDecode,
		},
		{
			name:      "panic",
			checkType: abci.CheckTxType_Recheck,
			getTx:     func(string, uint64) (sdk.Tx, bool) { panic("lookup") },
			expErr:    errRecoveredPanic,
		},
		{
			name:      "a new tx skips the lookup",
			checkType: abci.CheckTxType_New,
			getTx:     func(string, uint64) (sdk.Tx, bool) { panic("lookup") },
			expErr:    errRunTx,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			handler := NewFloodCheckTxHandler(stubTxPool{tc.getTx}, signer, func([]byte) (sdk.Tx, error) { return tx, tc.decodeErr }, log.NewNopLogger(), false)

			resp, err := handler(func([]byte, sdk.Tx) (sdk.GasInfo, *sdk.Result, []abci.Event, error) {
				return sdk.GasInfo{}, nil, nil, errRunTx
			}, &abci.RequestCheckTx{Tx: []byte("tx"), Type: tc.checkType})

			require.NoError(t, err)
			want := sdkerrors.ResponseCheckTxWithEvents(tc.expErr, 0, 0, nil, false)
			require.Equal(t, want.Code, resp.Code, resp.Log)
			require.Equal(t, want.Codespace, resp.Codespace)
		})
	}
}
