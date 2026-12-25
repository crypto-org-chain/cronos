package mempool

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	antecache "github.com/evmos/ethermint/ante/cache"
	evmtypes "github.com/evmos/ethermint/x/evm/types"

	errorsmod "cosmossdk.io/errors"

	"github.com/cosmos/cosmos-sdk/telemetry"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	sdkmempool "github.com/cosmos/cosmos-sdk/types/mempool"
)

// recheckScheduler is the recheck half of the app mempool: it stages the senders
// each block touched, picks which pending txs to re-validate, and evicts the ones
// the new state invalidated.
type recheckScheduler struct {
	exec  *txExec
	mpool sdkmempool.Mempool
	// signer must key every pooled tx by the same address strings as the pool's adapter.
	signer sdkmempool.SignerExtractionAdapter
	// maxRecheckBatch softly caps RunTx(ReCheck) calls per cycle, splitting only
	// between groups (see recheckGroup). 0 = unlimited.
	maxRecheckBatch int
	// stagingMu guards the staging fields, apart from the gate so FinalizeBlock
	// staging never waits on a recheck chunk.
	stagingMu sync.Mutex
	// recheckSenders accumulates senders awaiting recheck across blocks until drained.
	recheckSenders map[string]struct{}
	// deferred front-loads capRecheckGroups' overflow next cycle. Ordering hint
	// only: re-staging those senders is what guarantees a re-pick after a fee bump.
	deferred            []sdk.Tx
	lastCommittedHeight int64
	// arrival is the height each pooled tx was first seen, for TTL eviction; guarded by recheckMu.
	arrival map[sdk.Tx]int64
	// ttlNumBlocks evicts txs older than this many blocks by arrival height; 0 = off.
	ttlNumBlocks int64

	recheckMu sync.Mutex // serializes RecheckTxs; lock order recheckMu > exec.gate > stagingMu
	// worker is zero in tests (newManager), so triggerRecheck runs inline.
	worker recheckWorker
	// recheckDisabled mirrors mempool.recheck=false, TTL and expiry eviction included.
	recheckDisabled bool
	// anteCache is ethermint's (sender, nonce) cache. evict drops a tx's entries so
	// a resubmit after a cascade or TTL eviction can't skip nonce verification.
	anteCache *antecache.AnteCache
}

// recheckDecodingEnabled reports whether sender decoding/bookkeeping should run.
func (s *recheckScheduler) recheckDecodingEnabled() bool {
	return !s.recheckDisabled && s.signer != nil && s.exec.decoder != nil
}

// stageSkippedSenders stages the senders of proposal-gate-rejected txs, leaving the height.
func (s *recheckScheduler) stageSkippedSenders(txs [][]byte) {
	if !s.recheckDecodingEnabled() || len(txs) == 0 {
		return
	}
	s.stageSenders(s.decodedSignerSet(txs))
}

// decodedSignerSet decodes txs and collects their signers. Guarded per tx since
// FinalizeBlock stages unvalidated block txs outside any recover; a panicking tx
// (e.g. one with no fee, which the decoder accepts) is skipped.
func (s *recheckScheduler) decodedSignerSet(txs [][]byte) map[string]struct{} {
	senders := make(map[string]struct{}, len(txs))
	for _, bz := range txs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					logRecoveredPanic(s.exec.logger, panicPathStageTx, r, "tx", txHash(bz))
				}
			}()
			if tx, err := s.exec.decoder(bz); err == nil { // non-sdk txs (e.g. vote extensions) have no mempool entry
				s.addSigners(senders, tx)
			}
		}()
	}
	return senders
}

func (s *recheckScheduler) addSigners(senders map[string]struct{}, tx sdk.Tx) {
	for _, n := range s.nonces(tx) {
		senders[n.signer] = struct{}{}
	}
}

// stageSenders merges senders into staging, leaving height and deferred alone.
func (s *recheckScheduler) stageSenders(senders map[string]struct{}) {
	if len(senders) == 0 {
		return
	}
	s.stagingMu.Lock()
	s.mergeRecheckSenders(senders)
	s.stagingMu.Unlock()
}

