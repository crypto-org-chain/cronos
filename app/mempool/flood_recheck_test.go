package mempool

import (
	"errors"
	"strconv"
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/ethereum/go-ethereum/common"
	ethermintante "github.com/evmos/ethermint/ante"
	"github.com/stretchr/testify/suite"

	"cosmossdk.io/log/v2"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	sdkmempool "github.com/cosmos/cosmos-sdk/types/mempool"
)

type stubTxPool map[poolKey]sdk.Tx

func (p stubTxPool) GetTx(sender string, nonce uint64) (sdk.Tx, bool) {
	tx, ok := p[poolKey{sender, nonce}]
	return tx, ok
}

type panickingTxPool struct{}

func (panickingTxPool) GetTx(string, uint64) (sdk.Tx, bool) { panic("lookup") }

type FloodRecheckerTestSuite struct {
	suite.Suite
}

func TestFloodRecheckerTestSuite(t *testing.T) {
	suite.Run(t, new(FloodRecheckerTestSuite))
}

func (s *FloodRecheckerTestSuite) TestCheckTxHandler() {
	const (
		oldTx    = "old"
		bumpedTx = "bumped"
		cosmosTx = "cosmos"
	)
	alice := common.Address{0xa1}
	key := poolKey{sdk.AccAddress(alice.Bytes()).String(), 5}
	signers := []sdkmempool.SignerData{sdkmempool.NewSignerData(alice.Bytes(), 5)}
	bumpedMsg := newEthMsg(alice, 5)
	bumpedMsg.Raw = newEthMsg(alice, 6).Raw // another hash at the same key

	txs := map[string]sdk.Tx{
		oldTx:    &multiMsgTx{msgs: []sdk.Msg{newEthMsg(alice, 5)}},
		bumpedTx: &multiMsgTx{msgs: []sdk.Msg{bumpedMsg}},
		cosmosTx: &multiMsgTx{msgs: []sdk.Msg{nil}},
	}
	names := make(map[sdk.Tx]string, len(txs))
	signer := fakeSigner{m: make(map[sdk.Tx][]sdkmempool.SignerData, len(txs))}
	for name, tx := range txs {
		names[tx] = name
		signer.m[tx] = signers
	}
	decode := func(bz []byte) (sdk.Tx, error) {
		if tx, ok := txs[string(bz)]; ok {
			return tx, nil
		}
		return nil, errors.New("bad bytes")
	}
	encode := func(tx sdk.Tx) ([]byte, error) { return []byte(names[tx]), nil }
	errAnte := errors.New("ante")

	testCases := []struct {
		name    string
		pooled  string
		pool    ethermintante.TxPool // overrides pooled
		newTx   bool
		failing string
		reqs    []string
		expRun  []string
		expErrs []error
	}{
		{
			name:    "pooled tx",
			pooled:  oldTx,
			reqs:    []string{oldTx},
			expRun:  []string{oldTx},
			expErrs: []error{nil},
		},
		{
			name:    "replaced tx rechecks its replacement once",
			pooled:  bumpedTx,
			reqs:    []string{oldTx, bumpedTx},
			expRun:  []string{bumpedTx},
			expErrs: []error{sdkmempool.ErrTxReplacement, nil},
		},
		{
			name:    "replacement listed first",
			pooled:  bumpedTx,
			reqs:    []string{bumpedTx, oldTx},
			expRun:  []string{bumpedTx},
			expErrs: []error{nil, sdkmempool.ErrTxReplacement},
		},
		{
			name:    "failing replacement",
			pooled:  bumpedTx,
			failing: bumpedTx,
			reqs:    []string{oldTx, bumpedTx},
			expRun:  []string{bumpedTx},
			expErrs: []error{sdkmempool.ErrTxReplacement, errAnte},
		},
		{
			name:    "not in the pool",
			reqs:    []string{oldTx, bumpedTx},
			expRun:  []string{oldTx},
			expErrs: []error{nil, sdkmempool.ErrTxReplacement},
		},
		{
			name:    "cosmos tx skips the lookup",
			pool:    panickingTxPool{},
			reqs:    []string{cosmosTx, cosmosTx},
			expRun:  []string{cosmosTx, cosmosTx},
			expErrs: []error{nil, nil},
		},
		{
			name:    "new tx skips the lookup",
			pool:    panickingTxPool{},
			newTx:   true,
			reqs:    []string{oldTx},
			expRun:  []string{oldTx},
			expErrs: []error{nil},
		},
		{
			name:    "undecodable",
			reqs:    []string{"garbage"},
			expErrs: []error{sdkerrors.ErrTxDecode},
		},
		{
			name:    "panic",
			pool:    panickingTxPool{},
			reqs:    []string{oldTx},
			expErrs: []error{errRecoveredPanic},
		},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			pooled := stubTxPool{}
			if tc.pooled != "" {
				pooled[key] = txs[tc.pooled]
			}
			if tc.pool == nil {
				tc.pool = pooled
			}
			checkType := abci.CheckTxType_Recheck
			if tc.newTx {
				checkType = abci.CheckTxType_New
			}
			var ran []string
			runTx := func(bz []byte, _ sdk.Tx) (sdk.GasInfo, *sdk.Result, []abci.Event, error) {
				ran = append(ran, string(bz))
				if string(bz) == tc.failing {
					delete(pooled, key) // as baseapp does
					return sdk.GasInfo{}, nil, nil, errAnte
				}
				return sdk.GasInfo{}, &sdk.Result{}, nil, nil
			}
			handler := NewFloodRechecker(tc.pool, signer, decode, encode, log.NewNopLogger(), false).CheckTxHandler()

			for i, name := range tc.reqs {
				resp, err := handler(runTx, &abci.RequestCheckTx{Tx: []byte(name), Type: checkType})
				s.Require().NoError(err)
				want := &abci.ResponseCheckTx{}
				if tc.expErrs[i] != nil {
					want = sdkerrors.ResponseCheckTxWithEvents(tc.expErrs[i], 0, 0, nil, false)
				}
				s.Require().Equal(want.Code, resp.Code, "%s: %s", name, resp.Log)
				s.Require().Equal(want.Codespace, resp.Codespace, name)
			}
			s.Require().Equal(tc.expRun, ran)
		})
	}
}

