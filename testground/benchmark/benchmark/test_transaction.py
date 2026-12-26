import pytest
from hexbytes import HexBytes

from .transaction import EthTx, build_cosmos_tx, simple_transfer_tx
from .utils import gen_account


def signed_transfers(count: int, options: dict) -> list[EthTx]:
    account = gen_account(0, 1)
    txs = [
        simple_transfer_tx(account.address, nonce, options) for nonce in range(count)
    ]
    return [
        EthTx(
            tx, account.sign_transaction(tx).rawTransaction, HexBytes(account.address)
        )
        for tx in txs
    ]


# The expected txs are the output of ethermint's evmtypes.CanonicalTxBytes.
@pytest.mark.parametrize(
    "count, options, expected",
    [
        pytest.param(
            1,
            {},
            "CtYBCqIBCh8vZXRoZXJtaW50LmV2bS52MS5Nc2dFdGhlcmV1bVR4En8qFH1S56pXo1opel"
            "TmbrYeb1Fz+4cRMmf4ZYCEO5rKAIJSCJR9UueqV6NaKXpU5m62Hm9Rc/uHEQGAggY2oERy"
            "IMDRSxylXV9khSbo/hF8o643WNlsr+eYeeAuuJKCoF3ULPeHdmZgXjxGKYB3r3KhA1XXWC"
            "M14EKNXN+cpOG2+j8uCiwvZXRoZXJtaW50LmV2bS52MS5FeHRlbnNpb25PcHRpb25zRXRo"
            "ZXJldW1UeBIhEh8KGQoHYmFzZWNybxIOMjEwMDAwMDAwMDAwMDAQiKQB",
            id="single",
        ),
        pytest.param(
            2,
            {},
            "CvsCCqIBCh8vZXRoZXJtaW50LmV2bS52MS5Nc2dFdGhlcmV1bVR4En8qFH1S56pXo1opel"
            "TmbrYeb1Fz+4cRMmf4ZYCEO5rKAIJSCJR9UueqV6NaKXpU5m62Hm9Rc/uHEQGAggY2oERy"
            "IMDRSxylXV9khSbo/hF8o643WNlsr+eYeeAuuJKCoF3ULPeHdmZgXjxGKYB3r3KhA1XXWC"
            "M14EKNXN+cpOG2CqIBCh8vZXRoZXJtaW50LmV2bS52MS5Nc2dFdGhlcmV1bVR4En8qFH1S"
            "56pXo1opelTmbrYeb1Fz+4cRMmf4ZQGEO5rKAIJSCJR9UueqV6NaKXpU5m62Hm9Rc/uHEQ"
            "GAggY1oA6la48rJSwHf0LVp3+jO1yQAZkZJhPgSTxnSMT1qoTxoFHfU5qlK0LQlvFdgM9p"
            "iFKjVZPK75bgM8uUCi7doKaN+j8uCiwvZXRoZXJtaW50LmV2bS52MS5FeHRlbnNpb25PcH"
            "Rpb25zRXRoZXJldW1UeBIhEh8KGQoHYmFzZWNybxIONDIwMDAwMDAwMDAwMDAQkMgC",
            id="batch",
        ),
        pytest.param(
            1,
            {"gas_price": 0},
            "CtIBCp4BCh8vZXRoZXJtaW50LmV2bS52MS5Nc2dFdGhlcmV1bVR4EnsqFH1S56pXo1opel"
            "TmbrYeb1Fz+4cRMmP4YYCAglIIlH1S56pXo1opelTmbrYeb1Fz+4cRAYCCBjWgtm+FHs10"
            "7linShG70jpCaktwSQKuaz72jshzBKoldkagacAjWDj0XhPZwjSCHDtUnDtbgoAMZLLmx/"
            "ikILIX90L6Py4KLC9ldGhlcm1pbnQuZXZtLnYxLkV4dGVuc2lvbk9wdGlvbnNFdGhlcmV1"
            "bVR4EgYSBBCIpAE=",
            id="zero fee",
        ),
    ],
)
def test_build_cosmos_tx_is_canonical(count, options, expected):
    assert build_cosmos_tx(*signed_transfers(count, options)) == expected
