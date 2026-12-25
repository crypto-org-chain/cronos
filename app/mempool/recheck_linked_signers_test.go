package mempool

import (
	"strconv"
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/suite"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	sdkmempool "github.com/cosmos/cosmos-sdk/types/mempool"
)

// allSignersRunner checks and advances every signer's sequence, not only the first signer's.
type allSignersRunner struct {
	signer fakeSigner
	next   map[string]uint64
}

func (r *allSignersRunner) RunTx(_ sdk.ExecMode, _ []byte, tx sdk.Tx, _ int, _ storetypes.MultiStore, _ map[string]any) (sdk.GasInfo, *sdk.Result, []abci.Event, error) {
	sigs := r.signer.m[tx]
	for _, sig := range sigs {
		if r.next[sig.Signer.String()] != sig.Sequence {
			return sdk.GasInfo{}, nil, nil, sdkerrors.ErrWrongSequence
		}
	}
	for _, sig := range sigs {
		r.next[sig.Signer.String()]++
	}
	return sdk.GasInfo{}, &sdk.Result{}, nil, nil
}

type LinkedSignersTestSuite struct {
	suite.Suite
}

func TestLinkedSignersTestSuite(t *testing.T) {
	suite.Run(t, new(LinkedSignersTestSuite))
}

func (s *LinkedSignersTestSuite) TestRecheckOrder() {
	alice, bob, carol, dave := sdk.AccAddress("alice"), sdk.AccAddress("bob"), sdk.AccAddress("carol"), sdk.AccAddress("dave")
	at := sdkmempool.NewSignerData
	type signers = []sdkmempool.SignerData

	testCases := []struct {
		name  string
		nonce uint64    // every signer's next nonce
		txs   []signers // highest priority first
		carry []int     // txs carried over from the last cycle, in this order
		want  []int     // txs still pooled
	}{
		{
			name: "shared tx after the co-signer's lower nonce",
			txs:  []signers{{at(alice, 0)}, {at(bob, 0)}, {at(alice, 1), at(bob, 1)}},
			want: []int{0, 1, 2},
		},
		{
			name: "signers linked through a third one",
			txs: []signers{
				{at(alice, 0)},
				{at(bob, 0)},
				{at(carol, 0)},
				{at(alice, 1), at(bob, 1)},
				{at(bob, 2), at(carol, 1)},
				{at(alice, 2), at(carol, 2)},
			},
			want: []int{0, 1, 2, 3, 4, 5},
		},
		{
			name:  "carry out of nonce order",
			txs:   []signers{{at(alice, 0)}, {at(alice, 1)}, {at(bob, 0)}, {at(alice, 2), at(bob, 1)}},
			carry: []int{1, 0, 2, 3},
			want:  []int{0, 1, 2, 3},
		},
		{
			name: "shared txs ahead of their co-signer's lower nonces",
			txs: []signers{
				{at(alice, 0), at(carol, 0)},
				{at(carol, 1)},
				{at(carol, 2), at(alice, 2)},
				{at(alice, 1)},
				{at(carol, 3)},
			},
			want: []int{0, 1, 2, 3, 4},
		},
		{
			name: "txs that wait on each other",
			txs: []signers{
				{at(alice, 1), at(bob, 2)},
				{at(bob, 1), at(alice, 2)},
				{at(alice, 0)},
				{at(bob, 0)},
			},
			want: []int{2, 3},
		},
		{
			name: "shared txs in a cycle leave a signer's own txs",
			txs: []signers{
				{at(bob, 0)},
				{at(bob, 1)},
				{at(bob, 2)},
				{at(bob, 3)},
				{at(bob, 4)},
				{at(alice, 0), at(bob, 4)},
				{at(alice, 1), at(bob, 1)},
			},
			want: []int{0, 1, 2, 3, 4},
		},
		{
			name: "shared tx that closes a cycle goes after a signer's own txs",
			txs:  []signers{{at(bob, 1), at(alice, 0)}, {at(alice, 1)}, {at(alice, 0)}, {at(bob, 0), at(alice, 1)}},
			want: []int{1, 2},
		},
		{
			name:  "shared tx in a cycle with a stale one goes after a signer's own tx",
			nonce: 1,
			txs:   []signers{{at(alice, 0), at(bob, 5)}, {at(alice, 1), at(bob, 1)}, {at(bob, 1)}},
			want:  []int{2},
		},
		{
			name: "own tx goes before a shared one at the same nonce",
			txs:  []signers{{at(alice, 0), at(bob, 1)}, {at(bob, 0)}, {at(bob, 1)}, {at(bob, 2)}},
			want: []int{1, 2, 3},
		},
		{
			name: "shared txs at the same nonce don't wait on each other",
			txs:  []signers{{at(dave, 0), at(carol, 1)}, {at(carol, 0), at(dave, 0)}, {at(carol, 1)}},
			want: []int{1, 2},
		},
		{
			name: "a failure leaves the other signers' txs",
			txs:  []signers{{at(alice, 5)}, {at(bob, 0)}, {at(alice, 6), at(bob, 1)}, {at(dave, 0)}},
			want: []int{1, 3},
		},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			f := newRecheckFixture()
			next := map[string]uint64{}
			for _, signer := range []sdk.AccAddress{alice, bob, carol, dave} {
				next[signer.String()] = tc.nonce
			}
			f.a.exec.runner = &allSignersRunner{signer: f.signer, next: next}
			txs := make([]sdk.Tx, len(tc.txs))
			staged := map[string]struct{}{}
			for i, sigs := range tc.txs {
				tx := &ptrTx{id: i}
				f.signer.m[tx] = sigs
				ctx := sdk.Context{}.WithPriority(int64(len(tc.txs) - i))
				s.Require().NoError(f.pool.Insert(ctx, tx, sdkmempool.InsertOption{}))
				f.enc.Set(tx, []byte(strconv.Itoa(i)))
				txs[i] = tx
				for _, sig := range sigs {
					staged[sig.Signer.String()] = struct{}{}
				}
			}
			for _, i := range tc.carry {
				f.a.sched.deferred = append(f.a.sched.deferred, txs[i])
			}
			f.a.sched.recheckSenders = staged

			f.a.RecheckTxs()

			var got []int
			for i, tx := range txs {
				if poolHas(f.pool, tx) {
					got = append(got, i)
				}
			}
			s.Require().Equal(tc.want, got)
		})
	}
}