// mergeRecheckSenders merges rather than overwrites, so undrained senders survive. Caller holds stagingMu.
func (s *recheckScheduler) mergeRecheckSenders(senders map[string]struct{}) {
	if s.recheckSenders == nil {
		s.recheckSenders = senders
	} else {
		maps.Copy(s.recheckSenders, senders)
	}
}

// stageRecheckSenders stages the block's height and senders for the next recheck.
func (s *recheckScheduler) stageRecheckSenders(height int64, txs [][]byte) {
	s.exec.pending.invalidate()

	// Decode unlocked; publish height and senders together.
	var senders map[string]struct{}
	if s.recheckDecodingEnabled() {
		senders = s.decodedSignerSet(txs)
	}

	s.stagingMu.Lock()
	s.lastCommittedHeight = height
	s.mergeRecheckSenders(senders)
	s.stagingMu.Unlock()
}

// triggerRecheck schedules an async recheck. Call only from App.Commit.
func (s *recheckScheduler) triggerRecheck() {
	if s.worker.trigger == nil {
		s.RecheckTxs()
		return
	}
	s.worker.recheck()
}

// RecheckTxs evicts pool txs invalidated by the last block.
func (s *recheckScheduler) RecheckTxs() {
	if s.mpool == nil || s.recheckDisabled {
		return
	}
	s.recheckMu.Lock() // lock order: see the recheckMu field comment
	defer s.recheckMu.Unlock()
	commitSeq, work := s.pinAndDrain()
	// Nothing to scan before the first block.
	if len(work.senders) == 0 && len(work.deferred) == 0 && work.height == 0 {
		return
	}
	// A panic here would crash the node and, on the worker, skip close(ready).
	defer func() {
		if r := recover(); r != nil {
			s.restoreStaging(work)
			s.exec.pending.invalidate() // evictions before the panic must reach pending queries
			logRecoveredPanic(s.exec.logger, panicPathRecheck, r)
		}
	}()

	snapshot := PoolSnapshot(context.Background(), s.mpool)
	candidates := s.selectTxs(snapshot, work)
	s.runRecheck(s.capRecheckGroups(s.groupCandidates(candidates)), commitSeq)

	s.exec.pending.invalidate()
	telemetry.SetGauge(float32(s.mpool.CountTx()), "cronos", "mempool", "pool", "size")
}

// stagedWork is one drain of the staging fields.
type stagedWork struct {
	senders  map[string]struct{}
	height   int64
	deferred []sdk.Tx
}

// pinAndDrain reads the gate's commit count and drains staging under one gate
// hold, or a Commit between them goes undetected.
func (s *recheckScheduler) pinAndDrain() (commitSeq uint64, work stagedWork) {
	s.exec.gate.lock()
	defer s.exec.gate.unlock()
	return s.exec.gate.commits, s.drainStaging()
}

// drainStaging atomically takes and clears the staged senders, height, and carry.
func (s *recheckScheduler) drainStaging() stagedWork {
	s.stagingMu.Lock()
	defer s.stagingMu.Unlock()
	work := stagedWork{senders: s.recheckSenders, height: s.lastCommittedHeight, deferred: s.deferred}
	s.recheckSenders = nil
	s.deferred = nil
	return work
}

// restoreStaging puts drained work back after an aborted cycle so the next cycle retries it.
func (s *recheckScheduler) restoreStaging(work stagedWork) {
	s.stagingMu.Lock()
	defer s.stagingMu.Unlock()
	s.mergeRecheckSenders(work.senders)
	if s.deferred == nil {
		s.deferred = work.deferred
	}
}

