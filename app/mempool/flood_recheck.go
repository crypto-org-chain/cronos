package mempool

import (
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/ethereum/go-ethereum/common"
	ethermintante "github.com/evmos/ethermint/ante"
	evmtypes "github.com/evmos/ethermint/x/evm/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	sdkmempool "github.com/cosmos/cosmos-sdk/types/mempool"
)

// NewFloodCheckTxHandler is the default CheckTx, except that a recheck drops a replaced tx before the ante:
// CometBFT still holds that tx, and its ante would take the nonce its replacement needs.
func NewFloodCheckTxHandler(pool ethermintante.TxPool, signer sdkmempool.SignerExtractionAdapter, decode sdk.TxDecoder, trace bool) sdk.CheckTxHandler {
	return func(runTx sdk.RunTx, req *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
		var tx sdk.Tx // nil makes runTx decode
		if req.Type == abci.CheckTxType_Recheck {
			var err error
			if tx, err = decode(req.Tx); err != nil {
				return sdkerrors.ResponseCheckTxWithEvents(err, 0, 0, nil, trace), nil
			}
			if replaced(pool, signer, tx) {
				return sdkerrors.ResponseCheckTxWithEvents(sdkmempool.ErrTxReplacement, 0, 0, nil, trace), nil
			}
		}
		gasInfo, result, anteEvents, err := runTx(req.Tx, tx)
		return checkTxResponse(gasInfo, result, anteEvents, err, trace), nil
	}
}

// replaced reports whether the pool holds another eth tx at tx's key; only eth txs are replaceable.
func replaced(pool ethermintante.TxPool, signer sdkmempool.SignerExtractionAdapter, tx sdk.Tx) bool {
	hash, ok := firstEthHash(tx)
	if !ok {
		return false
	}
	key := poolKeyOf(signer, tx)
	if !key.valid() {
		return false
	}
	pooled, ok := pool.GetTx(key.sender, key.nonce)
	if !ok {
		return false
	}
	pooledHash, ok := firstEthHash(pooled)
	return ok && pooledHash != hash
}

func firstEthHash(tx sdk.Tx) (common.Hash, bool) {
	msgs := tx.GetMsgs()
	if len(msgs) == 0 {
		return common.Hash{}, false
	}
	msg, ok := msgs[0].(*evmtypes.MsgEthereumTx)
	if !ok {
		return common.Hash{}, false
	}
	return msg.Hash(), true
}