func (s *LinkedSignersTestSuite) TestUnlinkedGroupsStayApart() {
	alice, bob, carol, dave := sdk.AccAddress("alice"), sdk.AccAddress("bob"), sdk.AccAddress("carol"), sdk.AccAddress("dave")
	f := newRecheckFixture()
	groups := f.a.sched.groupCandidates([]sdk.Tx{
		f.insert(1, carol, 0),
		f.insert(2, alice, 0, bob),
		f.insert(3, dave, 0),
		f.insert(4, bob, 1),
		f.insert(5, carol, 1),
	})

	cascadable := make([]bool, len(groups))
	for i, g := range groups {
		cascadable[i] = g.cascadable
	}
	s.Require().Equal([][]int{{1, 5}, {2, 4}, {3}}, s.groupIDs(groups))
	s.Require().Equal([]bool{true, false, true}, cascadable)
}

func (s *LinkedSignersTestSuite) groupIDs(groups []recheckGroup) [][]int {
	ids := make([][]int, len(groups))
	for i, g := range groups {
		for _, tx := range candidateTxs(g.txs) {
			ptr, ok := tx.(*ptrTx)
			s.Require().True(ok)
			ids[i] = append(ids[i], ptr.id)
		}
	}
	return ids
}

func (s *LinkedSignersTestSuite) TestCapKeepsLinkedGroupWhole() {
	alice, bob, carol := sdk.AccAddress("alice"), sdk.AccAddress("bob"), sdk.AccAddress("carol")
	testCases := []struct {
		name  string
		order []int
		run   [][]int
		carry []int
	}{
		{"first group runs whole", []int{1, 2, 3, 4}, [][]int{{1, 2, 3}}, []int{4}},
		{"later group is carried whole", []int{4, 1, 2, 3}, [][]int{{4}}, []int{1, 2, 3}},
	}
	for _, tc := range testCases {
		s.Run(tc.name, func() {
			f := newRecheckFixture()
			txs := map[int]sdk.Tx{
				1: f.insert(1, alice, 0),
				2: f.insert(2, bob, 0),
				3: f.insert(3, alice, 1, bob),
				4: f.insert(4, carol, 0),
			}
			f.signer.m[txs[3]] = []sdkmempool.SignerData{sdkmempool.NewSignerData(alice, 1), sdkmempool.NewSignerData(bob, 1)}
			candidates := make([]sdk.Tx, len(tc.order))
			for i, id := range tc.order {
				candidates[i] = txs[id]
			}
			f.a.sched.maxRecheckBatch = 2

			groups := f.a.sched.capRecheckGroups(f.a.sched.groupCandidates(candidates))
			s.Require().Equal(tc.run, s.groupIDs(groups))

			carry := f.a.sched.groupCandidates(f.a.sched.deferred)
			s.Require().Len(carry, 1)
			s.Require().Equal([][]int{tc.carry}, s.groupIDs(carry))
		})
	}
}

func (s *LinkedSignersTestSuite) TestDroppedTxStaysOutOfLinkedGroup() {
	alice, bob := sdk.AccAddress("alice"), sdk.AccAddress("bob")
	f := newRecheckFixture()
	first, dropped, shared := f.insert(1, bob, 0), f.insert(2, bob, 1), f.insert(3, alice, 0, bob)
	f.a.exec.txEncoder = func(tx sdk.Tx) ([]byte, error) {
		if tx == dropped {
			return nil, sdkerrors.ErrTxDecode
		}
		return []byte("tx"), nil
	}

	groups := f.a.sched.groupCandidates([]sdk.Tx{first, dropped, shared})

	s.Require().Equal([][]int{{1, 3}}, s.groupIDs(groups))
	s.Require().False(groups[0].cascadable)
}

func (s *LinkedSignersTestSuite) TestBatchEthTxAfterCoSendersLowerNonce() {
	alice, bob := common.Address{0xa1}, common.Address{0xb0}
	f := newRecheckFixture()
	batch, lower := ethBatch([]common.Address{alice, bob}, []uint64{0, 1}), newEthTx(bob, 0)
	f.addEth(batch, alice, 0, "batch")
	f.addEth(lower, bob, 0, "bob-0")

	groups := f.a.sched.groupCandidates([]sdk.Tx{batch, lower})

	s.Require().Len(groups, 1)
	s.Require().Equal([]sdk.Tx{lower, batch}, candidateTxs(groups[0].txs))
}

func BenchmarkSortByNonces(b *testing.B) {
	const n = 5000
	keys := []string{"alice", "bob", "carol", "dave"}
	next := make([]uint64, len(keys))
	chain := make([]recheckCandidate, n)
	for i := range chain {
		x, y := i%len(keys), (i+1)%len(keys)
		chain[n-1-i] = recheckCandidate{nonces: []signerNonce{{keys[x], next[x]}, {keys[y], next[y]}}}
		next[x]++
		next[y]++
	}
	b.ReportAllocs()
	for b.Loop() {
		sortByNonces(chain)
	}
}