// selectTxs evicts expired txs and returns the candidates to recheck.
func (s *recheckScheduler) selectTxs(snapshot []sdk.Tx, work stagedWork) []sdk.Tx {
	recheckSenders, height, deferred := work.senders, work.height, work.deferred
	// deferredLive: carried-over tx -> still in pool. Sized to the small carry; nil if none.
	var deferredLive map[sdk.Tx]bool
	if len(deferred) > 0 {
		deferredLive = make(map[sdk.Tx]bool, len(deferred))
		for _, tx := range deferred {
			deferredLive[tx] = false
		}
	}

	var expiredEvicted, ttlEvicted int
	// Rebuild arrival from this cycle's snapshot so txs gone from the pool fall out.
	var newArrival map[sdk.Tx]int64
	if s.ttlNumBlocks > 0 {
		newArrival = make(map[sdk.Tx]int64, len(snapshot))
	}

	// Pass 1: evictions. An evicted tx's sender is rechecked, since its higher nonces are now gapped.
	var evictedSet map[sdk.Tx]struct{} // nil until first eviction; nil-map read is safe
	// Wall clock is fine here: eviction is node-local, and the ante re-checks a
	// tx's timeout against block time before it can land in a block.
	now := time.Now()
	for _, tx := range snapshot {
		evictedPoison := s.guardRecheckTx(tx, func() {
			if txTimedout(tx, height, now) {
				evictedSet, recheckSenders = s.evictForRecheck(tx, evictedSet, recheckSenders)
				expiredEvicted++
				return
			}
			if s.ttlNumBlocks > 0 {
				arrived, expired := txTTLExpired(s.arrival, tx, height, s.ttlNumBlocks)
				if expired {
					evictedSet, recheckSenders = s.evictForRecheck(tx, evictedSet, recheckSenders)
					ttlEvicted++
					return
				}
				newArrival[tx] = arrived
			}
		})
		if evictedPoison {
			evictedSet = markEvicted(evictedSet, tx)
		}
	}
	s.arrival = newArrival
	if expiredEvicted > 0 {
		telemetry.IncrCounter(float32(expiredEvicted), "cronos", "mempool", "recheck", "expired")
	}
	if ttlEvicted > 0 {
		telemetry.IncrCounter(float32(ttlEvicted), "cronos", "mempool", "recheck", "ttl_expired")
	}

	// Pass 2: candidate selection over surviving (non-evicted) txs.
	var candidates []sdk.Tx
	for _, tx := range snapshot {
		if _, wasEvicted := evictedSet[tx]; wasEvicted {
			continue
		}
		if deferredLive != nil {
			if _, isDeferred := deferredLive[tx]; isDeferred {
				deferredLive[tx] = true
			}
		}
		if len(recheckSenders) == 0 {
			continue
		}
		var nonces []signerNonce
		if s.guardRecheckTx(tx, func() { nonces = s.nonces(tx) }) {
			delete(deferredLive, tx) // evicted, so don't recheck it as carry
			continue
		}
		for _, n := range nonces {
			if _, ok := recheckSenders[n.signer]; ok {
				candidates = append(candidates, tx)
				break
			}
		}
	}

	if len(deferred) == 0 {
		return candidates
	}
	// Front-load the carry, or capRecheckGroups re-takes the same priority prefix and starves the tail.
	ordered := make([]sdk.Tx, 0, len(deferred)+len(candidates))
	for _, tx := range deferred {
		if deferredLive[tx] {
			ordered = append(ordered, tx) // skip txs included/evicted since carry
		}
	}
	for _, tx := range candidates {
		if _, isDeferred := deferredLive[tx]; isDeferred {
			continue // this tx is already in the deferred carry; avoid double recheck
		}
		ordered = append(ordered, tx)
	}
	return ordered
}

// evictForRecheck evicts tx and stages its signers; maps are allocated lazily.
func (s *recheckScheduler) evictForRecheck(tx sdk.Tx, evictedSet map[sdk.Tx]struct{}, recheckSenders map[string]struct{}) (map[sdk.Tx]struct{}, map[string]struct{}) {
	s.evict(tx)
	evictedSet = markEvicted(evictedSet, tx)
	if recheckSenders == nil {
		recheckSenders = make(map[string]struct{})
	}
	s.addSigners(recheckSenders, tx)
	return evictedSet, recheckSenders
}

func markEvicted(evictedSet map[sdk.Tx]struct{}, tx sdk.Tx) map[sdk.Tx]struct{} {
	if evictedSet == nil {
		evictedSet = make(map[sdk.Tx]struct{})
	}
	evictedSet[tx] = struct{}{}
	return evictedSet
}

