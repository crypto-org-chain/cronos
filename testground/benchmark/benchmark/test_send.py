import asyncio
from collections import defaultdict

import pytest
from aiohttp import web
from aiohttp.test_utils import TestServer

from .transaction import EthTx, build_cosmos_tx, gen, send

NUM_ACCOUNTS = 3
NUM_TXS = 3
MSGS_PER_TX = 2


def rejected(log: str):
    return web.json_response({"result": {"code": 1, "log": log}})


class BarrierNode:
    """Answers no tx until all accounts have one in flight."""

    def __init__(self, txs: dict, failures: int):
        self.txs = txs
        self.failures = failures
        self.in_flight = set()
        self.all_in_flight = asyncio.Event()
        self.accepted = defaultdict(list)

    async def broadcast(self, request):
        body = await request.json()
        account, seq = self.txs[body["params"]["tx"]]
        if body["method"] != "broadcast_tx_sync":
            return rejected("answered before the check")
        if account in self.in_flight:
            return rejected("sent before the account's previous tx was answered")
        self.in_flight.add(account)
        if len(self.in_flight) == NUM_ACCOUNTS:
            self.all_in_flight.set()
        try:
            await asyncio.wait_for(self.all_in_flight.wait(), timeout=5)
        except asyncio.TimeoutError:
            # an HTTP error would be retried and hide the failure
            return rejected("accounts not sent concurrently")
        finally:
            self.in_flight.remove(account)
        if self.failures > 0:
            self.failures -= 1
            return web.json_response({"error": "mempool is full"})
        self.accepted[account].append(seq)
        return web.json_response({"result": {"code": 0, "log": ""}})


@pytest.mark.parametrize("msg_version", ["1.3", "1.4"])
@pytest.mark.parametrize(
    "batch_size, failures",
    [
        pytest.param(500, 0, id="single batch"),
        pytest.param(4, 0, id="several batches"),
        pytest.param(500, 1, id="first tx retried"),
    ],
)
def test_send_keeps_account_order(batch_size, failures, msg_version):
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
            failures,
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
        return node.accepted

    assert asyncio.run(run()) == {i: list(range(NUM_TXS)) for i in range(NUM_ACCOUNTS)}


def test_build_cosmos_tx_rejects_mixed_senders():
    with pytest.raises(ValueError, match="exactly one sender"):
        build_cosmos_tx(EthTx({}, b"", b"a"), EthTx({}, b"", b"b"))
