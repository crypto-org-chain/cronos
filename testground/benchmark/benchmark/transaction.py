import asyncio
import base64
import itertools
import multiprocessing
import os
import re
import sys
from collections import defaultdict, namedtuple
from pathlib import Path

import aiohttp
import eth_abi
import ujson
from eth_account._utils.legacy_transactions import Transaction
from hexbytes import HexBytes

from . import cosmostx
from .erc20 import CONTRACT_ADDRESS
from .utils import DEFAULT_DENOM, LOCAL_RPC, gen_account, split, split_batch

GAS_PRICE = 1000000000
CHAIN_ID = 777
CONNECTION_POOL_SIZE = 1024
CODE_TYPE_RETRY = 32000  # abci.CodeTypeRetry
RETRY_DELAYS = [1, 2, 4] + [5] * 10
TXS_DIR = "txs"

Job = namedtuple(
    "Job",
    [
        "chunk",
        "global_seq",
        "num_txs",
        "tx_type",
        "create_tx",
        "batch",
        "nonce",
        "msg_version",
        "tx_options",
        "evm_denom",
    ],
)
EthTx = namedtuple("EthTx", ["tx", "raw", "sender"])


def simple_transfer_tx(sender: str, nonce: int, options: dict):
    return {
        "to": sender,
        "value": 1,
        "nonce": nonce,
        "gas": 21000,
        "gasPrice": options.get("gas_price", GAS_PRICE),
        "chainId": options.get("chain_id", CHAIN_ID),
    }


def erc20_transfer_tx(sender: str, nonce: int, options: dict):
    # data is erc20 transfer function call
    data = "0xa9059cbb" + eth_abi.encode(["address", "uint256"], [sender, 1]).hex()
    return {
        "to": CONTRACT_ADDRESS,
        "value": 0,
        "nonce": nonce,
        "gas": 51630,
        "gasPrice": options.get("gas_price", GAS_PRICE),
        "chainId": options.get("chain_id", CHAIN_ID),
        "data": data,
    }


TX_TYPES = {
    "simple-transfer": simple_transfer_tx,
    "erc20-transfer": erc20_transfer_tx,
}


def build_evm_msg_1_3(tx: EthTx):
    """
    build cronos v1.3 version of MsgEthereumTx
    """
    txn = Transaction.from_bytes(tx.raw)
    return cosmostx.build_any(
        cosmostx.MsgEthereumTx.MSG_URL,
        cosmostx.MsgEthereumTx(
            data=cosmostx.build_any(
                cosmostx.LegacyTx.MSG_URL,
                cosmostx.LegacyTx(
                    nonce=txn.nonce,
                    gas_price=str(txn.gasPrice),
                    gas=txn.gas,
                    to=txn.to.hex(),
                    value=str(txn.value),
                    data=txn.data,
                    v=txn.v.to_bytes(32, byteorder="big"),
                    r=txn.r.to_bytes(32, byteorder="big"),
                    s=txn.s.to_bytes(32, byteorder="big"),
                ),
            ),
            deprecated_hash=txn.hash().hex(),
            from_=tx.sender,
        ),
    )


def build_evm_msg_1_4(tx: EthTx):
    return cosmostx.build_any(
        cosmostx.MsgEthereumTx.MSG_URL,
        cosmostx.MsgEthereumTx(
            from_=tx.sender,
            raw=tx.raw,
        ),
    )


MSG_VERSIONS = {
    "1.3": build_evm_msg_1_3,
    "1.4": build_evm_msg_1_4,
}


def _do_job(job: Job):
    accounts = [gen_account(job.global_seq, i + 1) for i in range(*job.chunk)]
    acct_txs = []
    total = 0
    for acct in accounts:
        txs = []
        for i in range(job.num_txs):
            tx = job.create_tx(acct.address, job.nonce + i, job.tx_options)
            raw = acct.sign_transaction(tx).rawTransaction
            txs.append(EthTx(tx, raw, HexBytes(acct.address)))
            total += 1
            if total % 1000 == 0:
                print(
                    "generated", total, "txs for node", job.global_seq, file=sys.stderr
                )

        # to keep it simple, only build batch inside the account
        txs = [
            build_cosmos_tx(
                *txs[start:end], msg_version=job.msg_version, evm_denom=job.evm_denom
            )
            for start, end in split_batch(len(txs), job.batch)
        ]
        acct_txs.append(txs)
    return acct_txs


def gen(
    global_seq,
    num_accounts,
    num_txs,
    tx_type: str,
    batch: int,
    nonce: int = 0,
    start_account: int = 0,
    msg_version: str = "1.4",
    tx_options: dict = None,
    evm_denom: str = DEFAULT_DENOM,
) -> [str]:
    tx_options = tx_options or {}
    chunks = split(num_accounts, os.cpu_count())
    create_tx = TX_TYPES[tx_type]
    jobs = [
        Job(
            (start + start_account, end + start_account),
            global_seq,
            num_txs,
            tx_type,
            create_tx,
            batch,
            nonce,
            msg_version,
            tx_options,
            evm_denom,
        )
        for start, end in chunks
    ]

    with multiprocessing.Pool() as pool:
        acct_txs = pool.map(_do_job, jobs)

    # mix the account txs together, ordered by nonce.
    all_txs = []
    for txs in itertools.zip_longest(*itertools.chain(*acct_txs)):
        all_txs += txs

    return all_txs


