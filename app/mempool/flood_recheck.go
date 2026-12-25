package mempool

import (
	abci "github.com/cometbft/cometbft/abci/types"
	ethermintante "github.com/evmos/ethermint/ante"
	evmtypes "github.com/evmos/ethermint/x/evm/types"

	"cosmossdk.io/log/v2"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	sdkmempool "github.com/cosmos/cosmos-sdk/types/mempool"
)

type recheckedTx struct {
	tx   sdk.Tx
	resp *abci.ResponseCheckTx
}

// FloodRechecker rechecks each pool key once per block. CometBFT keeps replaced txs and rechecks in
// admission order, so the first tx at a key rechecks the pooled one: later nonces depend on it.
type FloodRechecker struct {
	pool    ethermintante.TxPool
	signer  sdkmempool.SignerExtractionAdapter
	decoder sdk.TxDecoder
	encoder sdk.TxEncoder
	logger  log.Logger
	trace   bool

	// rechecked needs no lock: CometBFT holds its mempool lock from a commit until its recheck ends.
	rechecked map[poolKey]recheckedTx
}

func NewFloodRechecker(
	pool ethermintante.TxPool,
	signer sdkmempool.SignerExtractionAdapter,
	decoder sdk.TxDecoder,
	encoder sdk.TxEncoder,
	logger log.Logger,
	trace bool,
) *FloodRechecker {
	return &FloodRechecker{
		pool:      pool,
		signer:    signer,
		decoder:   decoder,
		encoder:   encoder,
		logger:    logger,
		trace:     trace,
		rechecked: make(map[poolKey]recheckedTx),
	}
}

// Reset must run on every commit, before the block's recheck.
func (r *FloodRechecker) Reset() { clear(r.rechecked) }

func (r *FloodRechecker) CheckTxHandler() sdk.CheckTxHandler {
	return func(runTx sdk.RunTx, req *abci.RequestCheckTx) (resp *abci.ResponseCheckTx, _ error) {
		defer func() {
			if p := recover(); p != nil {
				resp = r.errResponse(recoveredPanic(r.logger, panicPathCheckTx, p, "tx", txHash(req.Tx)))
			}
		}()

		if req.Type == abci.CheckTxType_Recheck {
			return r.recheck(runTx, req.Tx), nil
		}
		return r.run(runTx, req.Tx, nil), nil // nil makes runTx decode
	}
}

func (r *FloodRechecker) recheck(runTx sdk.RunTx, bz []byte) *abci.ResponseCheckTx {
	tx, err := r.decoder(bz)
	if err != nil {
		return r.errResponse(sdkerrors.ErrTxDecode.Wrap(err.Error()))
	}
	key := r.replaceableKey(tx)
	if !key.valid() {
		return r.run(runTx, bz, tx)
	}

	checked, ok := r.rechecked[key]
	if !ok {
		checked.tx = tx
		checkedBz := bz
		if pooled, found := r.pool.GetTx(key.sender, key.nonce); found && !sameEthTxs(pooled, tx) {
			checked.tx = pooled
			if checkedBz, err = r.encoder(pooled); err != nil {
				return r.errResponse(err)
			}
		}
		checked.resp = r.run(runTx, checkedBz, checked.tx)
		r.rechecked[key] = checked
	}
	if !sameEthTxs(checked.tx, tx) {
		return r.errResponse(sdkmempool.ErrTxReplacement)
	}
	return checked.resp
}

// replaceableKey is the zero key for a non-eth tx, which the pool never replaces.
func (r *FloodRechecker) replaceableKey(tx sdk.Tx) poolKey {
	msgs := tx.GetMsgs()
	if len(msgs) == 0 {
		return poolKey{}
	}
	if _, ok := msgs[0].(*evmtypes.MsgEthereumTx); !ok {
		return poolKey{}
	}
	return poolKeyOf(r.signer, tx)
}

func (r *FloodRechecker) run(runTx sdk.RunTx, bz []byte, tx sdk.Tx) *abci.ResponseCheckTx {
	gasInfo, result, anteEvents, err := runTx(bz, tx)
	return checkTxResponse(gasInfo, result, anteEvents, err, r.trace)
}

func (r *FloodRechecker) errResponse(err error) *abci.ResponseCheckTx {
	return sdkerrors.ResponseCheckTxWithEvents(err, 0, 0, nil, r.trace)
}
