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

ACCEPTED = {"result": {"code": 0, "log": ""}}
RPC_ERROR = {"error": "tx already seen"}
NO_FUNDS = {"result": {"code": 5, "log": "insufficient funds"}}
NONCE_TOO_HIGH = {
    "result": {"code": 3, "log": "invalid nonce; got 2, expected 0: invalid sequence"}
}
NONCE_USED = {
    "result": {"code": 3, "log": "invalid nonce; got 2, expected 4: invalid sequence"}
}
DISCONNECT = None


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
            await asyncio.wait_for(self.all_in_flight.wait(), timeout=5)
        except asyncio.TimeoutError:
            self.violations.append("accounts not sent concurrently")
        self.in_flight.discard(account)

        queued = self.replies.get((account, seq))
        reply = queued.pop(0) if queued else ACCEPTED
        if reply is DISCONNECT:
            request.transport.close()
        return web.json_response(reply)


def send_to_fake_node(replies, batch_size=500, msg_version="1.4"):
    """Return the tx positions the node received, by account."""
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
            await send(txs, rpc=url, batch_size=batch_size, batch_interval=0)
        assert node.violations == []
        return node.received

    return asyncio.run(run())


@pytest.mark.parametrize("msg_version", ["1.3", "1.4"])
@pytest.mark.parametrize("batch_size", [500, 4])
def test_send_keeps_account_order(batch_size, msg_version):
    received = send_to_fake_node({}, batch_size, msg_version)
    assert received == {i: [0, 1, 2] for i in range(NUM_ACCOUNTS)}


@pytest.mark.parametrize(
    "reply, first_account",
    [
        pytest.param(RPC_ERROR, [0, 1, 1, 2], id="rpc error"),
        pytest.param(DISCONNECT, [0, 1, 1, 2], id="disconnect"),
        pytest.param(NONCE_TOO_HIGH, [0, 1, 1, 2], id="nonce too high"),
        pytest.param(NONCE_USED, [0, 1, 2], id="nonce already used"),
    ],
)
def test_send_retries_until_node_has_tx(reply, first_account):
    received = send_to_fake_node({(0, 1): [reply]})
    assert received == {0: first_account, 1: [0, 1, 2], 2: [0, 1, 2]}


@pytest.mark.parametrize("batch_size", [500, 4])
@pytest.mark.parametrize(
    "reply",
    [
        pytest.param(RPC_ERROR, id="rpc error"),
        pytest.param(DISCONNECT, id="disconnect"),
        pytest.param(NO_FUNDS, id="rejected"),
    ],
)
def test_send_stops_only_the_failing_account(monkeypatch, reply, batch_size):
    monkeypatch.setattr(transaction, "SEND_RETRY_SECONDS", 0)
    received = send_to_fake_node({(0, 1): [reply]}, batch_size)
    assert received == {0: [0, 1], 1: [0, 1, 2], 2: [0, 1, 2]}


def test_build_cosmos_tx_rejects_mixed_senders():
    with pytest.raises(ValueError, match="exactly one sender"):
        build_cosmos_tx(EthTx({}, b"", b"a"), EthTx({}, b"", b"b"))
