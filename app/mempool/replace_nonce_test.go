package mempool_test

import (
	"maps"
	"math/big"
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	cronos "github.com/crypto-org-chain/cronos/app"
	cronosmempool "github.com/crypto-org-chain/cronos/app/mempool"
	evmtypes "github.com/evmos/ethermint/x/evm/types"
	"github.com/stretchr/testify/suite"

	"github.com/cosmos/cosmos-sdk/client"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkmempool "github.com/cosmos/cosmos-sdk/types/mempool"
)

// ReplaceNonceTestSuite checks that tx replacement keeps the pool and checkState nonces in step.
type ReplaceNonceTestSuite struct {
	suite.Suite
	f      *admissionFixture
	height int64
}

func TestReplaceNonceTestSuite(t *testing.T) {
	suite.Run(t, new(ReplaceNonceTestSuite))
}

func (s *ReplaceNonceTestSuite) setup(opts minimalOptionsMap) {
	all := minimalOptionsMap{cronos.FlagMempoolFeeBump: 10}
	maps.Copy(all, opts)
	s.f = setupAdmissionAppWithOpts(s.T(), 2, all)
	s.height = 1
	s.block() // the block after genesis has no fee market state to check fees against
}

func (s *ReplaceNonceTestSuite) sign(nonce uint64, tip int64) []byte {
	return s.f.signTransferAt(s.T(), &s.f.accounts[0], nonce, big.NewInt(10*tip), big.NewInt(tip))
}

func (s *ReplaceNonceTestSuite) batch(txs ...[]byte) []byte {
	txCfg := s.f.app.TxConfig()
	var (
		msgs []sdk.Msg
		gas  uint64
		fee  sdk.Coins
	)
	for _, bz := range txs {
		tx, err := txCfg.TxDecoder()(bz)
		s.Require().NoError(err)
		feeTx, ok := tx.(sdk.FeeTx)
		s.Require().True(ok)
		msgs = append(msgs, tx.GetMsgs()...)
		gas += feeTx.GetGas()
		fee = fee.Add(feeTx.GetFee()...)
	}
	return s.f.buildTransfer(s.T(), &s.f.accounts[0], 0, big.NewInt(1), big.NewInt(0), nil, func(b client.TxBuilder) {
		s.Require().NoError(b.SetMsgs(msgs...))
		b.SetGasLimit(gas)
		b.SetFeeAmount(fee)
	})
}

func (s *ReplaceNonceTestSuite) submit(bz []byte) (uint32, string) {
	if s.f.app.MempoolManager() != nil {
		resp, err := s.f.app.MempoolClient().InsertTx(bz)
		s.Require().NoError(err)
		return resp.Code, resp.RawLog
	}
	return s.checkTx(bz, abci.CheckTxType_New)
}

func (s *ReplaceNonceTestSuite) checkTx(bz []byte, typ abci.CheckTxType) (uint32, string) {
	resp, err := s.f.app.CheckTx(&abci.RequestCheckTx{Tx: bz, Type: typ})
	s.Require().NoError(err)
	return resp.Code, resp.Log
}

func (s *ReplaceNonceTestSuite) admit(bz []byte) {
	code, log := s.submit(bz)
	s.Require().Equal(abci.CodeTypeOK, code, log)
}

func (s *ReplaceNonceTestSuite) block(txs ...[]byte) {
	s.height++
	resp, err := s.f.app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: s.height, ProposerAddress: s.f.consAddress, Txs: txs})
	s.Require().NoError(err)
	for _, res := range resp.TxResults {
		s.Require().Equal(abci.CodeTypeOK, res.Code, res.Log)
	}
	_, err = s.f.app.Commit()
	s.Require().NoError(err)
}

func (s *ReplaceNonceTestSuite) TestUsedNonceWithoutRecheck() {
	testCases := []struct {
		name string
		opts minimalOptionsMap
	}{
		{"app mode", nil},
		{"flood mode", minimalOptionsMap{cronos.FlagMempoolType: ""}},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			opts := minimalOptionsMap{cronos.FlagMempoolRecheck: false}
			maps.Copy(opts, tc.opts)
			s.setup(opts)

			first, second := s.sign(0, 10e9), s.sign(1, 10e9)
			s.admit(first)
			s.admit(second)
			// The pool keys the batch by nonce 0, so the pooled tx at nonce 1 outlives the block.
			s.block(s.batch(first, second))
			s.Require().Equal(1, s.f.app.Mempool().CountTx())

			code, log := s.submit(s.sign(1, 20e9))
			s.Require().NotEqual(abci.CodeTypeOK, code)
			s.Require().Contains(log, "invalid nonce")
			s.admit(s.sign(2, 10e9))
		})
	}
}

