import pytest

from . import stateless

START = 100


class FakeChain:
    """A chain on a fake clock; the clock is its own `time` module."""

    def __init__(self, blocks_per_second, tx_times, halt_at):
        self.now = START
        self.blocks_per_second = blocks_per_second
        self.tx_heights = {(START + t) * blocks_per_second for t in tx_times}
        self.halt_at = START + halt_at

    def time(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds

    def block_height(self):
        return min(self.now, self.halt_at) * self.blocks_per_second

    def block_txs(self, height):
        assert height <= self.block_height()
        return ["tx"] if height in self.tx_heights else []


@pytest.mark.parametrize(
    "blocks_per_second, tx_times, halt_at, expected",
    [
        pytest.param(10, [], 1000, 15, id="no txs"),
        pytest.param(1, [], 1000, 20, id="slow blocks"),
        pytest.param(10, [1], 1000, 20, id="txs pending at the start"),
        pytest.param(10, [5], 1000, 20, id="txs in the latest block"),
        pytest.param(10, [1, 9, 17], 1000, 35, id="pauses to resend"),
        pytest.param(10, [1], 7, 130, id="halted"),
    ],
)
def test_detect_idle_halted(
    monkeypatch, blocks_per_second, tx_times, halt_at, expected
):
    chain = FakeChain(blocks_per_second, tx_times, halt_at)
    monkeypatch.setattr(stateless, "time", chain)
    monkeypatch.setattr(stateless, "block_height", chain.block_height)
    monkeypatch.setattr(stateless, "block_txs", chain.block_txs)

    stateless.detect_idle_halted(idle_blocks=20, interval=5)
    assert chain.now - START == expected
