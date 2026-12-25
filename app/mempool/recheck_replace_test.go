package mempool

import (
	"context"
	"errors"
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/stretchr/testify/suite"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// seqRunner passes each nonce once, as the ante handler does against checkState.
type seqRunner struct {
	f        *recheckFixture
	seq      map[string]uint64
	ran      []int
	afterRun map[int]func()
}

func (r *seqRunner) RunTx(_ sdk.ExecMode, _ []byte, tx sdk.Tx, _ int, _ storetypes.MultiStore, _ map[string]any) (sdk.GasInfo, *sdk.Result, []abci.Event, error) {
	id := tx.(*ptrTx).id
	r.ran = append(r.ran, id)
	key := r.f.a.keyOf(tx)
	if r.seq[key.sender] != key.nonce {
		_ = r.f.pool.Remove(tx)
		return sdk.GasInfo{}, nil, nil, errors.New("invalid nonce")
	}
	r.seq[key.sender]++
	if after := r.afterRun[id]; after != nil {
		after()
	}
	return sdk.GasInfo{}, &sdk.Result{}, nil, nil
}

type RecheckReplaceTestSuite struct {
	suite.Suite
}

func TestRecheckReplaceTestSuite(t *testing.T) {
	suite.Run(t, new(RecheckReplaceTestSuite))
}

func (s *RecheckReplaceTestSuite) TestKeyRecheckedOnce() {
	const sender = "alice"
	testCases := []struct {
		name          string
		afterSnapshot []int         // replacements admitted before the recheck
		afterRun      map[int][]int // replacements admitted right after a tx's recheck
		expRan        []int
		expPooled     int
	}{
		{"replaced before the snapshot", nil, nil, []int{2}, 2},
		{"replaced again after the snapshot", []int{3}, nil, []int{3}, 3},
		{"replaced after its recheck", nil, map[int][]int{2: {3}}, []int{2}, 3},
		{"replaced after the snapshot and after its recheck", []int{3}, map[int][]int{3: {4}}, []int{3}, 4},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			f := newRecheckFixture()
			runner := &seqRunner{f: f, seq: map[string]uint64{}, afterRun: map[int]func(){}}
			f.a.runner = runner
			txs := map[int]*ptrTx{}
			admit := func(ids ...int) {
				for _, id := range ids {
					txs[id] = f.add(id, sender, 0, string(rune('a'+id)))
				}
			}
			for id, ids := range tc.afterRun {
				runner.afterRun[id] = func() { admit(ids...) }
			}

			admit(1, 2) // tx 1 is carried over from a capped cycle
			snapshot := PoolSnapshot(context.Background(), f.pool)
			admit(tc.afterSnapshot...)
			staged := map[string]struct{}{sdk.AccAddress(sender).String(): {}}
			f.a.runRecheck(f.a.selectTxs(snapshot, staged, 5, []sdk.Tx{txs[1]}))

			s.Require().Equal(tc.expRan, runner.ran)
			s.Require().Equal(1, f.pool.CountTx())
			s.Require().True(poolHas(f.pool, txs[tc.expPooled]))
		})
	}
}