// guardRecheckTx evicts tx if step panics, so one poison tx can't stall every cycle.
func (s *recheckScheduler) guardRecheckTx(tx sdk.Tx, step func()) (panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			logRecoveredPanic(s.exec.logger, panicPathRecheckTx, r)
			s.evictPoisonTx(tx)
			panicked = true
		}
	}()
	step()
	return false
}

// evictPoisonTx may panic on the same tx methods; the tx then stays pooled and is guarded next cycle.
func (s *recheckScheduler) evictPoisonTx(tx sdk.Tx) {
	defer func() {
		if r := recover(); r != nil {
			logRecoveredPanic(s.exec.logger, panicPathRecheckTx, r, "evict_failed", true)
		}
	}()
	s.evict(tx)
}

// capRecheckGroups carries whole groups past maxRecheckBatch into deferred; the
// first group always runs. The carried senders are re-staged too: deferred is
// keyed on tx identity, so a fee bump would drop out of it and its tail would
// fail as a false gap.
func (s *recheckScheduler) capRecheckGroups(groups []recheckGroup) []recheckGroup {
	if s.maxRecheckBatch <= 0 {
		return groups
	}
	count := 0
	for i, g := range groups {
		if count > 0 && count+len(g.txs) > s.maxRecheckBatch {
			carry := unreachedTxs(groups[i:])
			s.stagingMu.Lock()
			s.deferred = carry
			s.stagingMu.Unlock()
			s.restageSenders(carry)
			return groups[:i]
		}
		count += len(g.txs)
	}
	return groups
}

// recheckCandidate keeps the first signer's nonce, which tells a gap from a
// stale nonce. nonces is set if tx takes more than that one or its group is merged.
type recheckCandidate struct {
	tx     sdk.Tx
	bz     []byte
	seq    uint64
	nonces []signerNonce
}

// signerNonce is a nonce that a tx takes from signer.
type signerNonce struct {
	signer string
	seq    uint64
}

// recheckGroup holds one signer's candidates sorted by seq, or those of linked
// signers in mergeLinked's order. cascadable is false unless they are one signer's
// whole ascending-nonce view, since the cascade rule assumes the next expected
// nonce is lastOK+1.
type recheckGroup struct {
	key        string
	txs        []recheckCandidate
	cascadable bool
}

// runRecheck runs the groups one at a time. Once a Commit runs after commitSeq
// it re-stages the rest: run on the reset checkState, they would re-apply
// nonces that the Commit's own recheck then rejects as stale.
func (s *recheckScheduler) runRecheck(groups []recheckGroup, commitSeq uint64) {
	var evicted, cascaded, restaged int
	for i, g := range groups {
		e, c, r := s.runGroup(g, commitSeq)
		evicted += e
		cascaded += c
		if r > 0 {
			rest := unreachedTxs(groups[i+1:])
			s.restageSenders(rest)
			restaged = r + len(rest)
			break
		}
	}
	if evicted > 0 {
		telemetry.IncrCounter(float32(evicted), "cronos", "mempool", "recheck", "evicted")
	}
	if cascaded > 0 {
		telemetry.IncrCounter(float32(cascaded), "cronos", "mempool", "recheck", "cascade_evicted")
	}
	if restaged > 0 {
		telemetry.IncrCounter(float32(restaged), "cronos", "mempool", "recheck", "restaged")
	}
}