func (s *ReplaceNonceTestSuite) TestReplaceWithoutRecheck() {
	for name, mempoolType := range map[string]string{"app mode": cronosmempool.TypeApp, "flood mode": ""} {
		s.Run(name, func() {
			s.setup(minimalOptionsMap{cronos.FlagMempoolRecheck: false, cronos.FlagMempoolType: mempoolType})
			s.admit(s.sign(0, 10e9))

			bumped := s.sign(0, 20e9)
			code, log := s.submit(bumped)
			s.Require().NotEqual(abci.CodeTypeOK, code)
			s.Require().Contains(log, "invalid nonce")

			s.block()
			s.admit(bumped)
			s.Require().Equal(1, s.f.app.Mempool().CountTx())
			s.requirePooledTip(0, 20e9)
		})
	}
}

func (s *ReplaceNonceTestSuite) requirePooledTip(nonce uint64, tip int64) {
	pool, ok := s.f.app.Mempool().(sdkmempool.TxLookupMempool)
	s.Require().True(ok)
	pooled, ok := pool.GetTx(sdk.AccAddress(s.f.accounts[0].Address.Bytes()).String(), nonce)
	s.Require().True(ok, "nonce %d", nonce)
	ethMsg, ok := pooled.GetMsgs()[0].(*evmtypes.MsgEthereumTx)
	s.Require().True(ok)
	s.Require().Equal(big.NewInt(tip), ethMsg.AsTransaction().GasTipCap())
}

func (s *ReplaceNonceTestSuite) TestFloodRecheck() {
	replacedCode := sdkmempool.ErrTxReplacement.ABCICode()
	bankSend := func() []byte { return s.f.signBankSend(s.T(), &s.f.accounts[1], s.f.accounts[1].Priv.PubKey()) }
	testCases := []struct {
		name     string
		admitted func() [][]byte
		expCodes []uint32
		expTips  []int64
	}{
		{
			"eth txs in nonce order",
			func() [][]byte { return [][]byte{s.sign(0, 10e9), s.sign(1, 10e9)} },
			[]uint32{0, 0},
			[]int64{10e9, 10e9},
		},
		{
			"replaced tx gives way to its replacement",
			func() [][]byte { return [][]byte{s.sign(0, 10e9), s.sign(0, 20e9), s.sign(1, 10e9)} },
			[]uint32{replacedCode, 0, 0},
			[]int64{20e9, 10e9},
		},
		{
			"replacement admitted after a later nonce",
			func() [][]byte { return [][]byte{s.sign(0, 10e9), s.sign(1, 10e9), s.sign(0, 20e9)} },
			[]uint32{replacedCode, 0, 0},
			[]int64{20e9, 10e9},
		},
		{
			"tx replaced twice",
			func() [][]byte { return [][]byte{s.sign(0, 10e9), s.sign(0, 20e9), s.sign(0, 40e9)} },
			[]uint32{replacedCode, replacedCode, 0},
			[]int64{40e9},
		},
		{
			"batch replaced by a single tx",
			func() [][]byte { return [][]byte{s.batch(s.sign(0, 10e9), s.sign(1, 10e9)), s.sign(0, 20e9)} },
			[]uint32{replacedCode, 0},
			[]int64{20e9},
		},
		{
			"cosmos tx",
			func() [][]byte { return [][]byte{bankSend()} },
			[]uint32{0},
			nil,
		},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.setup(minimalOptionsMap{cronos.FlagMempoolType: ""})
			txs := tc.admitted()
			for _, bz := range txs {
				s.admit(bz)
			}
			s.block()

			// CometBFT keeps replaced txs and rechecks in admission order.
			codes := make([]uint32, len(txs))
			for i, bz := range txs {
				codes[i], _ = s.checkTx(bz, abci.CheckTxType_Recheck)
			}
			s.Require().Equal(tc.expCodes, codes)

			for nonce, tip := range tc.expTips {
				s.requirePooledTip(uint64(nonce), tip)
			}
		})
	}
}

func (s *ReplaceNonceTestSuite) TestFloodRecheckEveryBlock() {
	s.setup(minimalOptionsMap{cronos.FlagMempoolType: ""})
	tx := s.sign(0, 10e9)
	s.admit(tx)

	s.block()
	code, log := s.checkTx(tx, abci.CheckTxType_Recheck)
	s.Require().Equal(abci.CodeTypeOK, code, log)

	s.block(tx)
	code, _ = s.checkTx(tx, abci.CheckTxType_Recheck)
	s.Require().NotEqual(abci.CodeTypeOK, code)
}
