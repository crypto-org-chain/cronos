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
MSGS_PER_TX = 2


def signed_transfer(account, nonce: int) -> EthTx:
    tx = simple_transfer_tx(account.address, nonce, {})
    raw = account.sign_transaction(tx).rawTransaction
    return EthTx(tx, raw, HexBytes(account.address))


def signed_tx(account, seq: int, msg_version: str) -> str:
    nonces = range(seq * MSGS_PER_TX, (seq + 1) * MSGS_PER_TX)
    return build_cosmos_tx(
        *(signed_transfer(account, nonce) for nonce in nonces),
        msg_version=msg_version,
    )


class SlowNode:
    """Holds each account's first tx until every account has one in flight."""

    def __init__(self, txs: dict, failures: int):
        self.txs = txs
        self.failures = failures
        self.arrived = set()
        self.all_arrived = asyncio.Event()
        self.accepted = defaultdict(list)

    async def broadcast(self, request):
        account, seq = self.txs[(await request.json())["params"]["tx"]]
        if account not in self.arrived:
            self.arrived.add(account)
            if len(self.arrived) == NUM_ACCOUNTS:
                self.all_arrived.set()
            try:
                await asyncio.wait_for(self.all_arrived.wait(), timeout=5)
            except asyncio.TimeoutError:
                # an HTTP error would be retried and hide the failure
                return web.json_response(
                    {"result": {"code": 1, "log": "not sent concurrently"}}
                )
            await asyncio.sleep(0.05)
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
    accounts = [gen_account(0, i + 1) for i in range(NUM_ACCOUNTS)]
    txs = {
        signed_tx(account, seq, msg_version): (i, seq)
        for seq in range(NUM_TXS)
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
                batch_size=batch_size,
                batch_interval=0,
            )
        return node.accepted

    assert asyncio.run(run()) == {i: list(range(NUM_TXS)) for i in range(NUM_ACCOUNTS)}


def test_build_cosmos_tx_rejects_mixed_senders():
    txs = [signed_transfer(gen_account(0, i + 1), 0) for i in range(2)]
    with pytest.raises(ValueError, match="exactly one sender"):
        build_cosmos_tx(*txs)