// groupCandidates buckets candidates by first signer, the one the pool orders
// by, keeping first-appearance (priority) order across groups for
// capRecheckGroups. Each signer's txs are sorted by seq since the carry can
// arrive out of order, then linked signers' groups are merged. Encoding happens
// here, outside the gate.
func (s *recheckScheduler) groupCandidates(candidates []sdk.Tx) []recheckGroup {
	var groups []recheckGroup
	index := make(map[string]int)
	links := make(signerLinks)
	for _, tx := range candidates {
		var g *recheckGroup
		evictedPoison := s.guardRecheckTx(tx, func() {
			nonces := s.nonces(tx)
			var first signerNonce
			if len(nonces) > 0 {
				first = nonces[0]
			}
			gi, seen := index[first.signer]
			if !seen {
				groups = append(groups, recheckGroup{key: first.signer, cascadable: len(nonces) > 0})
				gi = len(groups) - 1
				index[first.signer] = gi
			}
			g = &groups[gi]
			if len(nonces) > 1 {
				links.join(nonces)
			} else {
				nonces = nil
			}
			if unordered, ok := tx.(sdk.TxWithUnordered); ok && unordered.GetUnordered() {
				g.cascadable = false // keyed by timeout, not sequence
			}
			bz, _, err := EncodeTx(s.exec.encCache, s.exec.txEncoder, tx)
			if err != nil {
				g.cascadable = false // a dropped tx may fill a gap
				return
			}
			g.txs = append(g.txs, recheckCandidate{tx: tx, bz: bz, seq: first.seq, nonces: nonces})
		})
		if evictedPoison && g != nil {
			g.cascadable = false // a dropped tx may fill a gap
		}
	}
	for i := range groups {
		g := &groups[i]
		slices.SortStableFunc(g.txs, func(a, b recheckCandidate) int {
			return cmp.Compare(a.seq, b.seq)
		})
		// A duplicate seq sorts adjacent.
		for j := 1; j < len(g.txs); j++ {
			if g.txs[j].seq <= g.txs[j-1].seq {
				g.cascadable = false
				break
			}
		}
	}
	return mergeLinked(groups, links)
}

// signerLinks is a union-find over the signers of txs that take several nonces.
type signerLinks map[string]string

func (l signerLinks) join(nonces []signerNonce) {
	for _, n := range nonces {
		if _, ok := l[n.signer]; !ok {
			l[n.signer] = n.signer
		}
		l[l.root(n.signer)] = l.root(nonces[0].signer)
	}
}

func (l signerLinks) root(signer string) string {
	for l[signer] != signer {
		l[signer] = l[l[signer]]
		signer = l[signer]
	}
	return signer
}

// mergeLinked joins linked signers' groups, so a shared tx runs after its
// co-signers' lower nonces instead of being evicted. A merged group never
// cascades: it holds several signers' nonces.
func mergeLinked(groups []recheckGroup, links signerLinks) []recheckGroup {
	if len(links) == 0 {
		return groups
	}
	merged := make([]recheckGroup, 0, len(groups))
	index := make(map[string]int)
	for _, g := range groups {
		if _, linked := links[g.key]; !linked {
			merged = append(merged, g)
			continue
		}
		root := links.root(g.key)
		mi, seen := index[root]
		if !seen {
			mi = len(merged)
			index[root] = mi
			merged = append(merged, recheckGroup{key: root})
		}
		for _, c := range g.txs {
			if c.nonces == nil {
				c.nonces = []signerNonce{{signer: g.key, seq: c.seq}}
			}
			merged[mi].txs = append(merged[mi].txs, c)
		}
	}
	for _, mi := range index {
		merged[mi].txs = sortByNonces(merged[mi].txs)
	}
	return merged
}

// nonceEntry is a tx's place in one signer's queue.
type nonceEntry struct {
	seq    uint64
	shared bool // has another signer too
	tx     int
}

// compare orders by nonce, with a signer's own tx before a shared one. Two shared
// txs at one nonce are equal: only one can pass, so neither waits for the other.
func (e nonceEntry) compare(o nonceEntry) int {
	switch {
	case e.seq != o.seq:
		return cmp.Compare(e.seq, o.seq)
	case e.shared == o.shared:
		return 0
	case o.shared:
		return -1
	default:
		return 1
	}
}

