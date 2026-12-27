import asyncio
from collections import defaultdict

import pytest
from aiohttp import web
from aiohttp.test_utils import TestServer

from . import transaction
from .transaction import EthTx, build_cosmos_tx, gen, send

NUM_ACCOUNTS = 3
NUM_TXS = 3
MSGS_PER_TX = 2
REQUEST_TIMEOUT = 2
MAX_RESENDS = 2

ACCEPTED = {"result": {"code": 0, "log": ""}}
ALREADY_SEEN = {"error": {"message": "Internal error", "data": "tx already seen"}}
IN_CACHE = {
    "error": {"message": "Internal error", "data": "tx already exists in cache"}
}
RPC_ERROR = {"error": {"message": "Internal error", "data": "context canceled"}}
NODE_BUSY = {"result": {"code": 32000, "log": "too many in-flight RPC txs"}}
MEMPOOL_FULL = {"result": {"code": 1, "log": "internal error"}}
NO_FUNDS = {"result": {"code": 5, "log": "insufficient funds"}}
NONCE_TOO_HIGH = {
    "result": {"code": 3, "log": "invalid nonce; got 2, expected 0: invalid sequence"}
}
NONCE_USED = {
    "result": {"code": 3, "log": "invalid nonce; got 2, expected 4: invalid sequence"}
}
DISCONNECT = "disconnect"
HANG = "hang"


class FakeNode:
    """Gives the replies queued for a tx, then accepts it."""

    def __init__(self, txs: list, replies: dict):
        # gen orders txs by nonce, then account
        self.txs = {
            tx: (i % NUM_ACCOUNTS, i // NUM_ACCOUNTS) for i, tx in enumerate(txs)
        }
        self.replies = replies
        self.in_flight = set()
        self.all_in_flight = asyncio.Event()
        self.received = defaultdict(list)
        self.violations = []

    async def broadcast(self, request):
        body = await request.json()
        account, seq = self.txs[body["params"]["tx"]]
        self.received[account].append(seq)
        if body["method"] != "broadcast_tx_sync":
            self.violations.append("answered before the check")
        if account in self.in_flight:
            self.violations.append("sent before the previous tx was answered")
        self.in_flight.add(account)
        if len(self.in_flight) == NUM_ACCOUNTS:
            self.all_in_flight.set()
        try:
            await asyncio.wait_for(self.all_in_flight.wait(), timeout=1)
        except asyncio.TimeoutError:
            self.violations.append("accounts not sent concurrently")
        self.in_flight.discard(account)

        queued = self.replies.get((account, seq))
        reply = queued.pop(0) if queued else ACCEPTED
        if reply is DISCONNECT:
            request.transport.close()
        if reply is HANG:
            await asyncio.sleep(2 * REQUEST_TIMEOUT)
        return web.json_response(reply)


def send_to_fake_node(replies, batch_size=500, msg_version="1.4"):
    """Return the tx positions the node received, by account, and the sent count."""
    txs = gen(
        0,
        NUM_ACCOUNTS,
        NUM_TXS * MSGS_PER_TX,
        "simple-transfer",
        MSGS_PER_TX,
        msg_version=msg_version,
    )

    async def run():
        node = FakeNode(txs, replies)
        app = web.Application()
        app.router.add_post("/", node.broadcast)
        async with TestServer(app) as server:
            url = str(server.make_url("/"))
            sent = await send(txs, rpc=url, batch_size=batch_size, batch_interval=0)
        assert node.violations == []
        return node.received, sent

    return asyncio.run(run())


@pytest.mark.parametrize("msg_version", ["1.3", "1.4"])
@pytest.mark.parametrize("batch_size", [500, 4])
def test_send_keeps_account_order(batch_size, msg_version):
    received, sent = send_to_fake_node({}, batch_size, msg_version)
    assert received == {i: [0, 1, 2] for i in range(NUM_ACCOUNTS)}
    assert sent == NUM_ACCOUNTS * NUM_TXS


@pytest.mark.parametrize("batch_size", [500, 4])
@pytest.mark.parametrize(
    "replies, times_received, first_account_sent",
    [
        pytest.param([DISCONNECT], 2, 3, id="request lost"),
        pytest.param([DISCONNECT, ALREADY_SEEN], 2, 3, id="reply lost"),
        pytest.param([DISCONNECT, IN_CACHE], 2, 3, id="reply lost, clist mempool"),
        pytest.param([HANG, ALREADY_SEEN], 2, 3, id="reply timeout"),
        pytest.param([DISCONNECT, NONCE_TOO_HIGH], 3, 3, id="lost, then rejected"),
        pytest.param([RPC_ERROR], 2, 3, id="rpc error"),
        pytest.param([NODE_BUSY], 2, 3, id="node busy"),
        pytest.param([MEMPOOL_FULL], 2, 3, id="mempool full"),
        pytest.param([NONCE_TOO_HIGH], 2, 3, id="nonce too high"),
        pytest.param([NONCE_USED], 1, 3, id="nonce already used"),
        pytest.param([NO_FUNDS] * 9, MAX_RESENDS + 1, 1, id="gives up"),
    ],
)
def test_send_handles_failure(
    monkeypatch, batch_size, replies, times_received, first_account_sent
):
    monkeypatch.setattr(transaction, "RESEND_DELAY", 0)
    monkeypatch.setattr(transaction, "MAX_RESENDS", MAX_RESENDS)
    monkeypatch.setattr(transaction, "REQUEST_TIMEOUT", REQUEST_TIMEOUT)

    received, sent = send_to_fake_node({(0, 1): list(replies)}, batch_size)
    rest = [2] if first_account_sent == NUM_TXS else []
    assert received == {
        0: [0] + [1] * times_received + rest,
        1: [0, 1, 2],
        2: [0, 1, 2],
    }
    assert sent == first_account_sent + 2 * NUM_TXS


def test_build_cosmos_tx_rejects_mixed_senders():
    with pytest.raises(ValueError, match="exactly one sender"):
        build_cosmos_tx(EthTx({}, b"", b"a"), EthTx({}, b"", b"b"))
