import asyncio
from collections import defaultdict

import pytest
from aiohttp import web
from aiohttp.test_utils import TestServer

from . import transaction
from .transaction import EthTx, build_cosmos_tx, gen, send, send_in_order

NUM_ACCOUNTS = 3
NUM_TXS = 3
MSGS_PER_TX = 2


def result(code: int, log: str = ""):
    return {"result": {"code": code, "log": log}}


class BarrierNode:
    """Answers no tx until all accounts have one in flight."""

    def __init__(self, txs: dict, first_reply: dict):
        self.txs = txs
        self.replies = [first_reply]
        self.in_flight = set()
        self.all_in_flight = asyncio.Event()
        self.received = defaultdict(list)

    async def broadcast(self, request):
        return web.json_response(await self.reply(await request.json()))

    async def reply(self, body):
        account, seq = self.txs[body["params"]["tx"]]
        if body["method"] != "broadcast_tx_sync":
            return result(1, "answered before the check")
        if account in self.in_flight:
            return result(1, "sent before the account's previous tx was answered")
        self.in_flight.add(account)
        if len(self.in_flight) == NUM_ACCOUNTS:
            self.all_in_flight.set()
        try:
            await asyncio.wait_for(self.all_in_flight.wait(), timeout=5)
        except asyncio.TimeoutError:
            # an HTTP error would be retried and hide the failure
            return result(1, "accounts not sent concurrently")
        finally:
            self.in_flight.remove(account)
        self.received[account].append(seq)
        return self.replies.pop() if self.replies else result(0)


@pytest.mark.parametrize("msg_version", ["1.3", "1.4"])
@pytest.mark.parametrize(
    "batch_size, first_reply, retried",
    [
        pytest.param(500, result(0), False, id="single batch"),
        pytest.param(4, result(0), False, id="several batches"),
        pytest.param(500, {"error": "mempool is full"}, True, id="rpc error"),
        pytest.param(
            500,
            result(3, "invalid nonce; got 10, expected 9: invalid sequence"),
            True,
            id="nonce too high",
        ),
        pytest.param(
            500,
            result(3, "invalid nonce; got 9, expected 10: invalid sequence"),
            False,
            id="nonce already used",
        ),
        pytest.param(500, result(5, "insufficient funds"), False, id="invalid tx"),
    ],
)
def test_send_keeps_account_order(batch_size, first_reply, retried, msg_version):
    txs = gen(
        0,
        NUM_ACCOUNTS,
        NUM_TXS * MSGS_PER_TX,
        "simple-transfer",
        MSGS_PER_TX,
        msg_version=msg_version,
    )

    async def run():
        # gen orders txs by nonce, then account
        node = BarrierNode(
            {tx: (i % NUM_ACCOUNTS, i // NUM_ACCOUNTS) for i, tx in enumerate(txs)},
            first_reply,
        )
        app = web.Application()
        app.router.add_post("/", node.broadcast)
        async with TestServer(app) as server:
            await send(
                txs,
                rpc=str(server.make_url("/")),
                batch_size=batch_size,
                batch_interval=0,
            )
        return node.received

    in_order = list(range(NUM_TXS))
    first_account = [0] * retried + in_order
    expected = [first_account] + [in_order] * (NUM_ACCOUNTS - 1)
    assert sorted(asyncio.run(run()).values()) == expected


def test_send_in_order_stops_after_giving_up(monkeypatch):
    sent = []

    async def send_tx(_session, raw, _rpc):
        sent.append(raw)
        return raw != "b"

    monkeypatch.setattr(transaction, "send_tx", send_tx)
    asyncio.run(send_in_order(None, ["a", "b", "c"], ""))
    assert sent == ["a", "b"]


def test_build_cosmos_tx_rejects_mixed_senders():
    with pytest.raises(ValueError, match="exactly one sender"):
        build_cosmos_tx(EthTx({}, b"", b"a"), EthTx({}, b"", b"b"))