// sortByNonces runs each tx after the ones ahead of it in all its signers' queues,
// and keeps the order otherwise. A shared tx that closes a cycle goes last, so it
// doesn't cost a signer its own txs.
func sortByNonces(txs []recheckCandidate) []recheckCandidate {
	shared := make([]bool, len(txs))
	queues := make(map[string][]nonceEntry)
	for i, c := range txs {
		shared[i] = slices.ContainsFunc(c.nonces, func(n signerNonce) bool { return n.signer != c.nonces[0].signer })
		for _, n := range c.nonces {
			queues[n.signer] = append(queues[n.signer], nonceEntry{seq: n.seq, shared: shared[i], tx: i})
		}
	}
	for _, queue := range queues {
		slices.SortStableFunc(queue, nonceEntry.compare)
	}

	sorted := make([]recheckCandidate, 0, len(txs))
	var cyclic []recheckCandidate
	waiting := make([]bool, len(txs))
	placed := make([]bool, len(txs))
	var place func(i int)
	place = func(i int) {
		waiting[i] = true
		for _, n := range txs[i].nonces {
			entry := nonceEntry{seq: n.seq, shared: shared[i], tx: i}
			for {
				front := queues[n.signer][0]
				if front.tx == i || front.compare(entry) >= 0 {
					break
				}
				switch {
				case placed[front.tx]:
					queues[n.signer] = queues[n.signer][1:]
				case waiting[front.tx]:
					placed[i] = true
					cyclic = append(cyclic, txs[i])
					return
				default:
					place(front.tx)
				}
			}
		}
		placed[i] = true
		sorted = append(sorted, txs[i])
	}
	for i := range txs {
		if !placed[i] {
			place(i)
		}
	}
	return append(sorted, cyclic...)
}

// recheckChunkSize bounds one gate hold (~1.4ms at ~22µs per RunTx) for
// admissions; Commit is covered by the commitPending early exit in runChunkLocked.
const recheckChunkSize = 64

// recheckYieldBudget caps how long a chunk lets queued admissions go first, so
// steady admission load can't starve recheck.
const recheckYieldBudget = time.Millisecond

// runGroup re-validates a group's candidates in bounded chunks, so a deep
// queue can't hold the gate indefinitely. A same-sender admission may land
// between chunks; a Commit stops the group, re-staging the candidates left
// (counted by restaged).
func (s *recheckScheduler) runGroup(g recheckGroup, commitSeq uint64) (evicted, cascaded, restaged int) {
	for start := 0; start < len(g.txs); {
		e, c, next, ok := s.runChunkLocked(g, start, min(start+recheckChunkSize, len(g.txs)), commitSeq)
		evicted += e
		cascaded += c
		if !ok {
			s.restageSenders(candidateTxs(g.txs[start:]))
			return evicted, cascaded, len(g.txs) - start
		}
		start = next
	}
	return evicted, cascaded, 0
}

// runChunkLocked runs g.txs[start:end] under one gate hold and returns where the
// next chunk starts. A nonce error above lastOK+1, with lastOK accepted in this
// hold, is a proven gap, so the rest of the chunk is evicted without a RunTx
// each. Nothing carries across chunks, since an admission between holds can move
// the nonce and turn a nonce error stale. The chunk ends early once a Commit is
// waiting; ok is false, with nothing run, once a Commit has run since commitSeq.
func (s *recheckScheduler) runChunkLocked(g recheckGroup, start, end int, commitSeq uint64) (evicted, cascaded, next int, ok bool) {
	s.exec.gate.lockAfterWaiters(recheckYieldBudget)
	defer s.exec.gate.unlock()
	if s.exec.gate.commits != commitSeq {
		return 0, 0, start, false
	}
	var lastOK uint64
	accepted := false
	for i := start; i < end; i++ {
		if i > start && s.exec.gate.commitPending() {
			return evicted, cascaded, i, true
		}
		c := g.txs[i]
		var err error
		if s.guardRecheckTx(c.tx, func() {
			if _, _, _, err = s.exec.runTxLocked(sdk.ExecModeReCheck, c.bz, c.tx); err != nil {
				s.evict(c.tx)
			}
		}) {
			continue // like a non-nonce failure, a panicking tx can't start a cascade
		}
		if err == nil {
			lastOK, accepted = c.seq, true
			continue
		}
		evicted++
		if g.cascadable && accepted && c.seq > lastOK+1 && isNonceErr(err) {
			for _, rest := range g.txs[i+1 : end] {
				if !s.guardRecheckTx(rest.tx, func() { s.evict(rest.tx) }) {
					cascaded++
				}
			}
			return evicted, cascaded, end, true
		}
	}
	return evicted, cascaded, end, true
}

// isNonceErr matches both ante paths: cosmos sig verification reports
// ErrWrongSequence, the EVM nonce check reports ErrInvalidSequence.
func isNonceErr(err error) bool {
	return errorsmod.IsOf(err, sdkerrors.ErrWrongSequence, sdkerrors.ErrInvalidSequence)
}

