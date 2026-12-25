package mempool

import (
	abci "github.com/cometbft/cometbft/abci/types"
	ethermintante "github.com/evmos/ethermint/ante"

	"cosmossdk.io/log/v2"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	sdkmempool "github.com/cosmos/cosmos-sdk/types/mempool"
)

// NewFloodCheckTxHandler is the default CheckTx, except that a recheck drops a replaced tx before the ante:
// CometBFT still holds that tx, and its ante would take the nonce its replacement needs.
func NewFloodCheckTxHandler(pool ethermintante.TxPool, signer sdkmempool.SignerExtractionAdapter, decode sdk.TxDecoder, logger log.Logger, trace bool) sdk.CheckTxHandler {
	return func(runTx sdk.RunTx, req *abci.RequestCheckTx) (resp *abci.ResponseCheckTx, _ error) {
		defer func() {
			if r := recover(); r != nil {
				resp = sdkerrors.ResponseCheckTxWithEvents(recoveredPanic(logger, panicPathCheckTx, r, "tx", txHash(req.Tx)), 0, 0, nil, trace)
			}
		}()

		var tx sdk.Tx // nil makes runTx decode
		if req.Type == abci.CheckTxType_Recheck {
			var err error
			if tx, err = decode(req.Tx); err != nil {
				return sdkerrors.ResponseCheckTxWithEvents(sdkerrors.ErrTxDecode.Wrap(err.Error()), 0, 0, nil, trace), nil
			}
			if replacedInPool(pool, signer, tx) {
				return sdkerrors.ResponseCheckTxWithEvents(sdkmempool.ErrTxReplacement, 0, 0, nil, trace), nil
			}
		}
		gasInfo, result, anteEvents, err := runTx(req.Tx, tx)
		return checkTxResponse(gasInfo, result, anteEvents, err, trace), nil
	}
}

// replacedInPool reports whether the pool holds another tx at an eth tx's key; only eth txs are replaceable.
func replacedInPool(pool ethermintante.TxPool, signer sdkmempool.SignerExtractionAdapter, tx sdk.Tx) bool {
	msgs := tx.GetMsgs()
	if len(msgs) == 0 {
		return false
	}
	if _, ok := ethTxHash(msgs[0]); !ok {
		return false
	}
	key := poolKeyOf(signer, tx)
	if !key.valid() {
		return false
	}
	pooled, ok := pool.GetTx(key.sender, key.nonce)
	return ok && !sameEthTxs(pooled, tx)
}