def save(txs: [str], datadir: Path, global_seq: int):
    d = datadir / TXS_DIR
    d.mkdir(parents=True, exist_ok=True)
    path = d / f"{global_seq}.json"
    with path.open("w") as f:
        ujson.dump(txs, f)


def load(datadir: Path, global_seq: int) -> [str]:
    path = datadir / TXS_DIR / f"{global_seq}.json"
    if not path.exists():
        return

    with path.open("r") as f:
        return ujson.load(f)


def build_cosmos_tx(*txs: EthTx, msg_version="1.4", evm_denom=DEFAULT_DENOM) -> str:
    """
    return base64 encoded cosmos tx, support batch of one sender's txs
    """
    if len({tx.sender for tx in txs}) != 1:
        raise ValueError("a cosmos tx must hold eth txs of exactly one sender")
    build_msg = MSG_VERSIONS[msg_version]
    msgs = [build_msg(tx) for tx in txs]
    fee = sum(tx.tx["gas"] * tx.tx["gasPrice"] for tx in txs)
    gas = sum(tx.tx["gas"] for tx in txs)
    body = cosmostx.TxBody(
        messages=msgs,
        extension_options=[
            cosmostx.build_any("/ethermint.evm.v1.ExtensionOptionsEthereumTx")
        ],
    )
    auth_info = cosmostx.AuthInfo(
        fee=cosmostx.Fee(
            amount=[cosmostx.Coin(denom=evm_denom, amount=str(fee))],
            gas_limit=gas,
        )
    )
    return base64.b64encode(
        cosmostx.TxRaw(
            body=body.SerializeToString(), auth_info=auth_info.SerializeToString()
        ).SerializeToString()
    ).decode()


def tx_sender(tx: str) -> bytes:
    """
    return the sender shared by all msgs of a tx built by build_cosmos_tx
    """
    raw, body, msg = cosmostx.TxRaw(), cosmostx.TxBody(), cosmostx.MsgEthereumTx()
    raw.ParseFromString(base64.b64decode(tx))
    body.ParseFromString(raw.body)
    msg.ParseFromString(body.messages[0].value)
    return msg.from_


def json_rpc_send_body(raw):
    return {
        "jsonrpc": "2.0",
        "method": "broadcast_tx_sync",
        "params": {"tx": raw},
        "id": 1,
    }


async def send_tx(session, raw, rpc) -> bool:
    """Return whether the node has the tx, after retrying temporary failures."""
    reply_lost = False
    for delay in [0, *RETRY_DELAYS]:
        await asyncio.sleep(delay)
        try:
            async with session.post(rpc, json=json_rpc_send_body(raw)) as rsp:
                data = await rsp.json()
        except (aiohttp.ClientError, asyncio.TimeoutError) as err:
            print("send tx error, will retry,", repr(err))
            reply_lost = True
            continue

        if "error" in data:
            # the lost request got through; if it was rejected, the next tx will fail
            if reply_lost and "tx already seen" in str(data["error"]):
                return True
            print("send tx error, will retry,", data["error"])
            continue

        code, log = data["result"]["code"], data["result"]["log"]
        nonce = re.search(r"invalid nonce; got (\d+), expected (\d+)", log)
        nonce_gap = int(nonce[1]) - int(nonce[2]) if nonce else 0
        if code == 0 or nonce_gap < 0:
            return True
        # after a block, the node can ignore an account's pending txs until mined
        if nonce_gap == 0 and code < CODE_TYPE_RETRY:
            print("tx is invalid, won't retry,", log)
            return False
        print("tx is rejected for now, will retry,", log)
    return False


async def send_in_order(session, txs, rpc) -> int:
    """Return how many txs were sent before one failed."""
    for i, raw in enumerate(txs):
        if not await send_tx(session, raw, rpc):
            print(f"stop sending from 0x{tx_sender(raw).hex()}")
            return i
    return len(txs)


async def send(txs, rpc=LOCAL_RPC, batch_size=500, batch_interval=0.5) -> int:
    """Send txs in rate-limited batches, and return how many were sent.

    Within a batch, accounts send concurrently, but each account sends its txs
    one by one, because the node rejects a nonce that arrives early.  This needs
    ``broadcast_tx_sync``: an async broadcast is answered before the check.  When
    a tx can't be sent, its account's later txs are skipped.

    Pauses ``batch_interval`` seconds between batches.  The pause lets the chain
    produce blocks and drain the mempool between batches, preventing the CheckTx
    flood that overwhelms the proposer and causes repeated consensus round
    timeouts.
    """
    connector = aiohttp.TCPConnector(limit=CONNECTION_POOL_SIZE)
    async with aiohttp.ClientSession(
        connector=connector, json_serialize=ujson.dumps
    ) as session:
        stopped, total = set(), 0
        for i in range(0, len(txs), batch_size):
            by_sender = defaultdict(list)
            for raw in txs[i : i + batch_size]:
                sender = tx_sender(raw)
                if sender not in stopped:
                    by_sender[sender].append(raw)
            counts = await asyncio.gather(
                *(
                    send_in_order(session, account_txs, rpc)
                    for account_txs in by_sender.values()
                )
            )
            total += sum(counts)
            for (sender, account_txs), count in zip(by_sender.items(), counts):
                if count < len(account_txs):
                    stopped.add(sender)
            if i + batch_size < len(txs) and batch_interval > 0:
                await asyncio.sleep(batch_interval)
        return total