func unreachedTxs(groups []recheckGroup) []sdk.Tx {
	var txs []sdk.Tx
	for _, g := range groups {
		txs = append(txs, candidateTxs(g.txs)...)
	}
	return txs
}

func candidateTxs(cs []recheckCandidate) []sdk.Tx {
	txs := make([]sdk.Tx, len(cs))
	for i, c := range cs {
		txs[i] = c.tx
	}
	return txs
}

// restageSenders re-stages txs' senders, leaving deferred alone since
// capRecheckGroups may have set it this cycle. A tx with no extractable signer
// is dropped and waits for TTL.
func (s *recheckScheduler) restageSenders(txs []sdk.Tx) {
	senders := make(map[string]struct{})
	for _, tx := range txs {
		s.addSigners(senders, tx)
	}
	s.stageSenders(senders)
}

// txTimedout reports whether tx's own timeout height or timestamp has passed.
func txTimedout(tx sdk.Tx, height int64, now time.Time) bool {
	if t, ok := tx.(sdk.TxWithTimeoutHeight); ok {
		th := t.GetTimeoutHeight()
		if th > 0 && uint64(height) >= th {
			return true
		}
	}
	if t, ok := tx.(sdk.TxWithTimeoutTimeStamp); ok {
		ts := t.GetTimeoutTimeStamp()
		if !ts.IsZero() && !now.Before(ts) {
			return true
		}
	}
	return false
}

// txTTLExpired reports whether tx has aged past ttlNumBlocks since first seen.
func txTTLExpired(arrival map[sdk.Tx]int64, tx sdk.Tx, height, ttlNumBlocks int64) (int64, bool) {
	arrived, ok := arrival[tx]
	if !ok {
		arrived = height
	}
	return arrived, height-arrived >= ttlNumBlocks
}

// evict removes tx from the pool and both caches, so no cache outlives the pool entry.
func (s *recheckScheduler) evict(tx sdk.Tx) {
	_ = s.mpool.Remove(tx)
	s.exec.encCache.Evict(tx)
	s.evictAnteCache(tx)
}

// evictAnteCache drops one (from, nonce) entry per MsgEthereumTx, as the ante cached them.
func (s *recheckScheduler) evictAnteCache(tx sdk.Tx) {
	if s.anteCache == nil || tx == nil {
		return
	}
	for _, msg := range tx.GetMsgs() {
		ethTx, ok := msg.(*evmtypes.MsgEthereumTx)
		if !ok {
			continue
		}
		asTx := ethTx.AsTransaction()
		if asTx == nil {
			continue
		}
		s.anteCache.Delete(ethTx.GetFrom().String(), asTx.Nonce())
	}
}

// nonces returns every nonce tx takes, first the one the pool orders by. The EVM
// signer adapter reports only a batch eth tx's first message, so the messages are
// read here.
func (s *recheckScheduler) nonces(tx sdk.Tx) []signerNonce {
	sigs := s.allSigners(tx)
	if len(sigs) == 0 {
		return nil
	}
	nonces := make([]signerNonce, len(sigs))
	for i, sg := range sigs {
		nonces[i] = signerNonce{signer: sg.Signer.String(), seq: sg.Sequence}
	}
	msgs := tx.GetMsgs()
	if len(msgs) < 2 {
		return nonces
	}
	for i, msg := range msgs {
		ethMsg, ok := msg.(*evmtypes.MsgEthereumTx)
		if !ok || i == 0 {
			continue
		}
		if ethTx := ethMsg.AsTransaction(); ethTx != nil {
			nonces = append(nonces, signerNonce{signer: ethMsg.GetFrom().String(), seq: ethTx.Nonce()})
		}
	}
	return nonces
}

// allSigners is nil on a missing extractor or a lookup error.
func (s *recheckScheduler) allSigners(tx sdk.Tx) []sdkmempool.SignerData {
	if s.signer == nil {
		return nil
	}
	sigs, err := s.signer.GetSigners(tx)
	if err != nil {
		return nil
	}
	return sigs
}