func BenchmarkFloodRecheck(b *testing.B) {
	const count = 5000
	txs := make([]sdk.Tx, count)
	reqs := make([]*abci.RequestCheckTx, count)
	pool := make(stubTxPool, count)
	signer := fakeSigner{m: make(map[sdk.Tx][]sdkmempool.SignerData, count)}
	alice := common.Address{0xa1}
	for i := range txs {
		nonce := uint64(i)
		txs[i] = &multiMsgTx{msgs: []sdk.Msg{newEthMsg(alice, nonce)}}
		reqs[i] = &abci.RequestCheckTx{Tx: []byte(strconv.Itoa(i)), Type: abci.CheckTxType_Recheck}
		pool[poolKey{sdk.AccAddress(alice.Bytes()).String(), nonce}] = txs[i]
		signer.m[txs[i]] = []sdkmempool.SignerData{sdkmempool.NewSignerData(alice.Bytes(), nonce)}
	}
	decode := func(bz []byte) (sdk.Tx, error) {
		i, err := strconv.Atoi(string(bz))
		return txs[i], err
	}
	runTx := func([]byte, sdk.Tx) (sdk.GasInfo, *sdk.Result, []abci.Event, error) {
		return sdk.GasInfo{}, &sdk.Result{}, nil, nil
	}
	rechecker := NewFloodRechecker(pool, signer, decode, noopEncoder, log.NewNopLogger(), false)
	handler := rechecker.CheckTxHandler()

	b.ReportAllocs()
	for b.Loop() {
		rechecker.Reset()
		for _, req := range reqs {
			if resp, err := handler(runTx, req); err != nil || resp.Code != abci.CodeTypeOK {
				b.Fatal(resp, err)
			}
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*count), "ns/tx")
}
