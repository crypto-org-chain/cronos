import asyncio
from collections import defaultdict

import pytest
from aiohttp import web
from aiohttp.test_utils import TestServer
from hexbytes import HexBytes

from .transaction import EthTx, build_cosmos_tx, send, simple_transfer_tx
from .utils import gen_account

NUM_ACCOUNTS = 3
NUM_TXS = 3


def signed_tx(account, nonce: int) -> str:
    tx = simple_transfer_tx(account.address, nonce, {})
    raw = account.sign_transaction(tx).rawTransaction
    return build_cosmos_tx(EthTx(tx, raw, HexBytes(account.address)))


class SlowNode:
    """Holds each account's first tx until every account has one in flight."""

    def __init__(self, txs: dict, failures: int):
        self.txs = txs
        self.failures = failures
        self.arrived = set()
        self.all_arrived = asyncio.Event()
        self.accepted = defaultdict(list)

    async def broadcast(self, request):
        account, nonce = self.txs[(await request.json())["params"]["tx"]]
        if account not in self.arrived:
            self.arrived.add(account)
            if len(self.arrived) == NUM_ACCOUNTS:
                self.all_arrived.set()
            await asyncio.wait_for(self.all_arrived.wait(), timeout=5)
            await asyncio.sleep(0.05)
            if self.failures > 0:
                self.failures -= 1
                return web.json_response({"error": "mempool is full"})
        self.accepted[account].append(nonce)
        return web.json_response({"result": {"code": 0, "log": ""}})


@pytest.mark.parametrize("sync", [False, True])
@pytest.mark.parametrize(
    "batch_size, failures",
    [
        pytest.param(500, 0, id="single batch"),
        pytest.param(4, 0, id="several batches"),
        pytest.param(500, 1, id="first tx retried"),
    ],
)
def test_send_keeps_account_order(batch_size, failures, sync):
    accounts = [gen_account(0, i + 1) for i in range(NUM_ACCOUNTS)]
    txs = {
        signed_tx(account, nonce): (i, nonce)
        for nonce in range(NUM_TXS)
        for i, account in enumerate(accounts)
    }

    async def run():
        node = SlowNode(txs, failures)
        app = web.Application()
        app.router.add_post("/", node.broadcast)
        async with TestServer(app) as server:
            await send(
                list(txs),
                rpc=str(server.make_url("/")),
                sync=sync,
                batch_size=batch_size,
                batch_interval=0,
            )
        return node.accepted

    assert asyncio.run(run()) == {i: list(range(NUM_TXS)) for i in range(NUM_ACCOUNTS)}
